package panel

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testRSAKeys(t *testing.T) (privPEM, pubPEM []byte) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privPEM = pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(priv),
	})
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	return privPEM, pubPEM
}

func TestHybridCryptoRoundTrip(t *testing.T) {
	priv, pub := testRSAKeys(t)
	plain := []byte(`{"id":"lumichera_plugin_imgtext_to_vector","type":"ImageTextToVector","key":"tok-123"}`)
	info, err := EncryptHybrid(plain, pub)
	if err != nil {
		t.Fatalf("EncryptHybrid: %v", err)
	}
	if !strings.Contains(info, ".") {
		t.Fatalf("expected dot-separated envelope, got %q", info)
	}
	got, err := DecryptHybrid(info, priv)
	if err != nil {
		t.Fatalf("DecryptHybrid: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("roundtrip mismatch: got %q want %q", got, plain)
	}
}

func TestFetchPublicKeyFormats(t *testing.T) {
	_, pub := testRSAKeys(t)
	byteInts := make([]int, len(pub))
	for i, b := range pub {
		byteInts[i] = int(b)
	}
	cases := []struct {
		name string
		body any
	}{
		{"pem-string", map[string]any{"Data": map[string]any{"publickey": string(pub), "timestamp": 1760000000}}},
		{"base64-string", map[string]any{"Data": map[string]any{"publickey": base64.StdEncoding.EncodeToString(pub)}}},
		{"byte-array", map[string]any{"Data": map[string]any{"publickey": byteInts}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/config/rsa/publickey" || r.URL.RawQuery != "" {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(tc.body)
			}))
			t.Cleanup(ts.Close)

			cli := NewLumicheraServiceClient()
			cli.HTTP = ts.Client()
			got, err := cli.FetchPublicKey(context.Background(), ts.URL)
			if err != nil {
				t.Fatalf("FetchPublicKey: %v", err)
			}
			if !bytes.Contains(got, []byte("BEGIN PUBLIC KEY")) {
				t.Fatalf("unexpected pem: %q", got)
			}
		})
	}
}

func TestExternalRegisterAndUnregister(t *testing.T) {
	priv, pub := testRSAKeys(t)
	var seenMethod string
	var seenPath string
	var gotPayload ExternalRegisterRequest

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config/rsa/publickey":
			_ = json.NewEncoder(w).Encode(map[string]any{"Data": map[string]any{"publickey": string(pub)}})
		case "/appstore/expand/register", "/appstore/expand/register/delete":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			seenMethod = r.Method
			seenPath = r.URL.Path
			if err := r.ParseForm(); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			info := r.PostFormValue("info")
			if info == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"Message":"Info parameter is required."}`)
				return
			}
			plain, err := DecryptHybrid(info, priv)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := json.Unmarshal(plain, &gotPayload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	cli := NewLumicheraServiceClient()
	cli.HTTP = ts.Client()
	icon := IconPNGDataURL(makeValidPNGBytes(t))
	req := ExternalRegisterRequest{
		ID:              DefaultPluginID,
		Name:            "图文转向量",
		Type:            ExpandPluginType,
		URL:             "http://192.168.1.20:18080/",
		Key:             "unique-secret-key",
		Version:         "1.0.0",
		ProtocolVersion: "1",
		Icon:            icon,
		Author:          "Lumichera",
		Description:     "desc",
	}

	if err := cli.Register(context.Background(), ts.URL, req); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if seenMethod != http.MethodPost || seenPath != "/appstore/expand/register" {
		t.Fatalf("got %s %s, want POST /appstore/expand/register", seenMethod, seenPath)
	}
	if gotPayload.ID != DefaultPluginID || gotPayload.URL != "http://192.168.1.20:18080" || gotPayload.Key != "unique-secret-key" || gotPayload.Version != "1.0.0" || gotPayload.ProtocolVersion != "1" {
		t.Fatalf("unexpected payload: %+v", gotPayload)
	}
	tsVal, err := strconv.ParseInt(gotPayload.Timestamp, 10, 64)
	if err != nil || tsVal < time.Now().Unix()-10 || tsVal > time.Now().Unix()+10 {
		t.Fatalf("invalid timestamp %q", gotPayload.Timestamp)
	}

	if err := cli.Unregister(context.Background(), ts.URL, req); err != nil {
		t.Fatalf("Unregister: %v", err)
	}
	if seenMethod != http.MethodPost || seenPath != "/appstore/expand/register/delete" {
		t.Fatalf("got %s %s, want POST /appstore/expand/register/delete", seenMethod, seenPath)
	}
}

func TestExternalRegisterRejectsMissingVersionOrTypeFailClosed(t *testing.T) {
	cli := NewLumicheraServiceClient()
	icon := IconPNGDataURL(makeValidPNGBytes(t))
	if err := cli.Register(context.Background(), "http://127.0.0.1:9999", ExternalRegisterRequest{
		ID:              DefaultPluginID,
		Name:            "图文转向量",
		Type:            ExpandPluginType,
		URL:             "http://127.0.0.1:18080",
		Key:             "tok",
		Version:         "",
		ProtocolVersion: "1",
		Icon:            icon,
	}); !errors.Is(err, ErrVersionRequired) {
		t.Fatalf("expected ErrVersionRequired, got %v", err)
	}
	if err := cli.Register(context.Background(), "http://127.0.0.1:9999", ExternalRegisterRequest{
		ID:              DefaultPluginID,
		Name:            "图文转向量",
		Type:            "",
		URL:             "http://127.0.0.1:18080",
		Key:             "tok",
		Version:         "1.0.0",
		ProtocolVersion: "1",
		Icon:            icon,
	}); !errors.Is(err, ErrTypeRequired) {
		t.Fatalf("expected ErrTypeRequired, got %v", err)
	}
}

func TestExternalRegisterErrorMappingAndRetryClassification(t *testing.T) {
	_, pub := testRSAKeys(t)
	cases := []struct {
		code          int
		body          string
		wantSentinel  error
		wantRetryable bool
	}{
		{http.StatusBadRequest, `{"Code":"ErrBadReq","Message":"bad"}`, ErrLumicheraServiceBadRequest, false},
		{http.StatusUnauthorized, `{"Code":"ErrAuth","Message":"unauthorized"}`, ErrLumicheraServiceUnauthorized, false},
		{http.StatusForbidden, `{"Code":"ErrPerm","Message":"forbidden"}`, ErrLumicheraServiceForbidden, false},
		{http.StatusConflict, `{"Code":"ErrModeConflict","Message":"managed mode exists"}`, ErrLumicheraServiceModeConflict, false},
		{http.StatusConflict, `{"Code":"ErrBusy","Message":"temporary lock retry"}`, ErrLumicheraServiceConflict, true},
		{http.StatusInternalServerError, `{"Code":"ErrProbe","Message":"model failed"}`, ErrLumicheraServiceProbeFailed, false},
		{http.StatusServiceUnavailable, `{"Code":"ErrUnreachable","Message":"unreachable"}`, ErrLumicheraServiceUnreachable, true},
		{http.StatusTooManyRequests, `{"Code":"ErrRateLimit","Message":"slow down"}`, nil, true},
	}
	for _, tc := range cases {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/config/rsa/publickey" {
				_ = json.NewEncoder(w).Encode(map[string]any{"Data": map[string]any{"publickey": string(pub)}})
				return
			}
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, tc.body)
		}))
		cli := NewLumicheraServiceClient()
		cli.HTTP = ts.Client()
		err := cli.Register(context.Background(), ts.URL, ExternalRegisterRequest{
			ID:              DefaultPluginID,
			Name:            "图文转向量",
			Type:            ExpandPluginType,
			URL:             "http://127.0.0.1:18080",
			Key:             "tok",
			Version:         "1.0.0",
			ProtocolVersion: "1",
			Icon:            IconPNGDataURL(makeValidPNGBytes(t)),
		})
		ts.Close()
		if tc.wantSentinel != nil && !errors.Is(err, tc.wantSentinel) {
			t.Fatalf("status %d: got %v, want %v", tc.code, err, tc.wantSentinel)
		}
		gotRetry, _ := ClassifyRetry(err)
		if gotRetry != tc.wantRetryable {
			t.Fatalf("status %d (%s): retryable=%v want %v", tc.code, tc.body, gotRetry, tc.wantRetryable)
		}
	}
}

func TestValidateAppID(t *testing.T) {
	for _, ok := range []string{"lumichera_plugin_imgtext_to_vector", "remote_clip.gpu-01", "A1"} {
		if err := ValidateAppID(ok); err != nil {
			t.Fatalf("expected valid id %q, got %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".", "..", "a..b", "a/b", "a b", strings.Repeat("x", 129)} {
		if err := ValidateAppID(bad); err == nil {
			t.Fatalf("expected invalid id %q", bad)
		}
	}
}

func TestBuildManagedEnvExcludesLegacyVars(t *testing.T) {
	t.Setenv("LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AI_TOKEN", "legacy-token")
	t.Setenv("LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AI_PAIRS", "[]")
	t.Setenv("LUMICHERA_UI_LANGUAGE", "zh-Hans")

	cfg := DefaultConfig()
	cfg.TorchDevice = "cu128"
	env := buildManagedEnv(cfg)
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, forbidden := range []string{
		"LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AI_TOKEN=",
		"LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AI_PAIRS=",
		"LUMICHERA_UI_LANGUAGE=",
	} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("legacy env var %s must not be passed to child process", forbidden)
		}
	}
	if !strings.Contains(joined, "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_TORCH_DEVICE=cu128") {
		t.Fatalf("expected torch device env var in %s", joined)
	}
}

func TestRefreshStatusWaitsForChildListenPort(t *testing.T) {
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/model/status" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(ModelStatus{Status: "ready"})
	}))
	defer service.Close()
	port, err := strconv.Atoi(strings.TrimPrefix(service.URL, "http://127.0.0.1:"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenConfigStore(filepath.Join(t.TempDir(), "panel-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(func(c *Config) error {
		c.ServiceHost = "127.0.0.1"
		c.ServicePort = port
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	manager := NewServiceManager(store, t.TempDir())
	manager.cmd = &exec.Cmd{Process: &os.Process{Pid: os.Getpid()}}
	if status, err := manager.RefreshStatus(); err == nil {
		t.Fatalf("accepted a status from the configured port before the child confirmed listening: %+v", status)
	}
	_, _ = fmt.Fprintf(manager, "LUMICHERA_LISTEN %d\n", port)
	if status, err := manager.RefreshStatus(); err != nil || status.Status != "ready" {
		t.Fatalf("failed to read status from the confirmed port: %+v, %v", status, err)
	}
}

func TestServerEndToEndWithMockLumicheraService(t *testing.T) {
	priv, pub := testRSAKeys(t)
	var calls []string
	mockService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config/rsa/publickey":
			_ = json.NewEncoder(w).Encode(map[string]any{"Data": map[string]any{"publickey": string(pub)}})
		case "/appstore/expand/register", "/appstore/expand/register/delete":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if err := r.ParseForm(); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if _, err := DecryptHybrid(r.PostFormValue("info"), priv); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			calls = append(calls, r.Method+" "+r.URL.Path)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockService.Close)

	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "panel-config.json")
	store, err := OpenConfigStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	svcCli := NewLumicheraServiceClient()
	svcCli.HTTP = mockService.Client()
	srv := NewServer(store, NewServiceManager(store, pkgDir), svcCli, pkgDir)
	panelTS := httptest.NewServer(srv.Handler())
	t.Cleanup(panelTS.Close)

	// 0. Legacy /api/nas/* routes MUST return 404
	legacyChecks := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/nas/register"},
		{http.MethodPost, "/api/nas/0/register"},
		{http.MethodPost, "/api/nas/0/unregister"},
		{http.MethodPost, "/api/nas/0/cleanup-orphans"},
		{http.MethodDelete, "/api/nas/0"},
	}
	for _, lc := range legacyChecks {
		req, _ := http.NewRequest(lc.method, panelTS.URL+lc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", lc.method, lc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("legacy route %s %s expected 404, got %d", lc.method, lc.path, resp.StatusCode)
		}
	}

	// 1. Add and register to mock lumichera_service
	resp, err := http.Post(panelTS.URL+"/api/lumichera_service/register", "application/json", strings.NewReader(`{"name":"测试宿主","url":"`+mockService.URL+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register status=%d", resp.StatusCode)
	}

	// Verify /api/state and saved panel-config.json use only new keys
	stateResp, err := http.Get(panelTS.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	stateBody, _ := io.ReadAll(stateResp.Body)
	stateResp.Body.Close()
	if !strings.Contains(string(stateBody), `"lumichera_service_targets"`) || !strings.Contains(string(stateBody), `"lumichera_service_url"`) {
		t.Fatalf("/api/state missing new keys: %s", string(stateBody))
	}
	for _, forbidden := range []string{`"nas_targets"`, `"nas_url"`, `"registered":`, `"legacy_registered"`, `"legacy_confirmation_required"`} {
		if strings.Contains(string(stateBody), forbidden) {
			t.Fatalf("/api/state must not expose legacy key %s: %s", forbidden, string(stateBody))
		}
	}
	savedRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(savedRaw), `"lumichera_service_targets"`) || !strings.Contains(string(savedRaw), `"lumichera_service_url"`) {
		t.Fatalf("saved config missing new keys: %s", string(savedRaw))
	}
	for _, forbidden := range []string{`"nas_targets"`, `"nas_url"`, `"registered":`, `"legacy_registered"`, `"legacy_confirmation_required"`} {
		if strings.Contains(string(savedRaw), forbidden) {
			t.Fatalf("saved config must not write legacy key %s: %s", forbidden, string(savedRaw))
		}
	}

	// 2. Removed /cleanup-orphans route MUST return 404; unregister MUST clean both active and orphan snapshots
	resp, err = http.Post(panelTS.URL+"/api/lumichera_service/0/cleanup-orphans", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("removed cleanup-orphans route expected 404, got %d", resp.StatusCode)
	}
	_, err = store.Update(func(c *Config) error {
		c.LumicheraServiceTargets[0].OrphanSnapshots = []OrphanSnapshot{
			{
				Generation: 0,
				Snapshot: &RegistrationSnapshot{
					LumicheraServiceURL: mockService.URL,
					ServiceURL:          "http://127.0.0.1:18080",
					Token:               "orphan-tok",
					ID:                  DefaultPluginID,
					Name:                "图文转向量",
					Type:                ExpandPluginType,
					Version:             "1.0.0",
					ProtocolVersion:     "1",
				},
				LastError:  "stale",
				RecordedAt: time.Now().Format(time.RFC3339),
			},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. Unregister (cleans active + orphan snapshots and disables auto_restore)
	resp, err = http.Post(panelTS.URL+"/api/lumichera_service/0/unregister", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unregister status=%d", resp.StatusCode)
	}
	if len(store.Get().LumicheraServiceTargets[0].OrphanSnapshots) != 0 {
		t.Fatalf("expected orphan snapshots cleared on unregister")
	}
	if store.Get().LumicheraServiceTargets[0].AutoRestore {
		t.Fatalf("explicit unregister must disable auto_restore")
	}

	// 4. Re-register and delete (delete MUST send DELETE first)
	resp, err = http.Post(panelTS.URL+"/api/lumichera_service/0/register", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reregister status=%d", resp.StatusCode)
	}
	reqDel, _ := http.NewRequest(http.MethodDelete, panelTS.URL+"/api/lumichera_service/0", nil)
	resp, err = http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status=%d", resp.StatusCode)
	}

	wantCalls := []string{
		"POST /appstore/expand/register",
		"POST /appstore/expand/register/delete",
		"POST /appstore/expand/register/delete",
		"POST /appstore/expand/register",
		"POST /appstore/expand/register/delete",
	}
	if strings.Join(calls, ",") != strings.Join(wantCalls, ",") {
		t.Fatalf("calls=%v want %v", calls, wantCalls)
	}
}

func TestServerDeleteReturnsCanForceOnUnregisterFailure(t *testing.T) {
	_, pub := testRSAKeys(t)
	failDelete := false
	mockService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config/rsa/publickey":
			_ = json.NewEncoder(w).Encode(map[string]any{"Data": map[string]any{"publickey": string(pub)}})
		case "/appstore/expand/register":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/appstore/expand/register/delete":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if failDelete {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"Message":"Info parameter is required."}`)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockService.Close)

	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	store, err := OpenConfigStore(filepath.Join(t.TempDir(), "panel-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	svcCli := NewLumicheraServiceClient()
	svcCli.HTTP = mockService.Client()
	srv := NewServer(store, NewServiceManager(store, pkgDir), svcCli, pkgDir)
	panelTS := httptest.NewServer(srv.Handler())
	t.Cleanup(panelTS.Close)

	resp, err := http.Post(panelTS.URL+"/api/lumichera_service/register", "application/json", strings.NewReader(`{"name":"测试宿主","url":"`+mockService.URL+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register status=%d", resp.StatusCode)
	}

	failDelete = true
	reqDel, _ := http.NewRequest(http.MethodDelete, panelTS.URL+"/api/lumichera_service/0", nil)
	resp, err = http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatal(err)
	}
	var failBody struct {
		OK       bool   `json:"ok"`
		Error    string `json:"error"`
		CanForce bool   `json:"can_force"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&failBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || failBody.OK || !failBody.CanForce {
		t.Fatalf("expected 409 with can_force=true, got status=%d body=%+v", resp.StatusCode, failBody)
	}
	if len(store.Get().LumicheraServiceTargets) != 1 {
		t.Fatalf("target must be retained after failed non-forced delete")
	}

	reqForce, _ := http.NewRequest(http.MethodDelete, panelTS.URL+"/api/lumichera_service/0?force=true", nil)
	resp, err = http.DefaultClient.Do(reqForce)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("forced delete status=%d", resp.StatusCode)
	}
	if len(store.Get().LumicheraServiceTargets) != 0 {
		t.Fatalf("expected target removed after forced delete")
	}
}

func TestServerManifestInvalidBlocksRegistrationButExposesErrorInState(t *testing.T) {
	badManifest := strings.ReplaceAll(validExternalManifestJSON, `"external"`, `"managed"`)
	pkgDir := writeValidTestPackage(t, badManifest)
	tmp := t.TempDir()
	store, err := OpenConfigStore(filepath.Join(tmp, "panel-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(store, NewServiceManager(store, pkgDir), NewLumicheraServiceClient(), pkgDir)
	panelTS := httptest.NewServer(srv.Handler())
	t.Cleanup(panelTS.Close)

	resp, err := http.Get(panelTS.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Manifest ManifestView `json:"manifest"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st.Manifest.Valid || st.Manifest.Error == "" {
		t.Fatalf("expected invalid manifest error in /api/state, got %+v", st.Manifest)
	}

	// Registration must fail-closed (HTTP 400)
	regResp, err := http.Post(panelTS.URL+"/api/lumichera_service/register", "application/json", strings.NewReader(`{"name":"宿主","url":"http://127.0.0.1:8962"}`))
	if err != nil {
		t.Fatal(err)
	}
	regResp.Body.Close()
	if regResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 when manifest invalid, got %d", regResp.StatusCode)
	}

	// /icon.png must NOT fall back to hardcoded icon.png when manifest is invalid
	iconResp, err := http.Get(panelTS.URL + "/icon.png")
	if err != nil {
		t.Fatal(err)
	}
	iconResp.Body.Close()
	if iconResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected HTTP 404 for /icon.png when manifest invalid, got %d", iconResp.StatusCode)
	}
}

func TestStateMasksBearerTokenAndPanelAuthEnforced(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	tmp := t.TempDir()
	store, err := OpenConfigStore(filepath.Join(tmp, "panel-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	secretToken := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	_, _ = store.Update(func(c *Config) error {
		c.Token = secretToken
		return nil
	})
	srv := NewServer(store, NewServiceManager(store, pkgDir), NewLumicheraServiceClient(), pkgDir)
	srv.SetPanelAuthToken("panel-admin-secret")
	panelTS := httptest.NewServer(srv.Handler())
	t.Cleanup(panelTS.Close)

	// Without panel auth header -> 401
	unauthResp, err := http.Get(panelTS.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without panel auth token, got %d", unauthResp.StatusCode)
	}

	// With X-Panel-Token -> 200, and body MUST NOT contain full Bearer token
	req, _ := http.NewRequest(http.MethodGet, panelTS.URL+"/api/state", nil)
	req.Header.Set("X-Panel-Token", "panel-admin-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rawBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with panel auth token, got %d", resp.StatusCode)
	}
	if strings.Contains(string(rawBody), secretToken) {
		t.Fatalf("/api/state leaked full bearer token in response body")
	}
	var st struct {
		Config ConfigView `json:"config"`
	}
	if err := json.Unmarshal(rawBody, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Config.HasToken || st.Config.TokenMasked == "" || st.Config.TokenMasked == secretToken {
		t.Fatalf("unexpected masked token fields: %+v", st.Config)
	}

	// Loopback detection checks
	for _, lb := range []string{"127.0.0.1:18090", "[::1]:18090", "localhost:18090"} {
		if !IsLoopbackListenAddr(lb) {
			t.Fatalf("expected %q to be loopback", lb)
		}
	}
	for _, nonLB := range []string{"0.0.0.0:18090", ":18090", "[::]:18090", "192.168.1.20:18090"} {
		if IsLoopbackListenAddr(nonLB) {
			t.Fatalf("expected %q NOT to be loopback", nonLB)
		}
	}
}

func TestConfigRejectsLegacyAndUnknownFields(t *testing.T) {
	tmp := t.TempDir()
	cases := []struct {
		name      string
		raw       string
		wantField string
	}{
		{
			name:      "legacy nas_targets",
			raw:       `{"token":"t1","nas_targets":[]}`,
			wantField: "nas_targets",
		},
		{
			name:      "uppercase NAS_TARGETS",
			raw:       `{"token":"t1","NAS_TARGETS":[]}`,
			wantField: "NAS_TARGETS",
		},
		{
			name:      "legacy plugin_id",
			raw:       `{"token":"t1","plugin_id":"lumichera_plugin_imgtext_to_vector","lumichera_service_targets":[]}`,
			wantField: "plugin_id",
		},
		{
			name:      "legacy plugin_name",
			raw:       `{"token":"t1","plugin_name":"图文转向量","lumichera_service_targets":[]}`,
			wantField: "plugin_name",
		},
		{
			name:      "legacy description",
			raw:       `{"token":"t1","description":"desc","lumichera_service_targets":[]}`,
			wantField: "description",
		},
		{
			name:      "legacy author",
			raw:       `{"token":"t1","author":"Lumichera","lumichera_service_targets":[]}`,
			wantField: "author",
		},
		{
			name:      "legacy homepage",
			raw:       `{"token":"t1","homepage":"https://example.com","lumichera_service_targets":[]}`,
			wantField: "homepage",
		},
		{
			name:      "legacy target registered",
			raw:       `{"token":"t1","lumichera_service_targets":[{"name":"h","url":"http://127.0.0.1:8962","registered":true}]}`,
			wantField: "registered",
		},
		{
			name:      "legacy target legacy_registered",
			raw:       `{"token":"t1","lumichera_service_targets":[{"name":"h","url":"http://127.0.0.1:8962","legacy_registered":true}]}`,
			wantField: "legacy_registered",
		},
		{
			name:      "legacy target legacy_confirmation_required",
			raw:       `{"token":"t1","lumichera_service_targets":[{"name":"h","url":"http://127.0.0.1:8962","legacy_confirmation_required":true}]}`,
			wantField: "legacy_confirmation_required",
		},
		{
			name: "legacy nas_url in active_snapshot",
			raw: `{
				"token":"t1",
				"lumichera_service_targets":[{
					"name":"h",
					"url":"http://127.0.0.1:8962",
					"active_snapshot":{"nas_url":"http://127.0.0.1:8962"}
				}]
			}`,
			wantField: "nas_url",
		},
		{
			name: "legacy nas_url in pending_snapshot",
			raw: `{
				"token":"t1",
				"lumichera_service_targets":[{
					"name":"h",
					"url":"http://127.0.0.1:8962",
					"pending_snapshot":{"nas_url":"http://127.0.0.1:8962"}
				}]
			}`,
			wantField: "nas_url",
		},
		{
			name: "legacy nas_url in orphan_snapshots",
			raw: `{
				"token":"t1",
				"lumichera_service_targets":[{
					"name":"h",
					"url":"http://127.0.0.1:8962",
					"orphan_snapshots":[{"generation":1,"snapshot":{"nas_url":"http://127.0.0.1:8962"}}]
				}]
			}`,
			wantField: "nas_url",
		},
		{
			name: "uppercase NAS_URL in active_snapshot",
			raw: `{
				"token":"t1",
				"lumichera_service_targets":[{
					"name":"h",
					"url":"http://127.0.0.1:8962",
					"active_snapshot":{"NAS_URL":"http://127.0.0.1:8962"}
				}]
			}`,
			wantField: "NAS_URL",
		},
		{
			name:      "unknown root field",
			raw:       `{"token":"t1","unexpected_option":123,"lumichera_service_targets":[]}`,
			wantField: "unexpected_option",
		},
		{
			name:      "trailing json value",
			raw:       `{"token":"t1","lumichera_service_targets":[]} {"extra":1}`,
			wantField: "trailing",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(tmp, strings.ReplaceAll(tc.name, " ", "_")+".json")
			if err := os.WriteFile(p, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := OpenConfigStore(p)
			if err == nil {
				t.Fatalf("expected OpenConfigStore to reject %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantField) {
				t.Fatalf("expected error to mention %q, got %v", tc.wantField, err)
			}
		})
	}
}

func TestConfigCurrentSchemaRoundTripAndExampleConfig(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "current.json")
	currentJSON := `{
		"service_host": "127.0.0.1",
		"service_port": 18080,
		"token": "secret-token-value-1234567890",
		"lumichera_service_targets": [
			{
				"name": "现行宿主",
				"url": "http://192.168.10.2:8962/",
				"auto_restore": true,
				"desired_state": "registered",
				"current_state": "registered",
				"generation": 3,
				"applied_generation": 3,
				"active_snapshot": {
					"lumichera_service_url": "http://192.168.10.2:8962",
					"service_url": "http://192.168.10.3:18080",
					"token": "secret-token-value-1234567890",
					"id": "lumichera_plugin_imgtext_to_vector",
					"name": "图文转向量",
					"type": "ImageTextToVector",
					"version": "1.0.0",
					"protocol_version": "1"
				},
				"pending_snapshot": {
					"lumichera_service_url": "http://192.168.10.9:8962",
					"service_url": "http://192.168.10.3:18080",
					"token": "tok-new",
					"id": "lumichera_plugin_imgtext_to_vector",
					"name": "图文转向量",
					"type": "ImageTextToVector",
					"version": "1.0.0",
					"protocol_version": "1"
				},
				"orphan_snapshots": [
					{
						"generation": 1,
						"snapshot": {
							"lumichera_service_url": "http://192.168.10.1:8962",
							"service_url": "http://192.168.10.3:18080",
							"token": "tok-old",
							"id": "lumichera_plugin_imgtext_to_vector",
							"name": "图文转向量",
							"type": "ImageTextToVector",
							"version": "1.0.0",
							"protocol_version": "1"
						},
						"last_error": "timeout",
						"recorded_at": "2026-12-01T00:00:00Z"
					}
				]
			}
		]
	}`
	if err := os.WriteFile(cfgPath, []byte(currentJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenConfigStore(cfgPath)
	if err != nil {
		t.Fatalf("OpenConfigStore current: %v", err)
	}
	cfg := store.Get()
	if len(cfg.LumicheraServiceTargets) != 1 {
		t.Fatalf("expected 1 target, got %d", len(cfg.LumicheraServiceTargets))
	}
	tgt := cfg.LumicheraServiceTargets[0]
	if tgt.URL != "http://192.168.10.2:8962" {
		t.Fatalf("expected normalized target URL, got %q", tgt.URL)
	}
	if tgt.ActiveSnapshot == nil || tgt.ActiveSnapshot.LumicheraServiceURL != "http://192.168.10.2:8962" || tgt.ActiveSnapshot.Token != "secret-token-value-1234567890" {
		t.Fatalf("unexpected active snapshot: %+v", tgt.ActiveSnapshot)
	}
	if tgt.PendingSnapshot == nil || tgt.PendingSnapshot.LumicheraServiceURL != "http://192.168.10.9:8962" {
		t.Fatalf("unexpected pending snapshot: %+v", tgt.PendingSnapshot)
	}
	if len(tgt.OrphanSnapshots) != 1 || tgt.OrphanSnapshots[0].Snapshot.LumicheraServiceURL != "http://192.168.10.1:8962" {
		t.Fatalf("unexpected orphan snapshots: %+v", tgt.OrphanSnapshots)
	}

	viewBytes, err := json.Marshal(cfg.View())
	if err != nil {
		t.Fatal(err)
	}
	viewStr := string(viewBytes)
	if !strings.Contains(viewStr, `"lumichera_service_targets"`) || !strings.Contains(viewStr, `"lumichera_service_url"`) {
		t.Fatalf("ConfigView missing current keys: %s", viewStr)
	}
	for _, forbidden := range []string{`"nas_targets"`, `"nas_url"`, `"registered":`, `"legacy_registered"`, `"legacy_confirmation_required"`, "secret-token-value-1234567890"} {
		if strings.Contains(viewStr, forbidden) {
			t.Fatalf("ConfigView leaked forbidden field or secret %s: %s", forbidden, viewStr)
		}
	}

	if _, err := store.Update(func(c *Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	savedBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	savedStr := string(savedBytes)
	for _, forbidden := range []string{`"nas_targets"`, `"nas_url"`, `"registered":`, `"legacy_registered"`, `"legacy_confirmation_required"`} {
		if strings.Contains(savedStr, forbidden) {
			t.Fatalf("saved config wrote legacy key %s: %s", forbidden, savedStr)
		}
	}
	reopened, err := OpenConfigStore(cfgPath)
	if err != nil {
		t.Fatalf("reopen saved config: %v", err)
	}
	if len(reopened.Get().LumicheraServiceTargets) != 1 || reopened.Get().LumicheraServiceTargets[0].ActiveSnapshot.LumicheraServiceURL != "http://192.168.10.2:8962" {
		t.Fatalf("reopened config lost target/snapshot: %+v", reopened.Get().LumicheraServiceTargets)
	}

	// Verify tracked repo example config loads cleanly under strict decoding
	if _, err := OpenConfigStore(filepath.Join("..", "panel-config.example.json")); err != nil {
		t.Fatalf("panel-config.example.json failed strict load: %v", err)
	}
}

func TestNormalizeRejectsPlaceholderToken(t *testing.T) {
	for _, placeholder := range []string{
		"REPLACE_WITH_64_HEX_RANDOM_TOKEN",
		"replace_with_64_hex_random_token",
	} {
		cfg := DefaultConfig()
		cfg.Token = placeholder
		err := cfg.Normalize()
		if err == nil || !strings.Contains(err.Error(), "token must not be the example placeholder") {
			t.Fatalf("Normalize(%q) = %v, want placeholder rejection error", placeholder, err)
		}

		cfgPath := filepath.Join(t.TempDir(), "panel-config.json")
		raw, _ := json.Marshal(cfg)
		if writeErr := os.WriteFile(cfgPath, raw, 0600); writeErr != nil {
			t.Fatal(writeErr)
		}
		if _, openErr := OpenConfigStore(cfgPath); openErr == nil || !strings.Contains(openErr.Error(), "token must not be the example placeholder") {
			t.Fatalf("OpenConfigStore(%q) = %v, want placeholder rejection error", placeholder, openErr)
		}
	}
}

func TestPanelModelAliases(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	store, err := OpenConfigStore(filepath.Join(t.TempDir(), "panel-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(pkgDir, "models.json")
	if err := os.WriteFile(registry, []byte(`{"models":[{"name":"first"},{"name":"second"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(modelsConfigEnv, "models.json")
	if _, err := store.Update(func(c *Config) error {
		c.ModelsConfig = ""
		c.ModelName = "first"
		c.ModelWeightSHA256 = strings.Repeat("a", 64)
		c.ModelVersion = "1.0"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	manager := NewServiceManager(store, pkgDir)
	handler := NewServer(store, manager, nil, pkgDir).Handler()
	request := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
		if response.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, response.Code, want, response.Body)
		}
		return response
	}

	state := request(http.MethodGet, "/api/state", "", http.StatusOK)
	if !strings.Contains(state.Body.String(), `"models":["first","second"]`) {
		t.Fatalf("state did not expose deployment aliases: %s", state.Body)
	}
	request(http.MethodPost, "/api/config", `{"model_name":"unknown"}`, http.StatusBadRequest)
	if got := store.Get().ModelName; got != "first" {
		t.Fatalf("invalid alias replaced saved model with %q", got)
	}
	request(http.MethodPost, "/api/service/load", `{"model_name":"unknown","restart":true}`, http.StatusBadRequest)
	request(http.MethodPost, "/api/service/load", `{"model_name":"second","sha256":"invalid","restart":true}`, http.StatusBadRequest)
	request(http.MethodPost, "/api/config", `{"model_name":"second"}`, http.StatusOK)
	if got := store.Get().modelSelection(); got != (modelSelection{Name: "second"}) {
		t.Fatalf("switching saved alias carried old metadata: %+v", got)
	}

	secondRegistry := filepath.Join(pkgDir, "replacement.json")
	if err := os.WriteFile(secondRegistry, []byte(`[{"name":"third"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	state = request(http.MethodPost, "/api/config", `{"models_config":`+strconv.Quote(secondRegistry)+`}`, http.StatusOK)
	if !strings.Contains(state.Body.String(), `"models":["third"]`) || store.Get().ModelName != "" {
		t.Fatalf("replacement registry did not clear the unavailable selection: %s", state.Body)
	}
	if err := os.WriteFile(secondRegistry, []byte(`[{"name":"third"},{"name":"third"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	state = request(http.MethodGet, "/api/state", "", http.StatusOK)
	if !strings.Contains(state.Body.String(), `"models":[]`) || !strings.Contains(state.Body.String(), "重复别名") {
		t.Fatalf("invalid registry was advertised as selectable: %s", state.Body)
	}
}

func TestServerConfigRejectsLegacyAndUnknownFieldsWithoutOverwriting(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "panel-config.json")
	store, err := OpenConfigStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Update(func(c *Config) error {
		c.ServicePort = 19235
		c.ModelName = "chinese-clip-vit-large-patch14"
		c.AutoLoad = true
		c.AutoStart = true
		c.AdvertiseURL = "http://127.0.0.1:19235"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	diskBefore, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	srv := NewServer(store, NewServiceManager(store, pkgDir), NewLumicheraServiceClient(), pkgDir)
	panelTS := httptest.NewServer(srv.Handler())
	t.Cleanup(panelTS.Close)

	badPayloads := []struct {
		name      string
		body      string
		wantError string
	}{
		{"legacy plugin_id only", `{"plugin_id":"old-id"}`, "plugin_id"},
		{"mixed valid and legacy plugin_name", `{"service_port":18080,"plugin_name":"legacy"}`, "plugin_name"},
		{"legacy nas_targets", `{"nas_targets":[]}`, "nas_targets"},
		{"unknown field", `{"unknown_extra":true}`, "unknown_extra"},
		{"trailing json", `{"service_port":18080} {"extra":1}`, "trailing"},
		{"null body", `null`, "object"},
	}

	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Post(panelTS.URL+"/api/config", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			rawBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400 for %s, got %d (%s)", tc.name, resp.StatusCode, string(rawBody))
			}
			if !strings.Contains(string(rawBody), tc.wantError) {
				t.Fatalf("expected error body to contain %q, got %s", tc.wantError, string(rawBody))
			}

			gotCfg := store.Get()
			if gotCfg.ServicePort != 19235 || gotCfg.ModelName != "chinese-clip-vit-large-patch14" || !gotCfg.AutoLoad || !gotCfg.AutoStart {
				t.Fatalf("rejected POST /api/config mutated in-memory config: %+v", gotCfg)
			}
			diskAfter, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(diskBefore, diskAfter) {
				t.Fatalf("rejected POST /api/config modified on-disk config:\nbefore=%s\nafter=%s", string(diskBefore), string(diskAfter))
			}
		})
	}

	// Oversized request (> 1 MiB), including a second JSON value past the 1 MiB boundary,
	// must be rejected BEFORE decoding or mutating config (both known Content-Length and chunked).
	oversizedTrailing := `{"service_port":18080}` + strings.Repeat(" ", maxStrictJSONBodyBytes) + `{"extra":1}`
	for _, chunked := range []bool{false, true} {
		name := "oversized_known_length"
		var body io.Reader = strings.NewReader(oversizedTrailing)
		if chunked {
			name = "oversized_chunked"
			body = struct{ io.Reader }{strings.NewReader(oversizedTrailing)}
		}
		t.Run(name, func(t *testing.T) {
			resp, err := http.Post(panelTS.URL+"/api/config", "application/json", body)
			if err != nil {
				t.Fatal(err)
			}
			rawBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusRequestEntityTooLarge {
				t.Fatalf("expected 413 for %s, got %d (%s)", name, resp.StatusCode, string(rawBody))
			}
			gotCfg := store.Get()
			if gotCfg.ServicePort != 19235 || gotCfg.ModelName != "chinese-clip-vit-large-patch14" || !gotCfg.AutoLoad || !gotCfg.AutoStart {
				t.Fatalf("oversized POST /api/config mutated in-memory config: %+v", gotCfg)
			}
			diskAfter, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(diskBefore, diskAfter) {
				t.Fatalf("oversized POST /api/config modified on-disk config")
			}
		})
	}

	// Partial valid update should only update specified fields without zeroing omitted settings
	resp, err := http.Post(panelTS.URL+"/api/config", "application/json", strings.NewReader(`{"service_port":19236}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid partial config update, got %d", resp.StatusCode)
	}
	afterValid := store.Get()
	if afterValid.ServicePort != 19236 || afterValid.ModelName != "chinese-clip-vit-large-patch14" || !afterValid.AutoLoad || !afterValid.AutoStart {
		t.Fatalf("valid partial config update corrupted existing fields: %+v", afterValid)
	}

	// Register endpoint also rejects unknown legacy field nas_url
	regResp, err := http.Post(panelTS.URL+"/api/lumichera_service/register", "application/json", strings.NewReader(`{"name":"h","nas_url":"http://127.0.0.1:8962"}`))
	if err != nil {
		t.Fatal(err)
	}
	regBody, _ := io.ReadAll(regResp.Body)
	regResp.Body.Close()
	if regResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(regBody), "nas_url") {
		t.Fatalf("expected 400 mentioning nas_url, got %d (%s)", regResp.StatusCode, string(regBody))
	}
}
