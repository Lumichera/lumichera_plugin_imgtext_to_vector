package panel

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed static/index.html
var staticFS embed.FS

// IsLoopbackListenAddr reports whether listenAddr binds strictly to a loopback host
// (127.0.0.1, ::1, or localhost). Any wildcard or non-loopback address returns false.
func IsLoopbackListenAddr(listenAddr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return false
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Server provides the local management panel UI & external registration lifecycle API.
type Server struct {
	store          *ConfigStore
	manager        *ServiceManager
	nas            *NASClient
	reg            *RegistrationManager
	pkgDir         string
	panelAuthToken string
}

func NewServer(store *ConfigStore, manager *ServiceManager, nasClient *NASClient, pkgDir string) *Server {
	if nasClient == nil {
		nasClient = NewNASClient()
	}
	reg := NewRegistrationManager(store, manager, nasClient, pkgDir)
	return &Server{
		store:   store,
		manager: manager,
		nas:     nasClient,
		reg:     reg,
		pkgDir:  pkgDir,
	}
}

// SetPanelAuthToken enables authentication on all /api/* endpoints (required for non-loopback listening).
func (s *Server) SetPanelAuthToken(tok string) {
	s.panelAuthToken = strings.TrimSpace(tok)
}

// Registration returns the registration state machine coordinator for lifecycle hooks.
func (s *Server) Registration() *RegistrationManager {
	return s.reg
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	staticSub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		http.ServeFileFS(w, r, staticSub, "index.html")
	})
	// Icon strictly comes from validated manifest.json (no hardcoded fallback on manifest failure).
	mux.HandleFunc("/icon.png", func(w http.ResponseWriter, r *http.Request) {
		m, err := s.reg.ResolveManifest()
		if err != nil || m == nil || len(m.IconBytes) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(m.IconBytes)
	})

	api := func(h http.HandlerFunc) http.HandlerFunc {
		return s.withPanelAuth(h)
	}

	mux.HandleFunc("/api/state", api(s.handleState))
	mux.HandleFunc("/api/config", api(s.handleConfig))
	mux.HandleFunc("/api/token/regenerate", api(s.handleTokenRegenerate))
	mux.HandleFunc("/api/service/start", api(s.handleServiceStart))
	mux.HandleFunc("/api/service/stop", api(s.handleServiceStop))
	mux.HandleFunc("/api/service/restart", api(s.handleServiceRestart))
	mux.HandleFunc("/api/service/load", api(s.handleModelLoad))
	mux.HandleFunc("/api/service/test", api(s.handleVectorTest))
	mux.HandleFunc("/api/logs/clear", api(s.handleClearLogs))
	mux.HandleFunc("/api/nas/register", api(s.handleNASAddAndRegister))
	mux.HandleFunc("/api/nas/{i}/register", api(s.handleNASReregister))
	mux.HandleFunc("/api/nas/{i}/unregister", api(s.handleNASUnregister))
	mux.HandleFunc("/api/nas/{i}/cleanup-orphans", api(s.handleNASCleanupOrphans))
	mux.HandleFunc("/api/nas/{i}", api(s.handleNASDelete))
	return mux
}

func (s *Server) withPanelAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.panelAuthToken != "" {
			provided := strings.TrimSpace(r.Header.Get("X-Panel-Token"))
			if provided == "" {
				if rawAuth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(rawAuth, "Bearer ") {
					provided = strings.TrimSpace(strings.TrimPrefix(rawAuth, "Bearer "))
				}
			}
			if len(provided) != len(s.panelAuthToken) || subtle.ConstantTimeCompare([]byte(provided), []byte(s.panelAuthToken)) != 1 {
				writeErr(w, http.StatusUnauthorized, "panel authentication required")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) statePayload() map[string]any {
	mv := s.reg.ManifestView()
	return map[string]any{
		"config":        s.store.Get().View(),
		"config_path":   s.store.Path(),
		"manifest":      mv,
		"service":       s.manager.Snapshot(),
		"logs":          s.manager.Logs(),
		"models":        SupportedModels,
		"devices":       []string{"auto", "cpu", "cu124", "cu126", "cu128", "cu129"},
		"version":       mv.Version,
		"panel_auth_on": s.panelAuthToken != "",
	}
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, s.statePayload())
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.reg.IsStopping() {
		writeErr(w, http.StatusConflict, formatNASError(ErrManagerStopping))
		return
	}
	// Identity fields are NOT accepted here; manifest.json is the single source of truth.
	var req struct {
		PythonPath        string `json:"python_path"`
		EntryScript       string `json:"entry_script"`
		ServiceHost       string `json:"service_host"`
		ServicePort       int    `json:"service_port"`
		AdvertiseURL      string `json:"advertise_url"`
		ModelName         string `json:"model_name"`
		ModelsConfig      string `json:"models_config"`
		ModelsRoot        string `json:"models_root"`
		ModelWeightSHA256 string `json:"model_weight_sha256"`
		ModelVersion      string `json:"model_version"`
		AutoLoad          bool   `json:"auto_load"`
		AutoStart         bool   `json:"auto_start"`
		TorchDevice       string `json:"torch_device"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	before := s.store.Get()
	after, err := s.store.Update(func(c *Config) error {
		c.PythonPath = req.PythonPath
		c.EntryScript = req.EntryScript
		c.ServiceHost = req.ServiceHost
		c.ServicePort = req.ServicePort
		c.AdvertiseURL = req.AdvertiseURL
		c.ModelName = req.ModelName
		c.ModelsConfig = req.ModelsConfig
		c.ModelsRoot = req.ModelsRoot
		c.ModelWeightSHA256 = req.ModelWeightSHA256
		c.ModelVersion = req.ModelVersion
		c.AutoLoad = req.AutoLoad
		c.AutoStart = req.AutoStart
		c.TorchDevice = req.TorchDevice
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	urlOrBindingChanged := before.AdvertiseURL != after.AdvertiseURL ||
		before.ServiceHost != after.ServiceHost ||
		before.ServicePort != after.ServicePort
	if urlOrBindingChanged {
		if s.manager.Snapshot().Running {
			s.reg.OnConfigOrManifestChanged()
		} else {
			s.reg.MarkPendingConfigChange()
		}
	}

	msg := "部署配置已保存（插件身份信息严格来自 manifest.json）"
	if s.manager.Snapshot().Running {
		msg += "；部分运行参数需重启服务后生效"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "state": s.statePayload()})
}

func (s *Server) handleTokenRegenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.reg.IsStopping() {
		writeErr(w, http.StatusConflict, formatNASError(ErrManagerStopping))
		return
	}
	tok, err := GenerateToken()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := s.store.Update(func(c *Config) error {
		c.Token = tok
		return nil
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	msg := "已生成新 Bearer Token（仅本次响应一次性展示，请妥善保存）"
	if s.manager.Snapshot().Running {
		msg += "；请点击「重启」使新 --token 生效，面板将自动先注销旧快照再注册新快照"
	} else {
		// Service is stopped: only bump generation & record pending snapshot; never send POST until service starts.
		s.reg.MarkPendingConfigChange()
		msg += "；服务未运行，已标记待协调，待服务启动后再执行注册"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"message":    msg,
		"token_once": tok,
		"state":      s.statePayload(),
	})
}

func (s *Server) handleServiceStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.reg.IsStopping() {
		writeErr(w, http.StatusConflict, formatNASError(ErrManagerStopping))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.manager.Start(ctx); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.reg.OnServiceStarted()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "服务已启动", "state": s.statePayload()})
}

func (s *Server) handleServiceStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	releaseGate := s.reg.AcquireStopGate()
	defer releaseGate()

	unregErr := s.reg.UnregisterAllBeforeStop(r.Context())
	if err := s.manager.Stop(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	msg := "服务已停止（已按旧快照完成 NAS 注销）"
	if unregErr != nil {
		msg = "服务已停止，但部分 NAS 注销未完成（已保留旧快照供重试）: " + unregErr.Error()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "state": s.statePayload()})
}

func (s *Server) handleServiceRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.reg.IsStopping() {
		writeErr(w, http.StatusConflict, formatNASError(ErrManagerStopping))
		return
	}
	if s.manager.Snapshot().Running {
		releaseGate := s.reg.AcquireStopGate()
		_ = s.reg.UnregisterAllBeforeStop(r.Context())
		_ = s.manager.Stop()
		releaseGate()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.manager.Start(ctx); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.reg.OnServiceStarted()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "服务已重启", "state": s.statePayload()})
}

func (s *Server) handleModelLoad(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ModelName    string `json:"model_name"`
		SHA256       string `json:"sha256"`
		ModelVersion string `json:"model_version"`
	}
	_ = readJSON(r, &req)
	cfg := s.store.Get()
	name := strings.TrimSpace(req.ModelName)
	if name == "" {
		name = cfg.ModelName
	}
	sha := strings.TrimSpace(req.SHA256)
	if sha == "" {
		sha = cfg.ModelWeightSHA256
	}
	ver := strings.TrimSpace(req.ModelVersion)
	if ver == "" {
		ver = cfg.ModelVersion
	}
	if err := s.manager.LoadModel(name, sha, ver); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":    false,
			"error": err.Error(),
			"state": s.statePayload(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "模型加载完成: " + name, "state": s.statePayload()})
}

func (s *Server) handleVectorTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	_ = readJSON(r, &req)
	dim, norm, ms, err := s.manager.TestTextVector(req.Text)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"dim":        dim,
		"norm":       norm,
		"elapsed_ms": ms,
		"message":    fmt.Sprintf("推理成功：%d 维，L2 范数 %.5f，耗时 %d ms", dim, norm, ms),
	})
}

func (s *Server) handleClearLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.manager.ClearLogs()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": s.statePayload()})
}

func (s *Server) handleNASAddAndRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if _, err := NormalizeHTTPURL(req.URL); err != nil {
		writeErr(w, http.StatusBadRequest, "请输入合法的 NAS 地址（如 http://127.0.0.1:8962）")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.reg.AddAndRegister(ctx, req.Name, req.URL); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrManagerStopping) {
			status = http.StatusConflict
		} else if errors.Is(err, ErrManifestInvalid) || errors.Is(err, ErrIdentityConflict) || errors.Is(err, ErrInvalidNASURL) || errors.Is(err, ErrServiceURLReq) || errors.Is(err, ErrServiceKeyReq) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"ok":    false,
			"error": formatNASError(err),
			"state": s.statePayload(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "已通过 external 协议注册到 " + strings.TrimRight(strings.TrimSpace(req.URL), "/"),
		"state":   s.statePayload(),
	})
}

func (s *Server) handleNASReregister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	idx, ok := parseIndex(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "NAS 目标不存在")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.reg.RegisterTarget(ctx, idx); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrManagerStopping) {
			status = http.StatusConflict
		} else if errors.Is(err, ErrTargetNotFound) || errors.Is(err, ErrManifestInvalid) || errors.Is(err, ErrIdentityConflict) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"ok":    false,
			"error": formatNASError(err),
			"state": s.statePayload(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "注册成功",
		"state":   s.statePayload(),
	})
}

func (s *Server) handleNASUnregister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	idx, ok := parseIndex(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "NAS 目标不存在")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.reg.UnregisterTarget(ctx, idx); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrTargetNotFound) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"ok":    false,
			"error": formatNASError(err),
			"state": s.statePayload(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "已注销并关闭自动恢复",
		"state":   s.statePayload(),
	})
}

func (s *Server) handleNASCleanupOrphans(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	idx, ok := parseIndex(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "NAS 目标不存在")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.reg.CleanupOrphans(ctx, idx); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrTargetNotFound) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"ok":    false,
			"error": formatNASError(err),
			"state": s.statePayload(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "残留远端注册快照已清理完成",
		"state":   s.statePayload(),
	})
}

func (s *Server) handleNASDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	idx, ok := parseIndex(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "NAS 目标不存在")
		return
	}
	force := strings.EqualFold(r.URL.Query().Get("force"), "true") || r.URL.Query().Get("force") == "1"
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.reg.DeleteTarget(ctx, idx, force); err != nil {
		status := http.StatusConflict
		if errors.Is(err, ErrTargetNotFound) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"ok":    false,
			"error": formatNASError(err),
			"state": s.statePayload(),
		})
		return
	}
	msg := "已移除 NAS 目标"
	if force {
		msg = "已强制清理本地 NAS 目标记录（如远端仍有残留请人工核查）"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": msg,
		"state":   s.statePayload(),
	})
}

func formatNASError(err error) string {
	switch {
	case errors.Is(err, ErrManagerStopping):
		return "注册管理器正在停服/关闭中，已拒绝新的注册或配置协调请求"
	case errors.Is(err, ErrManifestInvalid):
		return "Manifest 校验失败，已阻断注册: " + err.Error()
	case errors.Is(err, ErrIdentityConflict):
		return "旧配置身份字段与 manifest.json 冲突，已阻断注册: " + err.Error()
	case errors.Is(err, ErrNASModeConflict):
		return "NAS 返回模式或身份冲突（不自动重试）: " + err.Error()
	case errors.Is(err, ErrNASForbidden):
		return "NAS 拒绝权限（403，不自动重试）: " + err.Error()
	case errors.Is(err, ErrNASUnreachable):
		return "NAS 无法回调探测本服务的 /model/status（503）：请先启动服务并确保对外上报地址可达（" + err.Error() + "）"
	case errors.Is(err, ErrNASUnauthorized):
		return "NAS 拒绝凭据或时间戳（401，不自动重试）：请检查时钟偏差与 Token（" + err.Error() + "）"
	case errors.Is(err, ErrNASProbeFailed):
		return "NAS 探活异常（500，等待人工检查）：服务模型状态可能为 failed（" + err.Error() + "）"
	case errors.Is(err, ErrUnregisterBeforeDel):
		return "注销或残留清理失败，已保留目标与旧快照以便重试；如确认远端已清理可使用强制清理（" + err.Error() + "）"
	default:
		return err.Error()
	}
}

func parseIndex(r *http.Request) (int, bool) {
	i, err := strconv.Atoi(r.PathValue("i"))
	return i, err == nil && i >= 0
}

func readJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}
