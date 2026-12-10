package panel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const defaultModelAlias ModelAlias = "chinese-clip-vit-base-patch16"

var ValidTorchDevices = map[string]bool{
	"auto":  true,
	"cpu":   true,
	"cu124": true,
	"cu126": true,
	"cu128": true,
	"cu129": true,
}

// DesiredState represents operator intent for a lumichera_service registration target.
type DesiredState string

const (
	DesiredRegistered   DesiredState = "registered"
	DesiredUnregistered DesiredState = "unregistered"
)

// CurrentState represents the panel's last observed/applied local state (never equated to live lumichera_service state).
type CurrentState string

const (
	CurrentUnknown       CurrentState = "unknown"
	CurrentRegistered    CurrentState = "registered"
	CurrentUnregistered  CurrentState = "unregistered"
	CurrentRegistering   CurrentState = "registering"
	CurrentUnregistering CurrentState = "unregistering"
	CurrentRetryWait     CurrentState = "retry_wait"
)

// RegistrationSnapshot freezes the exact tuple used for a successful or pending registration.
type RegistrationSnapshot struct {
	LumicheraServiceURL string `json:"lumichera_service_url"`
	ServiceURL          string `json:"service_url"`
	Token               string `json:"token"`
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Type                string `json:"type"`
	Version             string `json:"version"`
	ProtocolVersion     string `json:"protocol_version"`
	Author              string `json:"author"`
	Description         string `json:"description"`
	Homepage            string `json:"homepage"`
	IconSHA256          string `json:"icon_sha256"`
}

func (s *RegistrationSnapshot) Clone() *RegistrationSnapshot {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

func (s *RegistrationSnapshot) SameBinding(other *RegistrationSnapshot) bool {
	if s == nil || other == nil {
		return s == other
	}
	return s.LumicheraServiceURL == other.LumicheraServiceURL &&
		s.ServiceURL == other.ServiceURL &&
		s.Token == other.Token &&
		s.ID == other.ID &&
		s.Name == other.Name &&
		s.Type == other.Type &&
		s.Version == other.Version &&
		s.ProtocolVersion == other.ProtocolVersion &&
		s.Author == other.Author &&
		s.Description == other.Description &&
		s.Homepage == other.Homepage &&
		s.IconSHA256 == other.IconSHA256
}

func (s *RegistrationSnapshot) ToRegisterRequest(iconDataURL string) ExternalRegisterRequest {
	return ExternalRegisterRequest{
		ID:              s.ID,
		Name:            s.Name,
		Type:            s.Type,
		URL:             s.ServiceURL,
		Key:             s.Token,
		Version:         s.Version,
		ProtocolVersion: s.ProtocolVersion,
		Icon:            iconDataURL,
		Author:          s.Author,
		Description:     s.Description,
		Homepage:        s.Homepage,
	}
}

// OrphanSnapshot persists a stale-generation snapshot whose compensating DELETE failed,
// ensuring remote residue is tracked until explicitly cleaned up.
type OrphanSnapshot struct {
	Generation int64                 `json:"generation"`
	Snapshot   *RegistrationSnapshot `json:"snapshot"`
	LastError  string                `json:"last_error"`
	RecordedAt string                `json:"recorded_at"`
}

func (o OrphanSnapshot) Clone() OrphanSnapshot {
	o.Snapshot = o.Snapshot.Clone()
	return o
}

// LumicheraServiceTarget persists the per-target external registration state machine.
type LumicheraServiceTarget struct {
	Name              string                `json:"name"`
	URL               string                `json:"url"`
	AutoRestore       bool                  `json:"auto_restore"`
	DesiredState      DesiredState          `json:"desired_state"`
	CurrentState      CurrentState          `json:"current_state"`
	Generation        int64                 `json:"generation"`
	AppliedGeneration int64                 `json:"applied_generation"`
	ActiveSnapshot    *RegistrationSnapshot `json:"active_snapshot,omitempty"`
	PendingSnapshot   *RegistrationSnapshot `json:"pending_snapshot,omitempty"`
	OrphanSnapshots   []OrphanSnapshot      `json:"orphan_snapshots,omitempty"`
	RetryAttempt      int                   `json:"retry_attempt"`
	NextRetryAt       string                `json:"next_retry_at"`
	LastError         string                `json:"last_error"`
	LastSync          string                `json:"last_sync"`
}

func (t LumicheraServiceTarget) Clone() LumicheraServiceTarget {
	t.ActiveSnapshot = t.ActiveSnapshot.Clone()
	t.PendingSnapshot = t.PendingSnapshot.Clone()
	if len(t.OrphanSnapshots) > 0 {
		out := make([]OrphanSnapshot, len(t.OrphanSnapshots))
		for i, o := range t.OrphanSnapshots {
			out[i] = o.Clone()
		}
		t.OrphanSnapshots = out
	} else {
		t.OrphanSnapshots = nil
	}
	return t
}

// RedactedSnapshot omits the secret token for safe API/UI rendering.
type RedactedSnapshot struct {
	LumicheraServiceURL string `json:"lumichera_service_url"`
	ServiceURL          string `json:"service_url"`
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Type                string `json:"type"`
	Version             string `json:"version"`
	ProtocolVersion     string `json:"protocol_version"`
	IconSHA256          string `json:"icon_sha256"`
}

func redactSnapshot(s *RegistrationSnapshot) *RedactedSnapshot {
	if s == nil {
		return nil
	}
	return &RedactedSnapshot{
		LumicheraServiceURL: s.LumicheraServiceURL,
		ServiceURL:          s.ServiceURL,
		ID:                  s.ID,
		Name:                s.Name,
		Type:                s.Type,
		Version:             s.Version,
		ProtocolVersion:     s.ProtocolVersion,
		IconSHA256:          s.IconSHA256,
	}
}

// OrphanSnapshotView is the sanitized view of an orphaned remote snapshot.
type OrphanSnapshotView struct {
	Generation int64             `json:"generation"`
	Snapshot   *RedactedSnapshot `json:"snapshot,omitempty"`
	LastError  string            `json:"last_error"`
	RecordedAt string            `json:"recorded_at"`
}

// LumicheraServiceTargetView is the sanitized representation returned in /api/state.
type LumicheraServiceTargetView struct {
	Name              string               `json:"name"`
	URL               string               `json:"url"`
	AutoRestore       bool                 `json:"auto_restore"`
	DesiredState      DesiredState         `json:"desired_state"`
	CurrentState      CurrentState         `json:"current_state"`
	Generation        int64                `json:"generation"`
	AppliedGeneration int64                `json:"applied_generation"`
	HasActiveSnapshot bool                 `json:"has_active_snapshot"`
	ActiveSnapshot    *RedactedSnapshot    `json:"active_snapshot,omitempty"`
	PendingSnapshot   *RedactedSnapshot    `json:"pending_snapshot,omitempty"`
	OrphanCount       int                  `json:"orphan_count"`
	OrphanSnapshots   []OrphanSnapshotView `json:"orphan_snapshots,omitempty"`
	RetryAttempt      int                  `json:"retry_attempt"`
	NextRetryAt       string               `json:"next_retry_at"`
	LastError         string               `json:"last_error"`
	LastSync          string               `json:"last_sync"`
}

// Config holds deployment-only parameters for the local management panel.
// Plugin identity (id/name/type/version/protocol/author/description/homepage/icon)
// comes strictly from manifest.json and is NOT configurable here.
type Config struct {
	PythonPath              string                   `json:"python_path"`
	EntryScript             string                   `json:"entry_script"` // bootstrap.py | ai.py
	ServiceHost             string                   `json:"service_host"`
	ServicePort             int                      `json:"service_port"` // 0 = auto
	AdvertiseURL            string                   `json:"advertise_url"`
	Token                   string                   `json:"token"`
	ModelName               ModelAlias               `json:"model_name"`
	ModelsConfig            string                   `json:"models_config"`
	ModelsRoot              string                   `json:"models_root"`
	ModelWeightSHA256       string                   `json:"model_weight_sha256"`
	ModelVersion            string                   `json:"model_version"`
	AutoLoad                bool                     `json:"auto_load"`
	AutoStart               bool                     `json:"auto_start"`
	TorchDevice             string                   `json:"torch_device"`
	LumicheraServiceTargets []LumicheraServiceTarget `json:"lumichera_service_targets"`
}

// DefaultConfig returns deployment-only defaults.
func DefaultConfig() Config {
	tok, _ := GenerateToken()
	return Config{
		PythonPath:              "python",
		EntryScript:             "bootstrap.py",
		ServiceHost:             "127.0.0.1",
		ServicePort:             18080,
		Token:                   tok,
		ModelName:               defaultModelAlias,
		ModelsConfig:            "models.json",
		AutoLoad:                true,
		AutoStart:               false,
		TorchDevice:             "auto",
		LumicheraServiceTargets: []LumicheraServiceTarget{},
	}
}

func (c *Config) Normalize() error {
	if strings.TrimSpace(c.PythonPath) == "" {
		c.PythonPath = "python"
	} else {
		c.PythonPath = strings.TrimSpace(c.PythonPath)
	}
	c.EntryScript = strings.TrimSpace(c.EntryScript)
	if c.EntryScript == "" {
		c.EntryScript = "bootstrap.py"
	}
	if c.EntryScript != "bootstrap.py" && c.EntryScript != "ai.py" {
		return fmt.Errorf("entry_script must be bootstrap.py or ai.py, got %q", c.EntryScript)
	}
	c.ServiceHost = strings.TrimSpace(c.ServiceHost)
	if c.ServiceHost == "" {
		c.ServiceHost = "127.0.0.1"
	}
	if c.ServicePort < 0 || c.ServicePort > 65535 {
		return fmt.Errorf("service_port must be 0..65535, got %d", c.ServicePort)
	}
	c.AdvertiseURL = strings.TrimRight(strings.TrimSpace(c.AdvertiseURL), "/")
	if c.AdvertiseURL != "" {
		norm, err := NormalizeHTTPURL(c.AdvertiseURL)
		if err != nil {
			return fmt.Errorf("invalid advertise_url: %w", err)
		}
		c.AdvertiseURL = norm
	}
	c.Token = strings.TrimSpace(c.Token)
	if strings.EqualFold(c.Token, "REPLACE_WITH_64_HEX_RANDOM_TOKEN") {
		return errors.New("token must not be the example placeholder; leave empty to auto-generate")
	}
	if c.Token == "" {
		tok, err := GenerateToken()
		if err != nil {
			return err
		}
		c.Token = tok
	}
	c.ModelName = ModelAlias(strings.TrimSpace(string(c.ModelName)))
	c.ModelsConfig = strings.TrimSpace(c.ModelsConfig)
	c.ModelsRoot = strings.TrimSpace(c.ModelsRoot)
	c.ModelWeightSHA256 = strings.ToLower(strings.TrimSpace(c.ModelWeightSHA256))
	c.ModelVersion = strings.TrimSpace(c.ModelVersion)
	c.TorchDevice = strings.ToLower(strings.TrimSpace(c.TorchDevice))
	if c.TorchDevice == "" {
		c.TorchDevice = "auto"
	}
	if !ValidTorchDevices[c.TorchDevice] {
		return fmt.Errorf("invalid torch_device %q", c.TorchDevice)
	}
	if c.LumicheraServiceTargets == nil {
		c.LumicheraServiceTargets = []LumicheraServiceTarget{}
	}
	for i := range c.LumicheraServiceTargets {
		normalizeLumicheraServiceTarget(&c.LumicheraServiceTargets[i])
	}
	return nil
}

func normalizeLumicheraServiceTarget(t *LumicheraServiceTarget) {
	t.Name = strings.TrimSpace(t.Name)
	if norm, err := NormalizeHTTPURL(t.URL); err == nil {
		t.URL = norm
	} else {
		t.URL = strings.TrimRight(strings.TrimSpace(t.URL), "/")
	}

	if t.DesiredState == "" && t.CurrentState == "" && t.Generation == 0 &&
		t.ActiveSnapshot == nil && len(t.OrphanSnapshots) == 0 {
		t.DesiredState = DesiredUnregistered
		t.CurrentState = CurrentUnregistered
		return
	}

	if t.DesiredState != DesiredRegistered && t.DesiredState != DesiredUnregistered {
		t.DesiredState = DesiredUnregistered
	}
	switch t.CurrentState {
	case CurrentUnknown, CurrentRegistered, CurrentUnregistered, CurrentRegistering, CurrentUnregistering, CurrentRetryWait:
	default:
		t.CurrentState = CurrentUnknown
	}
	if (t.ActiveSnapshot != nil || len(t.OrphanSnapshots) > 0) && t.CurrentState == CurrentUnregistered {
		t.CurrentState = CurrentUnknown
	}
}

// LocalServiceURL returns the loopback/local base URL for the panel to reach ai.py.
func (c Config) LocalServiceURL(actualPort int) string {
	port := actualPort
	if port <= 0 {
		port = c.ServicePort
	}
	if port <= 0 {
		return ""
	}
	h := strings.TrimSpace(c.ServiceHost)
	if h == "" || h == "0.0.0.0" || h == "::" || h == "[::]" {
		h = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(strings.Trim(h, "[]"), strconv.Itoa(port))
}

// EffectiveAdvertiseURL returns the external service URL registered with lumichera_service.
func (c Config) EffectiveAdvertiseURL(actualPort int) string {
	if strings.TrimSpace(c.AdvertiseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.AdvertiseURL), "/")
	}
	return c.LocalServiceURL(actualPort)
}

// MaskToken produces a redacted display hint and never exposes the full secret token.
func MaskToken(tok string) string {
	s := strings.TrimSpace(tok)
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "…" + s[len(s)-4:]
}

// ConfigView is the sanitized config returned by /api/state (never exposes full Bearer Token).
type ConfigView struct {
	PythonPath              string                       `json:"python_path"`
	EntryScript             string                       `json:"entry_script"`
	ServiceHost             string                       `json:"service_host"`
	ServicePort             int                          `json:"service_port"`
	AdvertiseURL            string                       `json:"advertise_url"`
	HasToken                bool                         `json:"has_token"`
	TokenMasked             string                       `json:"token_masked"`
	ModelName               ModelAlias                   `json:"model_name"`
	ModelsConfig            string                       `json:"models_config"`
	ModelsRoot              string                       `json:"models_root"`
	ModelWeightSHA256       string                       `json:"model_weight_sha256"`
	ModelVersion            string                       `json:"model_version"`
	AutoLoad                bool                         `json:"auto_load"`
	AutoStart               bool                         `json:"auto_start"`
	TorchDevice             string                       `json:"torch_device"`
	LumicheraServiceTargets []LumicheraServiceTargetView `json:"lumichera_service_targets"`
}

func (c Config) View() ConfigView {
	targets := make([]LumicheraServiceTargetView, len(c.LumicheraServiceTargets))
	for i, t := range c.LumicheraServiceTargets {
		var orphans []OrphanSnapshotView
		if len(t.OrphanSnapshots) > 0 {
			orphans = make([]OrphanSnapshotView, len(t.OrphanSnapshots))
			for j, o := range t.OrphanSnapshots {
				orphans[j] = OrphanSnapshotView{
					Generation: o.Generation,
					Snapshot:   redactSnapshot(o.Snapshot),
					LastError:  o.LastError,
					RecordedAt: o.RecordedAt,
				}
			}
		}
		targets[i] = LumicheraServiceTargetView{
			Name:              t.Name,
			URL:               t.URL,
			AutoRestore:       t.AutoRestore,
			DesiredState:      t.DesiredState,
			CurrentState:      t.CurrentState,
			Generation:        t.Generation,
			AppliedGeneration: t.AppliedGeneration,
			HasActiveSnapshot: t.ActiveSnapshot != nil,
			ActiveSnapshot:    redactSnapshot(t.ActiveSnapshot),
			PendingSnapshot:   redactSnapshot(t.PendingSnapshot),
			OrphanCount:       len(t.OrphanSnapshots),
			OrphanSnapshots:   orphans,
			RetryAttempt:      t.RetryAttempt,
			NextRetryAt:       t.NextRetryAt,
			LastError:         t.LastError,
			LastSync:          t.LastSync,
		}
	}
	return ConfigView{
		PythonPath:              c.PythonPath,
		EntryScript:             c.EntryScript,
		ServiceHost:             c.ServiceHost,
		ServicePort:             c.ServicePort,
		AdvertiseURL:            c.AdvertiseURL,
		HasToken:                strings.TrimSpace(c.Token) != "",
		TokenMasked:             MaskToken(c.Token),
		ModelName:               c.ModelName,
		ModelsConfig:            c.ModelsConfig,
		ModelsRoot:              c.ModelsRoot,
		ModelWeightSHA256:       c.ModelWeightSHA256,
		ModelVersion:            c.ModelVersion,
		AutoLoad:                c.AutoLoad,
		AutoStart:               c.AutoStart,
		TorchDevice:             c.TorchDevice,
		LumicheraServiceTargets: targets,
	}
}

// ConfigStore is a thread-safe JSON config store.
type ConfigStore struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

func OpenConfigStore(path string) (*ConfigStore, error) {
	s := &ConfigStore{
		path: path,
		cfg:  DefaultConfig(),
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if err := s.cfg.Normalize(); err != nil {
				return nil, err
			}
			if saveErr := s.saveLocked(); saveErr != nil {
				return nil, saveErr
			}
			return s, nil
		}
		return nil, err
	}

	var loaded Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&loaded); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("parse config %s: unexpected trailing JSON value", path)
		}
		return nil, fmt.Errorf("parse config %s: trailing data: %w", path, err)
	}
	if err := loaded.Normalize(); err != nil {
		return nil, err
	}
	s.cfg = loaded
	return s, nil
}

func (s *ConfigStore) Path() string {
	return s.path
}

func (s *ConfigStore) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneConfig(s.cfg)
}

func (s *ConfigStore) Update(fn func(*Config) error) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneConfig(s.cfg)
	if err := fn(&next); err != nil {
		return cloneConfig(s.cfg), err
	}
	if err := next.Normalize(); err != nil {
		return cloneConfig(s.cfg), err
	}
	s.cfg = next
	if err := s.saveLocked(); err != nil {
		return cloneConfig(s.cfg), err
	}
	return cloneConfig(s.cfg), nil
}

func cloneConfig(c Config) Config {
	cp := c
	cp.LumicheraServiceTargets = make([]LumicheraServiceTarget, len(c.LumicheraServiceTargets))
	for i, t := range c.LumicheraServiceTargets {
		cp.LumicheraServiceTargets[i] = t.Clone()
	}
	return cp
}

func (s *ConfigStore) saveLocked() error {
	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
