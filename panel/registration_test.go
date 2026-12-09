package panel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recordedLumicheraServiceCall struct {
	Method  string
	Path    string
	Payload ExternalRegisterRequest
}

type mockLumicheraServiceHarness struct {
	server  *httptest.Server
	mu      sync.Mutex
	calls   []recordedLumicheraServiceCall
	handler func(method string, payload ExternalRegisterRequest) (int, string)
}

func newMockLumicheraServiceHarness(t *testing.T, handler func(method string, payload ExternalRegisterRequest) (int, string)) *mockLumicheraServiceHarness {
	t.Helper()
	priv, pub := testRSAKeys(t)
	h := &mockLumicheraServiceHarness{handler: handler}
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			plain, err := DecryptHybrid(r.PostFormValue("info"), priv)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var p ExternalRegisterRequest
			if err := json.Unmarshal(plain, &p); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			op := http.MethodPost
			if r.URL.Path == "/appstore/expand/register/delete" {
				op = http.MethodDelete
			}
			h.mu.Lock()
			h.calls = append(h.calls, recordedLumicheraServiceCall{Method: op, Path: r.URL.Path, Payload: p})
			fn := h.handler
			h.mu.Unlock()
			status := http.StatusOK
			body := `{"ok":true}`
			if fn != nil {
				status, body = fn(op, p)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.server.Close)
	return h
}

func (h *mockLumicheraServiceHarness) Calls() []recordedLumicheraServiceCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]recordedLumicheraServiceCall, len(h.calls))
	copy(out, h.calls)
	return out
}

func (h *mockLumicheraServiceHarness) SetHandler(fn func(method string, payload ExternalRegisterRequest) (int, string)) {
	h.mu.Lock()
	h.handler = fn
	h.mu.Unlock()
}

func TestUnregisterUsesSavedSnapshotOnlyAndAutoRestoreRespectsState(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	svc := newMockLumicheraServiceHarness(t, nil)

	cfgPath := filepath.Join(t.TempDir(), "panel-config.json")
	rawCfg := `{
		"service_host": "127.0.0.1",
		"service_port": 18080,
		"advertise_url": "http://192.168.1.99:18080",
		"token": "tok-current-new",
		"lumichera_service_targets": [
			{
				"name": "未注册目标",
				"url": "` + svc.server.URL + `",
				"auto_restore": false,
				"desired_state": "unregistered",
				"current_state": "unregistered"
			}
		]
	}`
	if err := os.WriteFile(cfgPath, []byte(rawCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := OpenConfigStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	svcCli := NewLumicheraServiceClient()
	svcCli.HTTP = svc.server.Client()
	reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), svcCli, pkgDir)

	// 1. Target with auto_restore=false / desired_state=unregistered MUST NOT auto-register on start
	reg.OnServiceStarted()
	reg.Wait()
	if len(svc.Calls()) != 0 {
		t.Fatalf("auto_restore=false target must not auto-register, got %d calls", len(svc.Calls()))
	}

	// 2. Unregister with no saved snapshots MUST NOT synthesize a DELETE from current config/manifest
	if err := reg.UnregisterTarget(context.Background(), 0); err != nil {
		t.Fatalf("UnregisterTarget without snapshot: %v", err)
	}
	if len(svc.Calls()) != 0 {
		t.Fatalf("unregister without saved snapshots must not send DELETE, got %+v", svc.Calls())
	}
	afterNoSnap := store.Get().LumicheraServiceTargets[0]
	if afterNoSnap.CurrentState != CurrentUnregistered || afterNoSnap.DesiredState != DesiredUnregistered || afterNoSnap.AutoRestore {
		t.Fatalf("expected clean unregistered target, got %+v", afterNoSnap)
	}

	// 3. Target with frozen active_snapshot MUST send DELETE using the historical snapshot binding, not mutated config
	_, err = store.Update(func(c *Config) error {
		c.LumicheraServiceTargets[0].AutoRestore = true
		c.LumicheraServiceTargets[0].DesiredState = DesiredRegistered
		c.LumicheraServiceTargets[0].CurrentState = CurrentRegistered
		c.LumicheraServiceTargets[0].Generation = 2
		c.LumicheraServiceTargets[0].AppliedGeneration = 2
		c.LumicheraServiceTargets[0].ActiveSnapshot = &RegistrationSnapshot{
			LumicheraServiceURL: svc.server.URL,
			ServiceURL:          "http://192.168.1.10:18080",
			Token:               "tok-historical-frozen",
			ID:                  DefaultPluginID,
			Name:                "图文转向量",
			Type:                ExpandPluginType,
			Version:             "0.9.0",
			ProtocolVersion:     "1",
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UnregisterTarget(context.Background(), 0); err != nil {
		t.Fatalf("UnregisterTarget with frozen snapshot: %v", err)
	}
	calls := svc.Calls()
	if len(calls) != 1 || calls[0].Method != http.MethodDelete {
		t.Fatalf("expected single DELETE call, got %+v", calls)
	}
	if calls[0].Payload.Key != "tok-historical-frozen" || calls[0].Payload.URL != "http://192.168.1.10:18080" || calls[0].Payload.Version != "0.9.0" {
		t.Fatalf("DELETE must use historical snapshot binding, got %+v", calls[0].Payload)
	}
	afterUnreg := store.Get().LumicheraServiceTargets[0]
	if afterUnreg.ActiveSnapshot != nil || afterUnreg.AutoRestore || afterUnreg.CurrentState != CurrentUnregistered {
		t.Fatalf("expected cleaned unregistered state after DELETE, got %+v", afterUnreg)
	}

	// 4. Explicit RegisterTarget registers with current config/manifest and enables auto_restore
	if err := reg.RegisterTarget(context.Background(), 0); err != nil {
		t.Fatalf("RegisterTarget: %v", err)
	}
	afterReg := store.Get().LumicheraServiceTargets[0]
	if !afterReg.AutoRestore || afterReg.CurrentState != CurrentRegistered || afterReg.ActiveSnapshot == nil || afterReg.ActiveSnapshot.Token != "tok-current-new" {
		t.Fatalf("expected registered target with current snapshot, got %+v", afterReg)
	}
}

func TestTokenAndURLChangeEnforcesOldDeleteBeforeNewPost(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	nas := newMockLumicheraServiceHarness(t, nil)

	cfgPath := filepath.Join(t.TempDir(), "panel-config.json")
	store, err := OpenConfigStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.Update(func(c *Config) error {
		c.Token = "token-v1"
		c.AdvertiseURL = "http://192.168.1.10:18080"
		return nil
	})
	nasCli := NewLumicheraServiceClient()
	nasCli.HTTP = nas.server.Client()
	reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), nasCli, pkgDir)
	reg.BaseBackoff = 10 * time.Millisecond
	reg.MaxBackoff = 20 * time.Millisecond

	// Initial registration with token-v1 + URL v1
	if err := reg.AddAndRegister(context.Background(), "NAS", nas.server.URL); err != nil {
		t.Fatalf("initial register: %v", err)
	}

	// Change Token + AdvertiseURL, but force DELETE to fail first -> MUST NOT send new POST!
	nas.SetHandler(func(method string, payload ExternalRegisterRequest) (int, string) {
		if method == http.MethodDelete {
			return http.StatusUnauthorized, `{"Code":"ErrAuth","Message":"old delete rejected"}`
		}
		return http.StatusOK, `{"ok":true}`
	})
	_, _ = store.Update(func(c *Config) error {
		c.Token = "token-v2"
		c.AdvertiseURL = "http://192.168.1.20:18080"
		return nil
	})
	reg.OnConfigOrManifestChanged()
	reg.Wait()

	calls := nas.Calls()
	if len(calls) != 2 {
		t.Fatalf("expected [POST v1, DELETE v1(failed)], got %d calls: %+v", len(calls), calls)
	}
	if calls[1].Method != http.MethodDelete || calls[1].Payload.Key != "token-v1" || calls[1].Payload.URL != "http://192.168.1.10:18080" {
		t.Fatalf("expected DELETE using old frozen snapshot, got %+v", calls[1])
	}
	if store.Get().LumicheraServiceTargets[0].ActiveSnapshot == nil || store.Get().LumicheraServiceTargets[0].ActiveSnapshot.Token != "token-v1" {
		t.Fatalf("failed old DELETE must preserve active_snapshot")
	}

	// Now allow DELETE to succeed -> strictly executes old DELETE (v1) then new POST (v2)
	nas.SetHandler(nil)
	if err := reg.RegisterTarget(context.Background(), 0); err != nil {
		t.Fatalf("reconcile after fixing DELETE: %v", err)
	}
	calls = nas.Calls()
	if len(calls) != 4 {
		t.Fatalf("expected 4 total calls, got %d", len(calls))
	}
	if calls[2].Method != http.MethodDelete || calls[2].Payload.Key != "token-v1" || calls[2].Payload.URL != "http://192.168.1.10:18080" {
		t.Fatalf("call 2 must be DELETE old snapshot, got %+v", calls[2])
	}
	if calls[3].Method != http.MethodPost || calls[3].Payload.Key != "token-v2" || calls[3].Payload.URL != "http://192.168.1.20:18080" {
		t.Fatalf("call 3 must be POST new snapshot, got %+v", calls[3])
	}
	tAfter := store.Get().LumicheraServiceTargets[0]
	if tAfter.ActiveSnapshot == nil || tAfter.ActiveSnapshot.Token != "token-v2" || tAfter.AppliedGeneration != tAfter.Generation {
		t.Fatalf("unexpected post-rotation state: %+v", tAfter)
	}
}

func TestBoundedRetryAndNonRetryableErrors(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)

	// 1) Replayable 409/503 retries and recovers
	var attempts atomic.Int32
	nasRetry := newMockLumicheraServiceHarness(t, func(method string, _ ExternalRegisterRequest) (int, string) {
		n := attempts.Add(1)
		if n == 1 {
			return http.StatusConflict, `{"Code":"ErrBusy","Message":"temporary lock"}`
		}
		if n == 2 {
			return http.StatusServiceUnavailable, `{"Code":"ErrWait","Message":"warming up"}`
		}
		return http.StatusOK, `{"ok":true}`
	})
	store1, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c1.json"))
	cli1 := NewLumicheraServiceClient()
	cli1.HTTP = nasRetry.server.Client()
	reg1 := NewRegistrationManager(store1, NewServiceManager(store1, pkgDir), cli1, pkgDir)
	reg1.MaxRetries = 4
	reg1.BaseBackoff = 10 * time.Millisecond
	reg1.MaxBackoff = 25 * time.Millisecond

	_ = reg1.AddAndRegister(context.Background(), "NAS", nasRetry.server.URL)
	reg1.Wait()
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts to recover, got %d", attempts.Load())
	}
	if store1.Get().LumicheraServiceTargets[0].CurrentState != CurrentRegistered {
		t.Fatalf("expected registered after retry recovery, got %+v", store1.Get().LumicheraServiceTargets[0])
	}

	// 2) 401/403/mode conflict MUST NOT auto-retry
	var noRetryAttempts atomic.Int32
	nasAuthFail := newMockLumicheraServiceHarness(t, func(method string, _ ExternalRegisterRequest) (int, string) {
		noRetryAttempts.Add(1)
		return http.StatusUnauthorized, `{"Code":"ErrAuth","Message":"bad token"}`
	})
	store2, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c2.json"))
	cli2 := NewLumicheraServiceClient()
	cli2.HTTP = nasAuthFail.server.Client()
	reg2 := NewRegistrationManager(store2, NewServiceManager(store2, pkgDir), cli2, pkgDir)
	reg2.MaxRetries = 4
	reg2.BaseBackoff = 10 * time.Millisecond
	_ = reg2.AddAndRegister(context.Background(), "NAS", nasAuthFail.server.URL)
	reg2.Wait()
	if noRetryAttempts.Load() != 1 {
		t.Fatalf("401 must not auto-retry, got %d attempts", noRetryAttempts.Load())
	}
}

func TestStaleGenerationResultIsDiscardedAndCompensated(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	gate := make(chan struct{})
	started := make(chan struct{}, 1)

	nas := newMockLumicheraServiceHarness(t, func(method string, payload ExternalRegisterRequest) (int, string) {
		if method == http.MethodPost && payload.Key == "tok-gen1" {
			select {
			case started <- struct{}{}:
			default:
			}
			<-gate
		}
		return http.StatusOK, `{"ok":true}`
	})
	store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
	_, _ = store.Update(func(c *Config) error {
		c.Token = "tok-gen1"
		return nil
	})
	cli := NewLumicheraServiceClient()
	cli.HTTP = nas.server.Client()
	reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)

	doneGen1 := make(chan error, 1)
	go func() {
		doneGen1 <- reg.AddAndRegister(context.Background(), "NAS", nas.server.URL)
	}()

	<-started
	// Start explicit unregister (gen 2) concurrently while gen 1 POST is in flight;
	// UnregisterTarget will wait for gen 1 worker to finish its compensating DELETE.
	unregDone := make(chan error, 1)
	go func() {
		unregDone <- reg.UnregisterTarget(context.Background(), 0)
	}()
	time.Sleep(30 * time.Millisecond)
	close(gate)

	if err := <-unregDone; err != nil {
		t.Fatalf("UnregisterTarget gen2: %v", err)
	}
	<-doneGen1
	reg.Wait()

	finalTarget := store.Get().LumicheraServiceTargets[0]
	if finalTarget.DesiredState != DesiredUnregistered || finalTarget.CurrentState != CurrentUnregistered || finalTarget.ActiveSnapshot != nil {
		t.Fatalf("stale generation 1 corrupted state of generation 2: %+v", finalTarget)
	}
	if len(finalTarget.OrphanSnapshots) != 0 {
		t.Fatalf("expected no orphans after successful compensating DELETE, got %+v", finalTarget.OrphanSnapshots)
	}

	calls := nas.Calls()
	if len(calls) < 2 {
		t.Fatalf("expected POST(gen1) followed by compensating DELETE(gen1), got %+v", calls)
	}
	if calls[0].Method != http.MethodPost || calls[0].Payload.Key != "tok-gen1" {
		t.Fatalf("expected first call POST(tok-gen1), got %+v", calls[0])
	}
	last := calls[len(calls)-1]
	if last.Method != http.MethodDelete || last.Payload.Key != "tok-gen1" {
		t.Fatalf("expected compensating DELETE(tok-gen1), got %+v", last)
	}
}

func TestStaleGenerationCompensatingDeleteFailurePersistsOrphan(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	gate := make(chan struct{})
	started := make(chan struct{}, 1)

	nas := newMockLumicheraServiceHarness(t, func(method string, payload ExternalRegisterRequest) (int, string) {
		if method == http.MethodPost && payload.Key == "tok-orphan" {
			select {
			case started <- struct{}{}:
			default:
			}
			<-gate
			return http.StatusOK, `{"ok":true}`
		}
		if method == http.MethodDelete {
			return http.StatusServiceUnavailable, `{"Message":"nas unreachable during compensation"}`
		}
		return http.StatusOK, `{"ok":true}`
	})
	store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
	_, _ = store.Update(func(c *Config) error {
		c.Token = "tok-orphan"
		return nil
	})
	cli := NewLumicheraServiceClient()
	cli.HTTP = nas.server.Client()
	reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)

	doneGen1 := make(chan error, 1)
	go func() {
		doneGen1 <- reg.AddAndRegister(context.Background(), "NAS", nas.server.URL)
	}()

	<-started
	unregDone := make(chan error, 1)
	go func() {
		unregDone <- reg.UnregisterTarget(context.Background(), 0)
	}()
	time.Sleep(30 * time.Millisecond)
	close(gate)

	// UnregisterTarget waits for gen 1 worker + orphan cleanup and MUST return error when DELETE fails!
	if err := <-unregDone; err == nil {
		t.Fatalf("UnregisterTarget must NOT return nil when compensating DELETE fails")
	}
	<-doneGen1
	reg.Wait()

	// Compensating DELETE failed -> orphan snapshot MUST be persisted and state MUST NOT claim clean unregistered!
	tgt := store.Get().LumicheraServiceTargets[0]
	if len(tgt.OrphanSnapshots) != 1 || tgt.OrphanSnapshots[0].Snapshot.Token != "tok-orphan" {
		t.Fatalf("expected persisted orphan snapshot for tok-orphan, got %+v", tgt.OrphanSnapshots)
	}
	if tgt.CurrentState == CurrentUnregistered {
		t.Fatalf("target must NOT claim unregistered cleanly while compensating DELETE failed: %+v", tgt)
	}

	// Non-forced delete MUST be blocked while orphan exists
	if err := reg.DeleteTarget(context.Background(), 0, false); !errors.Is(err, ErrUnregisterBeforeDel) {
		t.Fatalf("expected ErrUnregisterBeforeDel with pending orphan, got %v", err)
	}

	// Once NAS accepts DELETE, UnregisterTarget removes orphan and restores clean unregistered state
	nas.SetHandler(nil)
	if err := reg.UnregisterTarget(context.Background(), 0); err != nil {
		t.Fatalf("UnregisterTarget: %v", err)
	}
	cleaned := store.Get().LumicheraServiceTargets[0]
	if len(cleaned.OrphanSnapshots) != 0 || cleaned.CurrentState != CurrentUnregistered {
		t.Fatalf("expected clean unregistered state after orphan cleanup, got %+v", cleaned)
	}
}

func TestDefiniteRejectionClearsPendingSnapshotWithoutFakeOrphans(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	nas := newMockLumicheraServiceHarness(t, func(method string, _ ExternalRegisterRequest) (int, string) {
		if method == http.MethodPost {
			return http.StatusForbidden, `{"Code":"ErrRegistryIdentity","Message":"plugin requires verified package identity"}`
		}
		return http.StatusBadRequest, `{"Message":"DELETE should not be called for never-registered target"}`
	})

	store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
	cli := NewLumicheraServiceClient()
	cli.HTTP = nas.server.Client()
	reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)

	if err := reg.AddAndRegister(context.Background(), "NAS", nas.server.URL); !errors.Is(err, ErrLumicheraServiceForbidden) {
		t.Fatalf("expected ErrLumicheraServiceForbidden, got %v", err)
	}
	reg.Wait()

	tgt := store.Get().LumicheraServiceTargets[0]
	if tgt.CurrentState != CurrentUnregistered {
		t.Fatalf("expected unregistered after definite 403, got %+v", tgt)
	}
	if tgt.PendingSnapshot != nil {
		t.Fatalf("PendingSnapshot must be cleared after definite non-retryable rejection, got %+v", tgt.PendingSnapshot)
	}
	if len(tgt.OrphanSnapshots) != 0 {
		t.Fatalf("expected zero orphan snapshots after definite 403, got %+v", tgt.OrphanSnapshots)
	}

	// Changing token and re-attempting registration must NOT promote previous rejected attempt into orphan_snapshots
	if _, err := store.Update(func(c *Config) error {
		c.Token = "new-token-after-403"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterTarget(context.Background(), 0); !errors.Is(err, ErrLumicheraServiceForbidden) {
		t.Fatalf("expected ErrLumicheraServiceForbidden on retry, got %v", err)
	}
	reg.Wait()
	tgt = store.Get().LumicheraServiceTargets[0]
	if tgt.PendingSnapshot != nil || len(tgt.OrphanSnapshots) != 0 {
		t.Fatalf("rejected re-register must not create pending or orphan snapshots: pending=%+v orphans=%+v", tgt.PendingSnapshot, tgt.OrphanSnapshots)
	}

	// Unregister and non-forced delete must succeed cleanly WITHOUT sending any DELETE
	if err := reg.UnregisterTarget(context.Background(), 0); err != nil {
		t.Fatalf("UnregisterTarget after definite rejection failed: %v", err)
	}
	if err := reg.DeleteTarget(context.Background(), 0, false); err != nil {
		t.Fatalf("DeleteTarget after definite rejection failed: %v", err)
	}
	if len(store.Get().LumicheraServiceTargets) != 0 {
		t.Fatalf("expected target deleted cleanly")
	}
	for _, c := range nas.Calls() {
		if c.Method == http.MethodDelete {
			t.Fatalf("unexpected DELETE call for never-registered target: %+v", nas.Calls())
		}
	}
}

func TestDeleteTargetRetainsRecordOnUnregisterFailureUnlessForced(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	nas := newMockLumicheraServiceHarness(t, nil)
	store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
	cli := NewLumicheraServiceClient()
	cli.HTTP = nas.server.Client()
	reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)

	if err := reg.AddAndRegister(context.Background(), "NAS", nas.server.URL); err != nil {
		t.Fatal(err)
	}

	// Make DELETE fail
	nas.SetHandler(func(method string, _ ExternalRegisterRequest) (int, string) {
		if method == http.MethodDelete {
			return http.StatusServiceUnavailable, `{"Message":"nas offline"}`
		}
		return http.StatusOK, `{"ok":true}`
	})

	if err := reg.DeleteTarget(context.Background(), 0, false); !errors.Is(err, ErrUnregisterBeforeDel) {
		t.Fatalf("expected ErrUnregisterBeforeDel, got %v", err)
	}
	if len(store.Get().LumicheraServiceTargets) != 1 || store.Get().LumicheraServiceTargets[0].ActiveSnapshot == nil {
		t.Fatalf("target and active_snapshot must be retained after failed delete")
	}

	// Explicit force cleanup removes local record
	if err := reg.DeleteTarget(context.Background(), 0, true); err != nil {
		t.Fatalf("forced delete failed: %v", err)
	}
	if len(store.Get().LumicheraServiceTargets) != 0 {
		t.Fatalf("expected target removed after force delete")
	}
}

func TestShutdownUnregisterSharesUnifiedTimeoutAcrossMultipleTargets(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	blockCh := make(chan struct{})
	defer close(blockCh)

	makeSlowNAS := func() *mockLumicheraServiceHarness {
		return newMockLumicheraServiceHarness(t, func(method string, _ ExternalRegisterRequest) (int, string) {
			if method == http.MethodDelete {
				select {
				case <-blockCh:
				case <-time.After(3 * time.Second):
				}
			}
			return http.StatusOK, `{"ok":true}`
		})
	}
	nas1 := makeSlowNAS()
	nas2 := makeSlowNAS()

	store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
	cli := NewLumicheraServiceClient()
	reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)
	reg.ShutdownTimeout = 250 * time.Millisecond

	if err := reg.AddAndRegister(context.Background(), "NAS1", nas1.server.URL); err != nil {
		t.Fatal(err)
	}
	if err := reg.AddAndRegister(context.Background(), "NAS2", nas2.server.URL); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now()
	err := reg.UnregisterAllBeforeStop(context.Background())
	elapsed := time.Since(t0)
	if err == nil {
		t.Fatalf("expected unified timeout error when both NAS targets hang")
	}
	if elapsed > 900*time.Millisecond {
		t.Fatalf("shutdown unregister took %v; targets must share unified 250ms timeout concurrently", elapsed)
	}
	// Both targets must retain active_snapshot for retry & preserve auto_restore=true
	for _, tgt := range store.Get().LumicheraServiceTargets {
		if tgt.ActiveSnapshot == nil || !tgt.AutoRestore {
			t.Fatalf("timed-out shutdown unregister must retain active_snapshot and auto_restore: %+v", tgt)
		}
	}
}

func TestPanelRestartRecoversPendingConfirmedGeneration(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	nas := newMockLumicheraServiceHarness(t, func(method string, _ ExternalRegisterRequest) (int, string) {
		return http.StatusServiceUnavailable, `{"Message":"offline initially"}`
	})

	cfgPath := filepath.Join(t.TempDir(), "panel-config.json")
	store1, _ := OpenConfigStore(cfgPath)
	cli := NewLumicheraServiceClient()
	cli.HTTP = nas.server.Client()
	reg1 := NewRegistrationManager(store1, NewServiceManager(store1, pkgDir), cli, pkgDir)
	reg1.MaxRetries = 1
	reg1.BaseBackoff = 10 * time.Millisecond
	_ = reg1.AddAndRegister(context.Background(), "NAS", nas.server.URL)
	reg1.CancelAllRetries()
	reg1.Wait()

	// Simulate panel restart: reopen config from disk, NAS is now online
	nas.SetHandler(nil)
	store2, err := OpenConfigStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	reg2 := NewRegistrationManager(store2, NewServiceManager(store2, pkgDir), cli, pkgDir)
	reg2.OnServiceStarted()
	reg2.Wait()

	recovered := store2.Get().LumicheraServiceTargets[0]
	if recovered.CurrentState != CurrentRegistered || recovered.AppliedGeneration != recovered.Generation {
		t.Fatalf("expected panel restart to recover confirmed generation, got %+v", recovered)
	}
}

func TestStaleGenerationTimeoutAndDisconnectTriggerCompensation(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)

	t.Run("timeout_after_nas_applied_post", func(t *testing.T) {
		applied := make(chan struct{}, 1)
		releaseTimeout := make(chan struct{})
		defer close(releaseTimeout)

		nas := newMockLumicheraServiceHarness(t, func(method string, payload ExternalRegisterRequest) (int, string) {
			if method == http.MethodPost && payload.Key == "tok-timeout" {
				// Simulate NAS applying POST, then response stalling until client times out.
				select {
				case applied <- struct{}{}:
				default:
				}
				<-releaseTimeout
			}
			return http.StatusOK, `{"ok":true}`
		})
		store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
		_, _ = store.Update(func(c *Config) error {
			c.Token = "tok-timeout"
			return nil
		})
		cli := NewLumicheraServiceClient()
		cli.HTTP = nas.server.Client()
		reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)
		reg.AttemptTimeout = 150 * time.Millisecond

		doneGen1 := make(chan error, 1)
		go func() {
			doneGen1 <- reg.AddAndRegister(context.Background(), "NAS", nas.server.URL)
		}()

		<-applied
		// Advance generation BEFORE the POST timeout expires (without cancelling workerCtx yet, wait:
		// directly update generation or call UnregisterTarget after timeout? Let's advance generation
		// via store update right before timeout so POST actually hits context.DeadlineExceeded, NOT Canceled!)
		_, _ = store.Update(func(c *Config) error {
			c.LumicheraServiceTargets[0].Generation++
			c.LumicheraServiceTargets[0].DesiredState = DesiredUnregistered
			c.LumicheraServiceTargets[0].AutoRestore = false
			c.LumicheraServiceTargets[0].CurrentState = CurrentUnregistered
			return nil
		})

		<-doneGen1
		reg.Wait()

		calls := nas.Calls()
		var sawPost, sawCompDelete bool
		for _, c := range calls {
			if c.Method == http.MethodPost && c.Payload.Key == "tok-timeout" {
				sawPost = true
			}
			if c.Method == http.MethodDelete && c.Payload.Key == "tok-timeout" {
				sawCompDelete = true
			}
		}
		if !sawPost || !sawCompDelete {
			t.Fatalf("expected POST and compensating DELETE after timeout, got calls=%+v", calls)
		}
	})

	t.Run("connection_drop_after_nas_applied_post", func(t *testing.T) {
		priv, pub := testRSAKeys(t)
		var (
			mu    sync.Mutex
			calls []recordedLumicheraServiceCall
		)
		applied := make(chan struct{}, 1)
		dropNow := make(chan struct{})

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				plain, err := DecryptHybrid(r.PostFormValue("info"), priv)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var p ExternalRegisterRequest
				_ = json.Unmarshal(plain, &p)
				op := http.MethodPost
				if r.URL.Path == "/appstore/expand/register/delete" {
					op = http.MethodDelete
				}
				mu.Lock()
				calls = append(calls, recordedLumicheraServiceCall{Method: op, Path: r.URL.Path, Payload: p})
				mu.Unlock()

				if op == http.MethodPost && p.Key == "tok-eof" {
					select {
					case applied <- struct{}{}:
					default:
					}
					<-dropNow
					// Abruptly close TCP connection without HTTP response (simulates disconnect after apply).
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, hErr := hj.Hijack(); hErr == nil {
							_ = conn.Close()
							return
						}
					}
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"ok":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(ts.Close)

		store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
		_, _ = store.Update(func(c *Config) error {
			c.Token = "tok-eof"
			return nil
		})
		cli := NewLumicheraServiceClient()
		cli.HTTP = ts.Client()
		reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)

		doneGen1 := make(chan error, 1)
		go func() {
			doneGen1 <- reg.AddAndRegister(context.Background(), "NAS", ts.URL)
		}()

		<-applied
		// Supersede generation, then drop TCP connection so client sees network EOF error.
		_, _ = store.Update(func(c *Config) error {
			c.LumicheraServiceTargets[0].Generation++
			c.LumicheraServiceTargets[0].DesiredState = DesiredUnregistered
			c.LumicheraServiceTargets[0].AutoRestore = false
			c.LumicheraServiceTargets[0].CurrentState = CurrentUnregistered
			return nil
		})
		close(dropNow)
		<-doneGen1
		reg.Wait()

		mu.Lock()
		gotCalls := append([]recordedLumicheraServiceCall(nil), calls...)
		mu.Unlock()
		var sawPost, sawCompDelete bool
		for _, c := range gotCalls {
			if c.Method == http.MethodPost && c.Payload.Key == "tok-eof" {
				sawPost = true
			}
			if c.Method == http.MethodDelete && c.Payload.Key == "tok-eof" {
				sawCompDelete = true
			}
		}
		if !sawPost || !sawCompDelete {
			t.Fatalf("expected POST and compensating DELETE after connection drop, got calls=%+v", gotCalls)
		}
	})
}

func TestShutdownWaitsForActiveWorkerCompensationAndPersistsOrphan(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	postStarted := make(chan struct{}, 1)
	postGate := make(chan struct{})

	nas := newMockLumicheraServiceHarness(t, func(method string, payload ExternalRegisterRequest) (int, string) {
		if method == http.MethodPost && payload.Key == "tok-shutdown-comp" {
			select {
			case postStarted <- struct{}{}:
			default:
			}
			select {
			case <-postGate:
			case <-time.After(300 * time.Millisecond):
			}
			return http.StatusOK, `{"ok":true}`
		}
		if method == http.MethodDelete {
			// Delay slightly then fail compensating DELETE -> must be awaited & persisted as orphan!
			time.Sleep(40 * time.Millisecond)
			return http.StatusServiceUnavailable, `{"Message":"nas down during shutdown compensation"}`
		}
		return http.StatusOK, `{"ok":true}`
	})

	store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
	_, _ = store.Update(func(c *Config) error {
		c.Token = "tok-shutdown-comp"
		return nil
	})
	cli := NewLumicheraServiceClient()
	cli.HTTP = nas.server.Client()
	reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)
	reg.ShutdownTimeout = 2 * time.Second

	donePost := make(chan error, 1)
	go func() {
		donePost <- reg.AddAndRegister(context.Background(), "NAS", nas.server.URL)
	}()

	<-postStarted
	close(postGate)

	// Immediately invoke UnregisterAllBeforeStop while POST/compensation is in flight.
	shutdownErr := reg.UnregisterAllBeforeStop(context.Background())
	<-donePost
	reg.Wait()

	if shutdownErr == nil {
		t.Fatalf("expected non-nil shutdown error when in-flight POST compensation fails")
	}
	tgt := store.Get().LumicheraServiceTargets[0]
	if len(tgt.OrphanSnapshots) != 1 || tgt.OrphanSnapshots[0].Snapshot.Token != "tok-shutdown-comp" {
		t.Fatalf("expected orphan snapshot persisted before shutdown returned, got %+v", tgt)
	}
}

func TestTokenRegenerateWhileServiceStoppedDoesNotSendPost(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	nas := newMockLumicheraServiceHarness(t, nil)

	tmp := t.TempDir()
	store, err := OpenConfigStore(filepath.Join(tmp, "panel-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.Update(func(c *Config) error {
		c.Token = "tok-initial-before-stop"
		return nil
	})
	nasCli := NewLumicheraServiceClient()
	nasCli.HTTP = nas.server.Client()
	mgr := NewServiceManager(store, pkgDir) // NOT started (Running == false)
	srv := NewServer(store, mgr, nasCli, pkgDir)
	panelTS := httptest.NewServer(srv.Handler())
	t.Cleanup(panelTS.Close)

	// Step 1: Register target once
	if err := srv.Registration().AddAndRegister(context.Background(), "NAS", nas.server.URL); err != nil {
		t.Fatal(err)
	}
	genBefore := store.Get().LumicheraServiceTargets[0].Generation
	if len(nas.Calls()) != 1 {
		t.Fatalf("expected 1 initial POST, got %d", len(nas.Calls()))
	}

	// Step 2: While service is stopped, rotate token via POST /api/token/regenerate
	resp, err := http.Post(panelTS.URL+"/api/token/regenerate", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("regenerate status=%d", resp.StatusCode)
	}
	srv.Registration().Wait()

	// MUST NOT have sent any POST or DELETE while service is stopped!
	if len(nas.Calls()) != 1 {
		t.Fatalf("token rotation while service stopped must not send NAS requests, got %+v", nas.Calls())
	}
	tgt := store.Get().LumicheraServiceTargets[0]
	if tgt.Generation <= genBefore || tgt.AppliedGeneration >= tgt.Generation {
		t.Fatalf("expected bumped pending generation after stopped token rotation, got %+v", tgt)
	}
	if tgt.PendingSnapshot == nil || tgt.PendingSnapshot.Token == "tok-initial-before-stop" {
		t.Fatalf("expected pending snapshot with new token, got %+v", tgt.PendingSnapshot)
	}

	// Step 3: Once service starts (OnServiceStarted), executes old DELETE -> new POST!
	srv.Registration().OnServiceStarted()
	srv.Registration().Wait()

	calls := nas.Calls()
	if len(calls) != 3 {
		t.Fatalf("expected [POST old, DELETE old, POST new] after service start, got %+v", calls)
	}
	if calls[1].Method != http.MethodDelete || calls[1].Payload.Key != "tok-initial-before-stop" {
		t.Fatalf("expected old DELETE with old token, got %+v", calls[1])
	}
	if calls[2].Method != http.MethodPost || calls[2].Payload.Key != store.Get().Token {
		t.Fatalf("expected new POST with rotated token, got %+v", calls[2])
	}
}

func TestCallerContextCanceledDoesNotAbortWorkerOrLeakRemoteState(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)

	t.Run("browser_disconnect_after_nas_applied_post_still_records_registered", func(t *testing.T) {
		applied := make(chan struct{}, 1)
		release := make(chan struct{})
		nas := newMockLumicheraServiceHarness(t, func(method string, payload ExternalRegisterRequest) (int, string) {
			if method == http.MethodPost && payload.Key == "tok-caller-cancel" {
				select {
				case applied <- struct{}{}:
				default:
				}
				<-release
			}
			return http.StatusOK, `{"ok":true}`
		})

		store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
		_, _ = store.Update(func(c *Config) error {
			c.Token = "tok-caller-cancel"
			return nil
		})
		cli := NewLumicheraServiceClient()
		cli.HTTP = nas.server.Client()
		reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)

		callerCtx, cancelCaller := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- reg.AddAndRegister(callerCtx, "NAS", nas.server.URL)
		}()

		<-applied
		// Simulate browser disconnect / caller HTTP context cancel while NAS already applied POST.
		cancelCaller()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected caller to receive context.Canceled, got %v", err)
		}

		// Worker MUST stay alive under manager lifecycle context and finish recording active_snapshot!
		close(release)
		reg.Wait()

		tgt := store.Get().LumicheraServiceTargets[0]
		if tgt.CurrentState != CurrentRegistered || tgt.ActiveSnapshot == nil || tgt.ActiveSnapshot.Token != "tok-caller-cancel" {
			t.Fatalf("caller cancel must not leave untracked remote registration, got %+v", tgt)
		}
	})

	t.Run("unknown_outcome_with_unchanged_generation_persists_orphan_candidate", func(t *testing.T) {
		nas := newMockLumicheraServiceHarness(t, func(method string, payload ExternalRegisterRequest) (int, string) {
			if method == http.MethodPost {
				time.Sleep(180 * time.Millisecond)
			}
			return http.StatusOK, `{"ok":true}`
		})
		store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
		_, _ = store.Update(func(c *Config) error {
			c.Token = "tok-unknown-unchanged"
			return nil
		})
		cli := NewLumicheraServiceClient()
		cli.HTTP = nas.server.Client()
		reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)
		reg.AttemptTimeout = 60 * time.Millisecond
		reg.MaxRetries = 1
		reg.BaseBackoff = 10 * time.Millisecond
		reg.MaxBackoff = 20 * time.Millisecond

		_ = reg.AddAndRegister(context.Background(), "NAS", nas.server.URL)
		reg.Wait()

		tgt := store.Get().LumicheraServiceTargets[0]
		if tgt.CurrentState == CurrentUnregistered {
			t.Fatalf("unknown remote outcome must never mark target unregistered cleanly: %+v", tgt)
		}
		if len(tgt.OrphanSnapshots) == 0 || tgt.OrphanSnapshots[0].Snapshot.Token != "tok-unknown-unchanged" {
			t.Fatalf("expected orphan candidate persisted for unknown outcome, got %+v", tgt)
		}
	})
}

func TestExplicitUnregisterTimeoutRetainsTargetAndSnapshots(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseNAS := func() {
		releaseOnce.Do(func() { close(release) })
	}

	nas := newMockLumicheraServiceHarness(t, func(method string, payload ExternalRegisterRequest) (int, string) {
		if method == http.MethodPost && payload.Key == "tok-hang-unreg" {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		}
		if method == http.MethodDelete {
			<-release
		}
		return http.StatusOK, `{"ok":true}`
	})
	store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "c.json"))
	_, _ = store.Update(func(c *Config) error {
		c.Token = "tok-hang-unreg"
		return nil
	})
	cli := NewLumicheraServiceClient()
	cli.HTTP = nas.server.Client()
	reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)
	reg.AttemptTimeout = 2 * time.Second

	addDone := make(chan error, 1)
	var waitAddOnce sync.Once
	waitAll := func() {
		releaseNAS()
		waitAddOnce.Do(func() {
			<-addDone
		})
		reg.Wait()
	}
	// Registered AFTER t.TempDir(), so LIFO cleanup releases NAS, waits for worker & config writes
	// to finish completely before TempDir RemoveAll runs (even on assertion failure).
	t.Cleanup(waitAll)

	go func() {
		addDone <- reg.AddAndRegister(context.Background(), "NAS", nas.server.URL)
	}()
	<-started

	// Explicit unregister with short timeout while in-flight POST worker is still blocked
	unregCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	err := reg.UnregisterTarget(unregCtx, 0)
	if err == nil {
		t.Fatalf("expected unregister timeout error while worker still active")
	}
	tgt := store.Get().LumicheraServiceTargets[0]
	if tgt.CurrentState == CurrentUnregistered || len(tgt.OrphanSnapshots) == 0 {
		t.Fatalf("timed-out explicit unregister must preserve unknown state and WAL orphan snapshot, got %+v", tgt)
	}

	// Explicitly release NAS block and wait for background worker & config writes to finish
	// before exiting test and entering TempDir cleanup.
	waitAll()
}

func TestShutdownTimeoutPreservesPendingSnapshotForRestartRecovery(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	postStarted := make(chan struct{}, 1)
	releaseSlowDelete := make(chan struct{})
	var releaseOnce sync.Once
	releaseNAS := func() {
		releaseOnce.Do(func() { close(releaseSlowDelete) })
	}

	nas := newMockLumicheraServiceHarness(t, func(method string, payload ExternalRegisterRequest) (int, string) {
		if method == http.MethodPost && payload.Key == "tok-wal-restart" {
			select {
			case postStarted <- struct{}{}:
			default:
			}
			return http.StatusOK, `{"ok":true}`
		}
		if method == http.MethodDelete {
			select {
			case <-releaseSlowDelete:
			case <-time.After(1 * time.Second):
			}
			return http.StatusServiceUnavailable, `{"Message":"slow delete"}`
		}
		return http.StatusOK, `{"ok":true}`
	})

	cfgPath := filepath.Join(t.TempDir(), "panel-config.json")
	store1, _ := OpenConfigStore(cfgPath)
	_, _ = store1.Update(func(c *Config) error {
		c.Token = "tok-wal-restart"
		return nil
	})
	cli := NewLumicheraServiceClient()
	cli.HTTP = nas.server.Client()
	reg1 := NewRegistrationManager(store1, NewServiceManager(store1, pkgDir), cli, pkgDir)
	reg1.ShutdownTimeout = 180 * time.Millisecond

	addDone := make(chan error, 1)
	var waitReg1Once sync.Once
	waitReg1 := func() {
		releaseNAS()
		waitReg1Once.Do(func() {
			<-addDone
		})
		reg1.Wait()
	}
	t.Cleanup(waitReg1)

	// Simulate in-flight registration when shutdown hits
	go func() {
		addDone <- reg1.AddAndRegister(context.Background(), "NAS", nas.server.URL)
	}()
	<-postStarted

	shutdownErr := reg1.UnregisterAllBeforeStop(context.Background())
	if shutdownErr == nil {
		t.Fatalf("expected unified shutdown timeout error")
	}

	// Ensure process-1 background worker has fully exited before simulating process-2 restart
	// (avoids concurrent writes to cfgPath or TempDir during cleanup).
	waitReg1()

	// Simulate panel restart: reopen panel-config.json from disk!
	store2, err := OpenConfigStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	reloaded := store2.Get().LumicheraServiceTargets[0]
	hasRecoverable := (reloaded.ActiveSnapshot != nil && reloaded.ActiveSnapshot.Token == "tok-wal-restart") ||
		(len(reloaded.OrphanSnapshots) > 0 && reloaded.OrphanSnapshots[0].Snapshot.Token == "tok-wal-restart")
	if !hasRecoverable {
		t.Fatalf("shutdown timeout must NOT lose recoverable snapshot across restart, got %+v", reloaded)
	}

	// NAS now accepts DELETE -> restart recovery cleans up cleanly!
	nas.SetHandler(nil)
	reg2 := NewRegistrationManager(store2, NewServiceManager(store2, pkgDir), cli, pkgDir)
	if reloaded.ActiveSnapshot != nil {
		if err := reg2.UnregisterTarget(context.Background(), 0); err != nil {
			t.Fatalf("restart unregister active failed: %v", err)
		}
	} else {
		// Same-binding orphan with desired_state=registered must NOT be blindly deleted by startup recovery;
		// once binding changes (or desired_state becomes unregistered), RecoverPendingCleanups deletes it cleanly.
		if err := reg2.RecoverPendingCleanups(context.Background()); err != nil {
			t.Fatalf("RecoverPendingCleanups (same binding deferred) failed: %v", err)
		}
		if len(store2.Get().LumicheraServiceTargets[0].OrphanSnapshots) != 1 {
			t.Fatalf("expected same-binding desired_registered orphan deferred to reconcileOnce, got %+v", store2.Get().LumicheraServiceTargets[0])
		}
		_, _ = store2.Update(func(c *Config) error {
			c.Token = "tok-rotated-after-restart"
			return nil
		})
		if err := reg2.RecoverPendingCleanups(context.Background()); err != nil {
			t.Fatalf("RecoverPendingCleanups (stale binding) failed: %v", err)
		}
	}
	reg2.Wait()

	after := store2.Get().LumicheraServiceTargets[0]
	if after.ActiveSnapshot != nil || len(after.OrphanSnapshots) != 0 || after.CurrentState != CurrentUnregistered {
		t.Fatalf("expected clean unregistered state after restart recovery, got %+v", after)
	}
}

func TestShutdownRejectsConcurrentRegistrationOperations(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)
	deleteStarted := make(chan struct{}, 1)
	releaseDelete := make(chan struct{})

	nas := newMockLumicheraServiceHarness(t, func(method string, _ ExternalRegisterRequest) (int, string) {
		if method == http.MethodDelete {
			select {
			case deleteStarted <- struct{}{}:
			default:
			}
			<-releaseDelete
		}
		return http.StatusOK, `{"ok":true}`
	})

	store, _ := OpenConfigStore(filepath.Join(t.TempDir(), "panel-config.json"))
	cli := NewLumicheraServiceClient()
	cli.HTTP = nas.server.Client()
	srv := NewServer(store, NewServiceManager(store, pkgDir), cli, pkgDir)
	reg := srv.Registration()
	reg.ShutdownTimeout = 2 * time.Second
	panelTS := httptest.NewServer(srv.Handler())
	t.Cleanup(panelTS.Close)

	if err := reg.AddAndRegister(context.Background(), "NAS", nas.server.URL); err != nil {
		t.Fatal(err)
	}
	postCallsBefore := len(nas.Calls())

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- reg.UnregisterAllBeforeStop(context.Background())
	}()

	<-deleteStarted

	// Concurrent direct registration calls must be rejected with ErrManagerStopping
	if err := reg.AddAndRegister(context.Background(), "NAS2", nas.server.URL); !errors.Is(err, ErrManagerStopping) {
		t.Fatalf("expected ErrManagerStopping for concurrent AddAndRegister, got %v", err)
	}
	if err := reg.RegisterTarget(context.Background(), 0); !errors.Is(err, ErrManagerStopping) {
		t.Fatalf("expected ErrManagerStopping for concurrent RegisterTarget, got %v", err)
	}

	// Concurrent HTTP registration & token rotate must return 409 Conflict
	respReg, err := http.Post(panelTS.URL+"/api/lumichera_service/register", "application/json", strings.NewReader(`{"name":"X","url":"`+nas.server.URL+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	respReg.Body.Close()
	if respReg.StatusCode != http.StatusConflict {
		t.Fatalf("expected HTTP 409 for /api/lumichera_service/register during shutdown, got %d", respReg.StatusCode)
	}

	respTok, err := http.Post(panelTS.URL+"/api/token/regenerate", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	respTok.Body.Close()
	if respTok.StatusCode != http.StatusConflict {
		t.Fatalf("expected HTTP 409 for /api/token/regenerate during shutdown, got %d", respTok.StatusCode)
	}

	// Read-only /api/state remains allowed during shutdown (200 OK)
	respState, err := http.Get(panelTS.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	respState.Body.Close()
	if respState.StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200 for read-only /api/state during shutdown, got %d", respState.StatusCode)
	}

	close(releaseDelete)
	if err := <-shutdownDone; err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}

	// Verify ZERO new POST calls occurred during shutdown
	var postCount int
	for _, c := range nas.Calls() {
		if c.Method == http.MethodPost {
			postCount++
		}
	}
	if postCount != postCallsBefore {
		t.Fatalf("expected no new POSTs during shutdown, before=%d after=%d", postCallsBefore, postCount)
	}
}

func TestStartupOrphanRecoveryConcurrentWithAutoStartSameBinding(t *testing.T) {
	pkgDir := writeValidTestPackage(t, validExternalManifestJSON)

	setupScenario := func(t *testing.T) (*ConfigStore, *RegistrationManager, *mockLumicheraServiceHarness, func(string) bool) {
		t.Helper()
		var remoteMu sync.Mutex
		remoteRegistered := map[string]bool{
			"tok-same-binding": true,
			"tok-stale-old":    true,
		}
		nas := newMockLumicheraServiceHarness(t, func(method string, payload ExternalRegisterRequest) (int, string) {
			// Introduce tiny jitter on DELETE/POST to maximize interleaving under -race and stress runs.
			time.Sleep(10 * time.Millisecond)
			remoteMu.Lock()
			switch method {
			case http.MethodPost:
				remoteRegistered[payload.Key] = true
			case http.MethodDelete:
				delete(remoteRegistered, payload.Key)
			}
			remoteMu.Unlock()
			return http.StatusOK, `{"ok":true}`
		})

		cfgPath := filepath.Join(t.TempDir(), "panel-config.json")
		store, err := OpenConfigStore(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = store.Update(func(c *Config) error {
			c.Token = "tok-same-binding"
			c.AdvertiseURL = "http://192.168.1.50:18080"
			c.AutoStart = true
			return nil
		})

		cli := NewLumicheraServiceClient()
		cli.HTTP = nas.server.Client()
		reg := NewRegistrationManager(store, NewServiceManager(store, pkgDir), cli, pkgDir)

		m, err := reg.ResolveManifest()
		if err != nil {
			t.Fatal(err)
		}
		sameSnap, err := reg.buildPendingSnapshot(nas.server.URL, m)
		if err != nil {
			t.Fatal(err)
		}
		staleSnap := sameSnap.Clone()
		staleSnap.Token = "tok-stale-old"

		_, err = store.Update(func(c *Config) error {
			c.LumicheraServiceTargets = []LumicheraServiceTarget{{
				Name:         "NAS",
				URL:          nas.server.URL,
				AutoRestore:  true,
				DesiredState: DesiredRegistered,
				CurrentState: CurrentUnknown,
				Generation:   2,
				OrphanSnapshots: []OrphanSnapshot{
					{Generation: 1, Snapshot: staleSnap, LastError: "old binding residue"},
					{Generation: 2, Snapshot: sameSnap, LastError: "shutdown timeout WAL"},
				},
			}}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		isRemoteRegistered := func(tok string) bool {
			remoteMu.Lock()
			defer remoteMu.Unlock()
			return remoteRegistered[tok]
		}
		return store, reg, nas, isRemoteRegistered
	}

	t.Run("concurrent_recovery_and_autostart_preserves_remote_registration", func(t *testing.T) {
		store, reg, nas, isRemoteRegistered := setupScenario(t)

		startCh := make(chan struct{})
		recErrCh := make(chan error, 1)
		autoDone := make(chan struct{})

		go func() {
			<-startCh
			recErrCh <- reg.RecoverPendingCleanups(context.Background())
		}()
		go func() {
			<-startCh
			reg.OnServiceStarted()
			close(autoDone)
		}()

		close(startCh)
		if err := <-recErrCh; err != nil {
			t.Fatalf("RecoverPendingCleanups returned error: %v", err)
		}
		<-autoDone
		reg.Wait()

		// Remote NAS MUST still have the same-binding registration active, and stale binding removed!
		if !isRemoteRegistered("tok-same-binding") {
			t.Fatalf("concurrent startup recovery + AutoStart must NOT unregister same binding on NAS; calls=%+v", nas.Calls())
		}
		if isRemoteRegistered("tok-stale-old") {
			t.Fatalf("stale different-binding orphan must have been deleted on NAS; calls=%+v", nas.Calls())
		}
		var sawStaleDelete bool
		for _, c := range nas.Calls() {
			if c.Method == http.MethodDelete && c.Payload.Key == "tok-same-binding" {
				t.Fatalf("RecoverPendingCleanups must NEVER send DELETE for desired_registered same binding; calls=%+v", nas.Calls())
			}
			if c.Method == http.MethodDelete && c.Payload.Key == "tok-stale-old" {
				sawStaleDelete = true
			}
		}
		if !sawStaleDelete {
			t.Fatalf("expected stale orphan DELETE(tok-stale-old), got calls=%+v", nas.Calls())
		}

		tgt := store.Get().LumicheraServiceTargets[0]
		if tgt.CurrentState != CurrentRegistered || tgt.ActiveSnapshot == nil || tgt.ActiveSnapshot.Token != "tok-same-binding" {
			t.Fatalf("expected final local state registered with active snapshot, got %+v", tgt)
		}
		if len(tgt.OrphanSnapshots) != 0 {
			t.Fatalf("expected matching orphan removed after reconcileOnce confirmed active binding, got %+v", tgt.OrphanSnapshots)
		}
	})

	t.Run("recovery_before_autostart_defers_same_binding_until_reconcile_confirms", func(t *testing.T) {
		store, reg, nas, isRemoteRegistered := setupScenario(t)

		// Step 1: Synchronous startup orphan recovery runs BEFORE AutoStart.
		if err := reg.RecoverPendingCleanups(context.Background()); err != nil {
			t.Fatalf("RecoverPendingCleanups: %v", err)
		}
		if isRemoteRegistered("tok-stale-old") {
			t.Fatalf("expected stale orphan deleted during startup recovery")
		}
		if !isRemoteRegistered("tok-same-binding") {
			t.Fatalf("startup recovery must NOT delete desired_registered same-binding orphan")
		}
		mid := store.Get().LumicheraServiceTargets[0]
		if len(mid.OrphanSnapshots) != 1 || mid.OrphanSnapshots[0].Snapshot.Token != "tok-same-binding" {
			t.Fatalf("expected only same-binding orphan deferred until reconcileOnce, got %+v", mid.OrphanSnapshots)
		}

		// Step 2: AutoStart runs OnServiceStarted -> reconcileOnce confirms POST and clears matching orphan.
		reg.OnServiceStarted()
		reg.Wait()

		if !isRemoteRegistered("tok-same-binding") {
			t.Fatalf("expected remote NAS registered after AutoStart reconcile; calls=%+v", nas.Calls())
		}
		after := store.Get().LumicheraServiceTargets[0]
		if after.CurrentState != CurrentRegistered || after.AppliedGeneration != after.Generation || len(after.OrphanSnapshots) != 0 {
			t.Fatalf("expected clean registered state with 0 orphans after reconcileOnce, got %+v", after)
		}
	})
}
