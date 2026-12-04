package panel

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed static/index.html
var staticFS embed.FS

const maxStrictJSONBodyBytes = 1 << 20 // 1 MiB

var ErrRequestBodyTooLarge = errors.New("request body exceeds 1 MiB limit")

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
	serviceClient  *LumicheraServiceClient
	reg            *RegistrationManager
	pkgDir         string
	panelAuthToken string
}

func NewServer(store *ConfigStore, manager *ServiceManager, serviceClient *LumicheraServiceClient, pkgDir string) *Server {
	if serviceClient == nil {
		serviceClient = NewLumicheraServiceClient()
	}
	reg := NewRegistrationManager(store, manager, serviceClient, pkgDir)
	return &Server{
		store:         store,
		manager:       manager,
		serviceClient: serviceClient,
		reg:           reg,
		pkgDir:        pkgDir,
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
	mux.HandleFunc("/api/lumichera_service/register", api(s.handleLumicheraServiceAddAndRegister))
	mux.HandleFunc("/api/lumichera_service/{i}/register", api(s.handleLumicheraServiceReregister))
	mux.HandleFunc("/api/lumichera_service/{i}/unregister", api(s.handleLumicheraServiceUnregister))
	mux.HandleFunc("/api/lumichera_service/{i}/cleanup-orphans", api(s.handleLumicheraServiceCleanupOrphans))
	mux.HandleFunc("/api/lumichera_service/{i}", api(s.handleLumicheraServiceDelete))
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
	cfg := s.store.Get()
	models, err := modelAliases(cfg.ModelsConfig, s.pkgDir)
	modelsError := ""
	if err != nil {
		models = []ModelAlias{}
		modelsError = err.Error()
	}
	return map[string]any{
		"config":        cfg.View(),
		"config_path":   s.store.Path(),
		"manifest":      mv,
		"service":       s.manager.Snapshot(),
		"logs":          s.manager.Logs(),
		"models":        models,
		"models_error":  modelsError,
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
		writeErr(w, http.StatusConflict, formatLumicheraServiceError(ErrManagerStopping))
		return
	}
	// Identity fields and legacy/unknown fields are strictly rejected; manifest.json is the single source of truth.
	var req struct {
		PythonPath        *string     `json:"python_path"`
		EntryScript       *string     `json:"entry_script"`
		ServiceHost       *string     `json:"service_host"`
		ServicePort       *int        `json:"service_port"`
		AdvertiseURL      *string     `json:"advertise_url"`
		ModelName         *ModelAlias `json:"model_name"`
		ModelsConfig      *string     `json:"models_config"`
		ModelsRoot        *string     `json:"models_root"`
		ModelWeightSHA256 *string     `json:"model_weight_sha256"`
		ModelVersion      *string     `json:"model_version"`
		AutoLoad          *bool       `json:"auto_load"`
		AutoStart         *bool       `json:"auto_start"`
		TorchDevice       *string     `json:"torch_device"`
	}
	if err := readJSONStrict(r, &req); err != nil {
		writeReadJSONErr(w, err)
		return
	}

	before := s.store.Get()
	after, err := s.store.Update(func(c *Config) error {
		if req.PythonPath != nil {
			c.PythonPath = *req.PythonPath
		}
		if req.EntryScript != nil {
			c.EntryScript = *req.EntryScript
		}
		if req.ServiceHost != nil {
			c.ServiceHost = *req.ServiceHost
		}
		if req.ServicePort != nil {
			c.ServicePort = *req.ServicePort
		}
		if req.AdvertiseURL != nil {
			c.AdvertiseURL = *req.AdvertiseURL
		}
		previousName, previousRegistry := c.ModelName, c.ModelsConfig
		if req.ModelsConfig != nil {
			c.ModelsConfig = strings.TrimSpace(*req.ModelsConfig)
		}
		if req.ModelName != nil {
			c.ModelName = ModelAlias(strings.TrimSpace(string(*req.ModelName)))
			if c.ModelName != "" {
				if err := validateModelAlias(c.ModelName, c.ModelsConfig, s.pkgDir); err != nil {
					return err
				}
			}
		} else if c.ModelsConfig != previousRegistry && c.ModelName != "" {
			if err := validateModelAlias(c.ModelName, c.ModelsConfig, s.pkgDir); err != nil {
				c.ModelName = ""
			}
		}
		if c.ModelName != previousName || c.ModelsConfig != previousRegistry {
			c.ModelWeightSHA256 = ""
			c.ModelVersion = ""
		}
		if req.ModelsRoot != nil {
			c.ModelsRoot = *req.ModelsRoot
		}
		if req.ModelWeightSHA256 != nil {
			c.ModelWeightSHA256 = *req.ModelWeightSHA256
		}
		if req.ModelVersion != nil {
			c.ModelVersion = *req.ModelVersion
		}
		if req.AutoLoad != nil {
			c.AutoLoad = *req.AutoLoad
		}
		if req.AutoStart != nil {
			c.AutoStart = *req.AutoStart
		}
		if req.TorchDevice != nil {
			c.TorchDevice = *req.TorchDevice
		}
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
		writeErr(w, http.StatusConflict, formatLumicheraServiceError(ErrManagerStopping))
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
		writeErr(w, http.StatusConflict, formatLumicheraServiceError(ErrManagerStopping))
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
	releaseGate, ok := s.reg.tryAcquireStopGate()
	if !ok {
		writeErr(w, http.StatusConflict, formatLumicheraServiceError(ErrManagerStopping))
		return
	}
	defer releaseGate()

	unregErr := s.reg.UnregisterAllBeforeStop(r.Context())
	if err := s.manager.Stop(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	msg := "服务已停止（已按旧快照完成 lumichera_service 注销）"
	if unregErr != nil {
		msg = "服务已停止，但部分 lumichera_service 注销未完成（已保留旧快照供重试）: " + unregErr.Error()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "state": s.statePayload()})
}

func (s *Server) handleServiceRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.restartService(w, r, nil)
}

func (s *Server) restartService(w http.ResponseWriter, r *http.Request, selected *modelSelection) {
	releaseGate, ok := s.reg.tryAcquireStopGate()
	if !ok {
		writeErr(w, http.StatusConflict, formatLumicheraServiceError(ErrManagerStopping))
		return
	}
	defer releaseGate()

	if s.manager.Snapshot().Running {
		_ = s.reg.UnregisterAllBeforeStop(r.Context())
		if err := s.manager.Stop(); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.manager.start(ctx, selected); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	releaseGate()
	s.reg.OnServiceStarted()
	message := "服务已重启"
	if selected != nil {
		message += "，正在加载 " + string(selected.Name)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": message, "state": s.statePayload()})
}

func (s *Server) handleModelLoad(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ModelName    ModelAlias `json:"model_name"`
		SHA256       *string    `json:"sha256"`
		ModelVersion *string    `json:"model_version"`
		Restart      bool       `json:"restart"`
	}
	if r.ContentLength != 0 {
		if err := readJSONStrict(r, &req); err != nil {
			writeReadJSONErr(w, err)
			return
		}
	}
	cfg := s.store.Get()
	selected := cfg.modelSelection()
	name := ModelAlias(strings.TrimSpace(string(req.ModelName)))
	if name != "" && name != selected.Name {
		selected = modelSelection{Name: name}
	}
	if err := validateModelAlias(selected.Name, cfg.ModelsConfig, s.pkgDir); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.SHA256 != nil {
		selected.SHA256 = strings.TrimSpace(*req.SHA256)
	}
	if req.ModelVersion != nil {
		selected.Version = strings.TrimSpace(*req.ModelVersion)
	}
	if selected.SHA256 != "" {
		if _, err := hex.DecodeString(selected.SHA256); len(selected.SHA256) != 64 || err != nil {
			writeErr(w, http.StatusBadRequest, "sha256 必须留空或填写 64 位十六进制摘要")
			return
		}
	}
	if req.Restart {
		s.restartService(w, r, &selected)
		return
	}
	if err := s.manager.LoadModel(string(selected.Name), selected.SHA256, selected.Version); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":    false,
			"error": err.Error(),
			"state": s.statePayload(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "模型加载完成: " + string(selected.Name), "state": s.statePayload()})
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

func (s *Server) handleLumicheraServiceAddAndRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if err := readJSONStrict(r, &req); err != nil {
		writeReadJSONErr(w, err)
		return
	}
	if _, err := NormalizeHTTPURL(req.URL); err != nil {
		writeErr(w, http.StatusBadRequest, "请输入合法的 lumichera_service 地址（如 http://127.0.0.1:8962）")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.reg.AddAndRegister(ctx, req.Name, req.URL); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrManagerStopping) {
			status = http.StatusConflict
		} else if errors.Is(err, ErrManifestInvalid) || errors.Is(err, ErrInvalidLumicheraServiceURL) || errors.Is(err, ErrServiceURLReq) || errors.Is(err, ErrServiceKeyReq) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"ok":    false,
			"error": formatLumicheraServiceError(err),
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

func (s *Server) handleLumicheraServiceReregister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	idx, ok := parseIndex(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "lumichera_service 目标不存在")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.reg.RegisterTarget(ctx, idx); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrManagerStopping) {
			status = http.StatusConflict
		} else if errors.Is(err, ErrTargetNotFound) || errors.Is(err, ErrManifestInvalid) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"ok":    false,
			"error": formatLumicheraServiceError(err),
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

func (s *Server) handleLumicheraServiceUnregister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	idx, ok := parseIndex(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "lumichera_service 目标不存在")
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
			"error": formatLumicheraServiceError(err),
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

func (s *Server) handleLumicheraServiceCleanupOrphans(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	idx, ok := parseIndex(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "lumichera_service 目标不存在")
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
			"error": formatLumicheraServiceError(err),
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

func (s *Server) handleLumicheraServiceDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	idx, ok := parseIndex(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "lumichera_service 目标不存在")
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
			"error": formatLumicheraServiceError(err),
			"state": s.statePayload(),
		})
		return
	}
	msg := "已移除 lumichera_service 目标"
	if force {
		msg = "已强制清理本地 lumichera_service 目标记录（如远端仍有残留请人工核查）"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": msg,
		"state":   s.statePayload(),
	})
}

func formatLumicheraServiceError(err error) string {
	switch {
	case errors.Is(err, ErrManagerStopping):
		return "注册管理器正在停服/关闭中，已拒绝新的注册或配置协调请求"
	case errors.Is(err, ErrManifestInvalid):
		return "Manifest 校验失败，已阻断注册: " + err.Error()
	case errors.Is(err, ErrLumicheraServiceModeConflict):
		return "lumichera_service 返回模式或身份冲突（不自动重试）: " + err.Error()
	case errors.Is(err, ErrLumicheraServiceForbidden):
		return "lumichera_service 拒绝权限（403，不自动重试）: " + err.Error()
	case errors.Is(err, ErrLumicheraServiceUnreachable):
		return "lumichera_service 无法回调探测本服务的 /model/status（503）：请先启动服务并确保对外上报地址可达（" + err.Error() + "）"
	case errors.Is(err, ErrLumicheraServiceUnauthorized):
		return "lumichera_service 拒绝凭据或时间戳（401，不自动重试）：请检查时钟偏差与 Token（" + err.Error() + "）"
	case errors.Is(err, ErrLumicheraServiceProbeFailed):
		return "lumichera_service 探活异常（500，等待人工检查）：服务模型状态可能为 failed（" + err.Error() + "）"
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

func readJSONStrict(r *http.Request, dst any) error {
	defer r.Body.Close()
	if r.ContentLength > maxStrictJSONBodyBytes {
		return ErrRequestBodyTooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxStrictJSONBodyBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxStrictJSONBodyBytes {
		return ErrRequestBodyTooLarge
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty JSON body")
	}
	if trimmed[0] != '{' {
		return errors.New("JSON body must be an object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON value")
		}
		return fmt.Errorf("trailing data: %w", err)
	}
	return nil
}

func writeReadJSONErr(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrRequestBodyTooLarge) {
		writeErr(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}
