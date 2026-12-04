package panel

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const serviceProcessTestRole = "LUMICHERA_SERVICE_PROCESS_TEST_ROLE"

func TestWindowsServiceStopReapsProcessTree(t *testing.T) {
	for _, tc := range []struct {
		name         string
		killLauncher bool
	}{
		{name: "unresponsive shutdown"},
		{name: "launcher already exited", killLauncher: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkgDir := t.TempDir()
			store, err := OpenConfigStore(filepath.Join(pkgDir, "panel-config.json"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Update(func(cfg *Config) error {
				cfg.ServicePort = 0
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			manager := NewServiceManager(store, pkgDir)
			server := NewServer(store, manager, nil, pkgDir)
			cmd := exec.Command(os.Args[0], "-test.run=^TestWindowsServiceProcessHelper$")
			cmd.Env = append(os.Environ(), serviceProcessTestRole+"=launcher")
			cmd.Stdout, cmd.Stderr = manager, manager
			cmd.WaitDelay = servicePipeTimeout
			done := make(chan struct{})

			manager.mu.Lock()
			closeJob, err := startServiceProcess(cmd)
			if err == nil {
				manager.cmd, manager.done, manager.closeJob = cmd, done, closeJob
			}
			manager.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			go manager.reap(cmd, done, closeJob)
			t.Cleanup(func() {
				_ = closeJob()
				if !waitForServiceExit(done, serviceReapTimeout) {
					t.Error("launcher was not reaped during cleanup")
				}
			})

			child := openServiceTestChild(t, manager, done)
			if tc.killLauncher {
				if err := cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			}

			stop := httptest.NewRecorder()
			server.Handler().ServeHTTP(stop, httptest.NewRequest(http.MethodPost, "/api/service/stop", nil))
			if stop.Code != http.StatusOK {
				t.Fatalf("stop returned HTTP %d: %s", stop.Code, stop.Body.String())
			}
			if status, err := windows.WaitForSingleObject(child, 2000); err != nil || status != windows.WAIT_OBJECT_0 {
				t.Fatalf("inference child is still running after stop: wait=%d err=%v", status, err)
			}
			if state := manager.Snapshot(); state.Running || state.PID != 0 {
				t.Fatalf("stopped service remains active in the panel: %+v", state)
			}
			config := httptest.NewRecorder()
			server.Handler().ServeHTTP(config, httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(`{}`)))
			if config.Code != http.StatusOK {
				t.Fatalf("configuration stayed blocked after stop: HTTP %d: %s", config.Code, config.Body.String())
			}
		})
	}
}

func openServiceTestChild(t *testing.T, manager *ServiceManager, done <-chan struct{}) windows.Handle {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if state := manager.Snapshot(); state.BoundPort > 0 {
			response, err := manager.httpClient.Get(state.LocalURL + "/pid")
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.ParseUint(string(body), 10, 32)
			if err != nil {
				t.Fatal(err)
			}
			child, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = windows.CloseHandle(child) })
			return child
		}
		if waitForServiceExit(done, 20*time.Millisecond) {
			break
		}
	}
	t.Fatalf("inference child did not start: %v", manager.Logs())
	return 0
}

func TestWindowsServiceProcessHelper(t *testing.T) {
	switch os.Getenv(serviceProcessTestRole) {
	case "launcher":
		child := exec.Command(os.Args[0], "-test.run=^TestWindowsServiceProcessHelper$")
		child.Env = append(os.Environ(), serviceProcessTestRole+"=child")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Run(); err != nil {
			t.Fatal(err)
		}
	case "child":
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /pid", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, os.Getpid())
		})
		mux.HandleFunc("POST /shutdown", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		fmt.Printf("LUMICHERA_LISTEN %d\n", listener.Addr().(*net.TCPAddr).Port)
		if err := http.Serve(listener, mux); err != nil {
			t.Fatal(err)
		}
	}
}
