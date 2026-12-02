package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxPanelLogLines   = 400
	pollStatusInterval = 2 * time.Second
	serviceStopTimeout = 8 * time.Second
)

// ModelMemory matches ai.py GET /model/status memory object.
type ModelMemory struct {
	ModelBytes       int64  `json:"model_bytes"`
	AllocatedBytes   int64  `json:"allocated_bytes"`
	ReservedBytes    int64  `json:"reserved_bytes"`
	DeviceTotalBytes *int64 `json:"device_total_bytes"`
}

// ModelStatus matches the external Python service 4-string contract plus diagnostics.
type ModelStatus struct {
	Status              string       `json:"status"`
	Error               string       `json:"error"`
	ErrorCode           string       `json:"error_code"`
	ModelVersion        string       `json:"model_version"`
	ConfiguredModelName string       `json:"configured_model_name"`
	LoadedModelName     string       `json:"loaded_model_name"`
	Device              string       `json:"device"`
	ModelWeightSHA256   string       `json:"model_weight_sha256"`
	SHA256Verified      bool         `json:"sha256_verified"`
	Memory              *ModelMemory `json:"memory"`
}

// ServiceSnapshot describes the live local external service subprocess state.
type ServiceSnapshot struct {
	Running      bool         `json:"running"`
	PID          int          `json:"pid"`
	StartedAt    string       `json:"started_at"`
	BoundPort    int          `json:"bound_port"`
	LocalURL     string       `json:"local_url"`
	AdvertiseURL string       `json:"advertise_url"`
	LastError    string       `json:"last_error"`
	Model        *ModelStatus `json:"model"`
	TokenChanged bool         `json:"token_changed"`
}

// ServiceManager manages the independent Python external inference subprocess.
type ServiceManager struct {
	mu           sync.Mutex
	store        *ConfigStore
	pkgDir       string
	cmd          *exec.Cmd
	done         chan struct{}
	stopPoll     context.CancelFunc
	startedAt    time.Time
	boundPort    int
	activeToken  string
	activeHost   string
	lastError    string
	model        *ModelStatus
	logs         []string
	httpClient   *http.Client
	onStatusHook func()
	onExitHook   func(err error)
}

func NewServiceManager(store *ConfigStore, pkgDir string) *ServiceManager {
	return &ServiceManager{
		store:      store,
		pkgDir:     pkgDir,
		logs:       make([]string, 0, 128),
		httpClient: &http.Client{Timeout: 8 * time.Second},
	}
}

func (m *ServiceManager) SetOnChange(fn func()) {
	m.mu.Lock()
	m.onStatusHook = fn
	m.mu.Unlock()
}

func (m *ServiceManager) SetOnExit(fn func(err error)) {
	m.mu.Lock()
	m.onExitHook = fn
	m.mu.Unlock()
}

func (m *ServiceManager) notify() {
	m.mu.Lock()
	fn := m.onStatusHook
	m.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (m *ServiceManager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.runningLocked() {
		pid := m.cmd.Process.Pid
		m.mu.Unlock()
		return fmt.Errorf("service is already running (PID %d)", pid)
	}
	cfg := m.store.Get()
	if strings.TrimSpace(cfg.Token) == "" {
		m.mu.Unlock()
		return ErrServiceKeyReq
	}
	entryPath := filepath.Join(m.pkgDir, cfg.EntryScript)
	if st, err := os.Stat(entryPath); err != nil || st.IsDir() {
		m.mu.Unlock()
		return fmt.Errorf("entry script not found: %s", entryPath)
	}

	args := []string{
		cfg.EntryScript,
		"--host", cfg.ServiceHost,
		"--port", strconv.Itoa(cfg.ServicePort),
		"--token", cfg.Token,
	}
	if cfg.ModelsConfig != "" {
		cfgPath := cfg.ModelsConfig
		if !filepath.IsAbs(cfgPath) {
			if abs, err := filepath.Abs(cfgPath); err == nil {
				cfgPath = abs
			}
		}
		args = append(args, "--models-config", cfgPath)
	}
	if cfg.ModelsRoot != "" {
		rootPath := cfg.ModelsRoot
		if !filepath.IsAbs(rootPath) {
			if abs, err := filepath.Abs(rootPath); err == nil {
				rootPath = abs
			}
		}
		args = append(args, "--models-root", rootPath)
	}
	if cfg.AutoLoad && cfg.ModelName != "" {
		args = append(args, "--auto-load", "--model-name", cfg.ModelName)
		if cfg.ModelWeightSHA256 != "" {
			args = append(args, "--model-sha256", cfg.ModelWeightSHA256)
		}
		if cfg.ModelVersion != "" {
			args = append(args, "--model-version", cfg.ModelVersion)
		}
	}

	cmd := exec.Command(cfg.PythonPath, args...)
	cmd.Dir = m.pkgDir
	cmd.Env = buildManagedEnv(cfg)
	cmd.Stdout = m
	cmd.Stderr = m

	m.appendLocked(fmt.Sprintf("starting: %s %s", cfg.PythonPath, sanitizeLogArgs(args)))
	if err := cmd.Start(); err != nil {
		m.lastError = err.Error()
		m.appendLocked("start failed: " + err.Error())
		m.mu.Unlock()
		m.notify()
		return err
	}

	done := make(chan struct{})
	pollCtx, cancelPoll := context.WithCancel(context.Background())
	m.cmd = cmd
	m.done = done
	m.stopPoll = cancelPoll
	m.startedAt = time.Now()
	m.boundPort = cfg.ServicePort
	m.activeToken = cfg.Token
	m.activeHost = cfg.ServiceHost
	m.lastError = ""
	m.model = nil
	m.appendLocked(fmt.Sprintf("started PID=%d", cmd.Process.Pid))
	m.mu.Unlock()
	m.notify()

	go m.reap(cmd, done)
	go m.pollStatusLoop(pollCtx)

	select {
	case <-done:
		m.mu.Lock()
		errMsg := m.lastError
		m.mu.Unlock()
		if errMsg == "" {
			errMsg = "service exited immediately"
		}
		return errors.New(errMsg)
	case <-time.After(600 * time.Millisecond):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *ServiceManager) Stop() error {
	m.mu.Lock()
	cmd := m.cmd
	done := m.done
	cancel := m.stopPoll
	baseURL := m.localURLLocked(m.store.Get())
	token := m.activeToken
	m.mu.Unlock()

	if cmd == nil || cmd.Process == nil {
		return errors.New("service is not running")
	}
	if cancel != nil {
		cancel()
	}

	m.append("sending POST /shutdown ...")
	if baseURL != "" {
		if err := m.postJSON(baseURL, token, "/shutdown", nil, 4*time.Second, nil); err != nil {
			m.append("POST /shutdown failed, terminating process: " + err.Error())
			_ = cmd.Process.Kill()
		}
	} else {
		_ = cmd.Process.Kill()
	}

	select {
	case <-done:
	case <-time.After(serviceStopTimeout):
		m.append("graceful shutdown timed out, killing process")
		_ = cmd.Process.Kill()
		<-done
	}
	m.append("service stopped")
	return nil
}

func (m *ServiceManager) Restart(ctx context.Context) error {
	m.mu.Lock()
	running := m.runningLocked()
	m.mu.Unlock()
	if running {
		if err := m.Stop(); err != nil {
			return err
		}
	}
	return m.Start(ctx)
}

// LoadModel calls POST /model/load with model_name, optional sha256 and model_version.
func (m *ServiceManager) LoadModel(modelName, sha256Hex, modelVersion string) error {
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		return errors.New("model_name is required")
	}
	m.mu.Lock()
	if !m.runningLocked() {
		m.mu.Unlock()
		return errors.New("service is not running")
	}
	baseURL := m.localURLLocked(m.store.Get())
	token := m.activeToken
	m.mu.Unlock()

	if baseURL == "" {
		return errors.New("service port is not bound yet")
	}
	payload := map[string]string{
		"model_name":    modelName,
		"sha256":        strings.TrimSpace(sha256Hex),
		"model_version": strings.TrimSpace(modelVersion),
	}
	if err := m.postJSON(baseURL, token, "/model/load", payload, 10*time.Minute, nil); err != nil {
		m.append("load model failed: " + err.Error())
		_, _ = m.RefreshStatus()
		return err
	}
	_, _ = m.RefreshStatus()
	return nil
}

// TestTextVector calls POST /text_to_vector to verify inference and returns dim, L2 norm, latency.
func (m *ServiceManager) TestTextVector(text string) (dim int, norm float64, elapsedMs int64, err error) {
	text = strings.TrimSpace(text)
	if text == "" {
		text = "红色连衣裙"
	}
	m.mu.Lock()
	if !m.runningLocked() {
		m.mu.Unlock()
		return 0, 0, 0, errors.New("service is not running")
	}
	baseURL := m.localURLLocked(m.store.Get())
	token := m.activeToken
	m.mu.Unlock()

	if baseURL == "" {
		return 0, 0, 0, errors.New("service port is not bound yet")
	}
	var out struct {
		Vector []float64 `json:"vector"`
	}
	t0 := time.Now()
	if err := m.postJSON(baseURL, token, "/text_to_vector", map[string]string{"text": text}, 30*time.Second, &out); err != nil {
		return 0, 0, 0, err
	}
	var sum float64
	for _, v := range out.Vector {
		sum += v * v
	}
	return len(out.Vector), math.Sqrt(sum), time.Since(t0).Milliseconds(), nil
}

// RefreshStatus polls GET /model/status and updates the cached 4-field status.
func (m *ServiceManager) RefreshStatus() (*ModelStatus, error) {
	m.mu.Lock()
	if !m.runningLocked() {
		m.mu.Unlock()
		return nil, errors.New("service is not running")
	}
	baseURL := m.localURLLocked(m.store.Get())
	token := m.activeToken
	m.mu.Unlock()

	if baseURL == "" {
		return nil, errors.New("waiting for bound port")
	}
	req, err := http.NewRequest(http.MethodGet, baseURL+"/model/status", nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, extractNASMessage(raw))
	}
	var st ModelStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.runningLocked() {
		copied := st
		m.model = &copied
		m.lastError = ""
	}
	m.mu.Unlock()
	m.notify()
	return &st, nil
}

func (m *ServiceManager) Snapshot() ServiceSnapshot {
	cfg := m.store.Get()
	m.mu.Lock()
	defer m.mu.Unlock()

	running := m.runningLocked()
	port := cfg.ServicePort
	if running && m.boundPort > 0 {
		port = m.boundPort
	}
	snap := ServiceSnapshot{
		Running:      running,
		BoundPort:    port,
		LocalURL:     m.localURLLocked(cfg),
		AdvertiseURL: cfg.EffectiveAdvertiseURL(port),
		LastError:    m.lastError,
		TokenChanged: running && m.activeToken != "" && m.activeToken != cfg.Token,
	}
	if running {
		snap.PID = m.cmd.Process.Pid
		if !m.startedAt.IsZero() {
			snap.StartedAt = m.startedAt.Format(time.RFC3339)
		}
		if m.model != nil {
			cp := *m.model
			if m.model.Memory != nil {
				mem := *m.model.Memory
				cp.Memory = &mem
			}
			snap.Model = &cp
		}
	}
	return snap
}

// ActiveToken returns the running process's active token (or configured token when stopped).
func (m *ServiceManager) ActiveToken() string {
	m.mu.Lock()
	running := m.runningLocked()
	tok := m.activeToken
	m.mu.Unlock()
	if running && tok != "" {
		return tok
	}
	return m.store.Get().Token
}

// IsModelFailed reports whether the latest observed local model status is "failed".
func (m *ServiceManager) IsModelFailed() (bool, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.model != nil && m.model.Status == "failed" {
		if m.model.ErrorCode != "" && m.model.Error != "" {
			return true, m.model.ErrorCode + ": " + m.model.Error
		}
		if m.model.Error != "" {
			return true, m.model.Error
		}
		return true, "model status is failed"
	}
	return false, ""
}

func (m *ServiceManager) Logs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.logs))
	copy(out, m.logs)
	return out
}

func (m *ServiceManager) ClearLogs() {
	m.mu.Lock()
	m.logs = nil
	m.mu.Unlock()
	m.notify()
}

func (m *ServiceManager) Write(p []byte) (int, error) {
	text := strings.ReplaceAll(strings.ReplaceAll(string(p), "\r\n", "\n"), "\r", "\n")
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if port, ok := parseListenPort(line); ok {
			m.mu.Lock()
			m.boundPort = port
			m.mu.Unlock()
		}
		m.append(line)
	}
	return len(p), nil
}

func (m *ServiceManager) pollStatusLoop(ctx context.Context) {
	ticker := time.NewTicker(pollStatusInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = m.RefreshStatus()
		}
	}
}

func (m *ServiceManager) reap(cmd *exec.Cmd, done chan struct{}) {
	err := cmd.Wait()
	m.mu.Lock()
	var exitHook func(error)
	if m.cmd == cmd {
		if m.stopPoll != nil {
			m.stopPoll()
			m.stopPoll = nil
		}
		m.cmd = nil
		m.done = nil
		m.boundPort = 0
		m.activeToken = ""
		m.activeHost = ""
		m.model = nil
		if err != nil {
			m.lastError = err.Error()
			m.appendLocked("process exited with error: " + err.Error())
		} else {
			m.appendLocked("process exited normally")
		}
		exitHook = m.onExitHook
	}
	m.mu.Unlock()
	m.notify()
	close(done)
	if exitHook != nil {
		exitHook(err)
	}
}

func (m *ServiceManager) postJSON(baseURL, token, path string, payload any, timeout time.Duration, dest any) error {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+path, body)
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	cli := &http.Client{Timeout: timeout}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, extractNASMessage(raw))
	}
	if dest != nil && len(raw) > 0 {
		return json.Unmarshal(raw, dest)
	}
	return nil
}

func (m *ServiceManager) runningLocked() bool {
	return m.cmd != nil && m.cmd.Process != nil
}

func (m *ServiceManager) localURLLocked(cfg Config) string {
	if m.runningLocked() {
		cp := cfg
		if m.activeHost != "" {
			cp.ServiceHost = m.activeHost
		}
		return cp.LocalServiceURL(m.boundPort)
	}
	return cfg.LocalServiceURL(cfg.ServicePort)
}

func (m *ServiceManager) append(line string) {
	m.mu.Lock()
	m.appendLocked(line)
	m.mu.Unlock()
	m.notify()
}

func (m *ServiceManager) appendLocked(line string) {
	entry := time.Now().Format("15:04:05") + " " + line
	m.logs = append(m.logs, entry)
	if len(m.logs) > maxPanelLogLines {
		m.logs = append([]string(nil), m.logs[len(m.logs)-maxPanelLogLines:]...)
	}
}

func parseListenPort(line string) (int, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), "LUMICHERA_LISTEN ")
	if !ok {
		return 0, false
	}
	p, err := strconv.Atoi(strings.TrimSpace(rest))
	if err != nil || p < 1 || p > 65535 {
		return 0, false
	}
	return p, true
}

func buildManagedEnv(cfg Config) []string {
	drop := map[string]bool{
		"LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AI_TOKEN":     true,
		"LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AI_PAIRS":     true,
		"LUMICHERA_UI_LANGUAGE":                         true,
		"LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_TORCH_DEVICE": true,
	}
	out := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if ok && drop[strings.ToUpper(k)] {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"PYTHONUNBUFFERED=1",
		"PYTHONUTF8=1",
		"PYTHONIOENCODING=utf-8",
		"LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_TORCH_DEVICE="+cfg.TorchDevice,
	)
	return out
}

func sanitizeLogArgs(args []string) string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 0; i < len(out)-1; i++ {
		if out[i] == "--token" {
			out[i+1] = "***"
		}
	}
	return strings.Join(out, " ")
}
