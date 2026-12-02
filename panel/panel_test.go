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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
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
	plain := []byte(`{"id":"lumichera_plugin_imgtext_to_vector","type":"LumicheraPluginImgTextToVector","key":"tok-123"}`)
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

			cli := NewNASClient()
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
	var gotPayload ExternalRegisterRequest

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config/rsa/publickey":
			_ = json.NewEncoder(w).Encode(map[string]any{"Data": map[string]any{"publickey": string(pub)}})
		case "/appstore/expand/register":
			seenMethod = r.Method
			raw, _ := io.ReadAll(r.Body)
			vals, err := url.ParseQuery(string(raw))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			plain, err := DecryptHybrid(vals.Get("info"), priv)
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

	cli := NewNASClient()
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
	if seenMethod != http.MethodPost {
		t.Fatalf("method=%s want POST", seenMethod)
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
	if seenMethod != http.MethodDelete {
		t.Fatalf("method=%s want DELETE", seenMethod)
	}
}

func TestExternalRegisterRejectsMissingVersionOrTypeFailClosed(t *testing.T) {
	cli := NewNASClient()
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
		{http.StatusBadRequest, `{"Code":"ErrBadReq","Message":"bad"}`, ErrNASBadRequest, false},
		{http.StatusUnauthorized, `{"Code":"ErrAuth","Message":"unauthorized"}`, ErrNASUnauthorized, false},
		{http.StatusForbidden, `{"Code":"ErrPerm","Message":"forbidden"}`, ErrNASForbidden, false},
		{http.StatusConflict, `{"Code":"ErrModeConflict","Message":"managed mode exists"}`, ErrNASModeConflict, false},
		{http.StatusConflict, `{"Code":"ErrBusy","Message":"temporary lock retry"}`, ErrNASConflict, true},
		{http.StatusInternalServerError, `{"Code":"ErrProbe","Message":"model failed"}`, ErrNASProbeFailed, false},
		{http.StatusServiceUnavailable, `{"Code":"ErrUnreachable","Message":"unreachable"}`, ErrNASUnreachable, true},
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
		cli := NewNASClient()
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

func TestServerEndToEndWithMockNAS(t *testing.T) {
	priv, pub := testRSAKeys(t)
	var methods []string
	mockNAS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config/rsa/publickey":
			_ = json.NewEncoder(w).Encode(map[string]any{"Data": map[string]any{"publickey": string(pub)}})
		case "/appstore/expand/register":
			raw, _ := io.ReadAll(r.Body)
			vals, _ := url.ParseQuery(string(raw))
			if _, err := DecryptHybrid(vals.Get("info"), priv); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			methods = append(methods, r.Method)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockNAS.Close)

	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	tmp := t.TempDir()
	store, err := OpenConfigStore(filepath.Join(tmp, "panel-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	nasCli := NewNASClient()
	nasCli.HTTP = mockNAS.Client()
	srv := NewServer(store, NewServiceManager(store, pkgDir), nasCli, pkgDir)
	panelTS := httptest.NewServer(srv.Handler())
	t.Cleanup(panelTS.Close)

	// 1. Add and register to mock NAS
	resp, err := http.Post(panelTS.URL+"/api/nas/register", "application/json", strings.NewReader(`{"name":"测试NAS","url":"`+mockNAS.URL+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register status=%d", resp.StatusCode)
	}

	// 2. Unregister (disables auto_restore)
	resp, err = http.Post(panelTS.URL+"/api/nas/0/unregister", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unregister status=%d", resp.StatusCode)
	}
	if store.Get().NASTargets[0].AutoRestore {
		t.Fatalf("explicit unregister must disable auto_restore")
	}

	// 3. Re-register and delete (delete MUST send DELETE first)
	resp, err = http.Post(panelTS.URL+"/api/nas/0/register", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	reqDel, _ := http.NewRequest(http.MethodDelete, panelTS.URL+"/api/nas/0", nil)
	resp, err = http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status=%d", resp.StatusCode)
	}

	wantMethods := []string{http.MethodPost, http.MethodDelete, http.MethodPost, http.MethodDelete}
	if strings.Join(methods, ",") != strings.Join(wantMethods, ",") {
		t.Fatalf("methods=%v want %v", methods, wantMethods)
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
	srv := NewServer(store, NewServiceManager(store, pkgDir), NewNASClient(), pkgDir)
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
	regResp, err := http.Post(panelTS.URL+"/api/nas/register", "application/json", strings.NewReader(`{"name":"NAS","url":"http://127.0.0.1:8962"}`))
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
	srv := NewServer(store, NewServiceManager(store, pkgDir), NewNASClient(), pkgDir)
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

func TestConfigLegacyIdentityConflictBlocksRegistration(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "panel-config.json")
	legacyJSON := `{
		"service_host": "127.0.0.1",
		"service_port": 18080,
		"token": "abc",
		"plugin_id": "conflicting-custom-id",
		"nas_targets": []
	}`
	if err := os.WriteFile(cfgPath, []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenConfigStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), NewNASClient(), pkgDir)
	if err := reg.AddAndRegister(context.Background(), "NAS", "http://127.0.0.1:8962"); !errors.Is(err, ErrIdentityConflict) {
		t.Fatalf("expected ErrIdentityConflict, got %v", err)
	}
}
