package panel

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	ExpectedSchemaVersion   = 1
	ExpectedPluginKind      = "expand"
	ExpectedPluginMode      = "external"
	ExpectedProtocolVersion = "1"
	maxIconFileBytes        = 1 << 20 // 1 MiB
	maxIconDimension        = 1024
	maxNameUTF8Bytes        = 32
)

var (
	// Strict SemVer without leading "v" and without "+build" metadata.
	semverStrictRe = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?$`)
	pngMagic       = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

	ErrManifestInvalid  = errors.New("invalid plugin manifest")
	ErrIdentityConflict = errors.New("legacy config identity conflicts with manifest")
)

// ManifestHealth describes the health check declaration in manifest.json.
type ManifestHealth struct {
	Path            string `json:"path"`
	IntervalSec     int    `json:"interval_sec"`
	TimeoutSec      int    `json:"timeout_sec"`
	ReadyTimeoutSec int    `json:"ready_timeout_sec"`
}

// Manifest represents the strict external plugin manifest (single source of truth).
type Manifest struct {
	SchemaVersion   int             `json:"schema_version"`
	ID              string          `json:"id"`
	Kind            string          `json:"kind"`
	Type            string          `json:"type"`
	Name            string          `json:"name"`
	Version         string          `json:"version"`
	Author          string          `json:"author"`
	Homepage        string          `json:"homepage"`
	Description     string          `json:"description"`
	Icon            string          `json:"icon"`
	ProtocolVersion string          `json:"protocol_version"`
	Mode            string          `json:"mode"`
	Health          *ManifestHealth `json:"health,omitempty"`
	Runtime         json.RawMessage `json:"runtime,omitempty"`

	// Derived & verified fields (never serialized back to manifest.json).
	IconBytes   []byte `json:"-"`
	IconDataURL string `json:"-"`
	IconSHA256  string `json:"-"`
	SourcePath  string `json:"-"`
}

// ManifestView is a safe summary returned to the UI via /api/state.
type ManifestView struct {
	Valid           bool   `json:"valid"`
	Error           string `json:"error"`
	ID              string `json:"id"`
	Kind            string `json:"kind"`
	Type            string `json:"type"`
	Name            string `json:"name"`
	Version         string `json:"version"`
	ProtocolVersion string `json:"protocol_version"`
	Mode            string `json:"mode"`
	Author          string `json:"author"`
	Description     string `json:"description"`
	Homepage        string `json:"homepage"`
	Icon            string `json:"icon"`
	IconSHA256      string `json:"icon_sha256"`
}

// LegacyIdentityFields holds optional identity fields read from an old panel-config.json
// solely for fail-closed conflict detection against manifest.json.
type LegacyIdentityFields struct {
	PluginID    string
	PluginName  string
	Description string
	Author      string
	Homepage    string
}

// ValidateSemVer checks strict SemVer without leading "v" and without "+build".
func ValidateSemVer(v string) error {
	s := strings.TrimSpace(v)
	if s == "" || strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") || strings.Contains(s, "+") {
		return fmt.Errorf("invalid semver %q: must not have leading 'v' or '+build'", v)
	}
	if !semverStrictRe.MatchString(s) {
		return fmt.Errorf("invalid semver %q", v)
	}
	return nil
}

// LoadAndValidateManifest strictly loads and validates <pkgDir>/manifest.json and its icon.
// It fails closed on any missing file, schema mismatch, invalid icon, or forbidden runtime block.
func LoadAndValidateManifest(pkgDir string) (*Manifest, error) {
	if strings.TrimSpace(pkgDir) == "" {
		return nil, fmt.Errorf("%w: package directory is empty", ErrManifestInvalid)
	}
	absPkgDir, err := filepath.Abs(pkgDir)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve package directory: %v", ErrManifestInvalid, err)
	}
	realPkgDir, err := filepath.EvalSymlinks(absPkgDir)
	if err != nil {
		return nil, fmt.Errorf("%w: package directory not accessible: %v", ErrManifestInvalid, err)
	}

	manifestPath := filepath.Join(realPkgDir, "manifest.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("%w: read manifest.json: %v", ErrManifestInvalid, err)
	}

	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(raw, &topLevel); err != nil {
		return nil, fmt.Errorf("%w: parse manifest JSON: %v", ErrManifestInvalid, err)
	}
	if topLevel == nil {
		return nil, fmt.Errorf("%w: manifest JSON must be an object", ErrManifestInvalid)
	}
	if rtRaw, exists := topLevel["runtime"]; exists {
		trimmedRT := bytes.TrimSpace(rtRaw)
		if len(trimmedRT) > 0 && string(trimmedRT) != "null" {
			return nil, fmt.Errorf("%w: external manifest must not declare runtime", ErrManifestInvalid)
		}
	}

	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%w: decode manifest fields: %v", ErrManifestInvalid, err)
	}
	m.SourcePath = manifestPath

	if err := validateManifestFields(&m); err != nil {
		return nil, err
	}

	iconBytes, err := loadAndValidateIcon(realPkgDir, m.Icon)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	sum := sha256.Sum256(iconBytes)
	m.IconBytes = iconBytes
	m.IconDataURL = IconPNGDataURL(iconBytes)
	m.IconSHA256 = hex.EncodeToString(sum[:])

	return &m, nil
}

func validateManifestFields(m *Manifest) error {
	if m.SchemaVersion != ExpectedSchemaVersion {
		return fmt.Errorf("%w: schema_version=%d, want %d", ErrManifestInvalid, m.SchemaVersion, ExpectedSchemaVersion)
	}
	if m.Kind != ExpectedPluginKind {
		return fmt.Errorf("%w: kind=%q, want %q", ErrManifestInvalid, m.Kind, ExpectedPluginKind)
	}
	if m.Type != ExpandPluginType {
		return fmt.Errorf("%w: type=%q, want %q", ErrManifestInvalid, m.Type, ExpandPluginType)
	}
	if m.ID != DefaultPluginID {
		return fmt.Errorf("%w: id=%q, want %q", ErrManifestInvalid, m.ID, DefaultPluginID)
	}
	if err := ValidateAppID(m.ID); err != nil {
		return fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	if m.Mode != ExpectedPluginMode {
		return fmt.Errorf("%w: mode=%q, want %q", ErrManifestInvalid, m.Mode, ExpectedPluginMode)
	}
	if m.ProtocolVersion != ExpectedProtocolVersion {
		return fmt.Errorf("%w: protocol_version=%q, want %q", ErrManifestInvalid, m.ProtocolVersion, ExpectedProtocolVersion)
	}

	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" || !utf8.ValidString(m.Name) || len(m.Name) > maxNameUTF8Bytes {
		return fmt.Errorf("%w: name must be 1..%d UTF-8 bytes", ErrManifestInvalid, maxNameUTF8Bytes)
	}
	m.Version = strings.TrimSpace(m.Version)
	if err := ValidateSemVer(m.Version); err != nil {
		return fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	m.Author = strings.TrimSpace(m.Author)
	if m.Author == "" {
		return fmt.Errorf("%w: author is required", ErrManifestInvalid)
	}
	m.Description = strings.TrimSpace(m.Description)
	if m.Description == "" {
		return fmt.Errorf("%w: description is required", ErrManifestInvalid)
	}
	m.Homepage = strings.TrimSpace(m.Homepage)
	if m.Homepage != "" {
		norm, err := NormalizeHTTPURL(m.Homepage)
		if err != nil {
			return fmt.Errorf("%w: invalid homepage URL %q", ErrManifestInvalid, m.Homepage)
		}
		m.Homepage = norm
	}

	if m.Health != nil {
		if strings.TrimSpace(m.Health.Path) != "/model/status" {
			return fmt.Errorf("%w: health.path=%q, want /model/status", ErrManifestInvalid, m.Health.Path)
		}
		if m.Health.IntervalSec < 1 || m.Health.IntervalSec > 3600 {
			return fmt.Errorf("%w: health.interval_sec=%d out of range", ErrManifestInvalid, m.Health.IntervalSec)
		}
		if m.Health.TimeoutSec < 1 || m.Health.TimeoutSec > 300 {
			return fmt.Errorf("%w: health.timeout_sec=%d out of range", ErrManifestInvalid, m.Health.TimeoutSec)
		}
		if m.Health.ReadyTimeoutSec < 1 || m.Health.ReadyTimeoutSec > 3600 {
			return fmt.Errorf("%w: health.ready_timeout_sec=%d out of range", ErrManifestInvalid, m.Health.ReadyTimeoutSec)
		}
	}

	if len(bytes.TrimSpace(m.Runtime)) > 0 && string(bytes.TrimSpace(m.Runtime)) != "null" {
		return fmt.Errorf("%w: external manifest must not contain runtime", ErrManifestInvalid)
	}

	return nil
}

func isSafeRelativePackagePath(rel string) bool {
	if rel == "" || strings.TrimSpace(rel) != rel {
		return false
	}
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") || filepath.IsAbs(rel) {
		return false
	}
	first := strings.Split(strings.ReplaceAll(rel, "\\", "/"), "/")[0]
	if strings.Contains(first, ":") {
		return false
	}
	for _, part := range strings.Split(strings.ReplaceAll(rel, "\\", "/"), "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	cleaned := filepath.Clean(rel)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || filepath.IsAbs(cleaned) {
		return false
	}
	return true
}

func loadAndValidateIcon(realPkgDir, iconRel string) ([]byte, error) {
	if !isSafeRelativePackagePath(iconRel) {
		return nil, fmt.Errorf("unsafe icon path %q", iconRel)
	}
	joined := filepath.Join(realPkgDir, filepath.FromSlash(iconRel))
	realIconPath, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return nil, fmt.Errorf("icon file not found or unreadable (%q): %v", iconRel, err)
	}
	relToRoot, err := filepath.Rel(realPkgDir, realIconPath)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) || filepath.IsAbs(relToRoot) {
		return nil, fmt.Errorf("icon path %q escapes package directory", iconRel)
	}
	info, err := os.Stat(realIconPath)
	if err != nil || info.IsDir() {
		return nil, fmt.Errorf("icon %q is not a regular file", iconRel)
	}
	if info.Size() <= int64(len(pngMagic)) || info.Size() > maxIconFileBytes {
		return nil, fmt.Errorf("icon %q size %d out of allowed bounds", iconRel, info.Size())
	}
	raw, err := os.ReadFile(realIconPath)
	if err != nil {
		return nil, fmt.Errorf("read icon %q: %v", iconRel, err)
	}
	if !bytes.HasPrefix(raw, pngMagic) {
		return nil, fmt.Errorf("icon %q is not a valid PNG (bad magic header)", iconRel)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("icon %q failed PNG decode validation", iconRel)
	}
	if cfg.Width > maxIconDimension || cfg.Height > maxIconDimension {
		return nil, fmt.Errorf("icon %q dimensions %dx%d exceed %dx%d limit", iconRel, cfg.Width, cfg.Height, maxIconDimension, maxIconDimension)
	}
	return raw, nil
}

// CheckLegacyIdentityConflict returns an error if any non-empty legacy identity field
// in an old panel-config.json disagrees with the authoritative manifest.json.
func CheckLegacyIdentityConflict(m *Manifest, legacy LegacyIdentityFields) error {
	if m == nil {
		return fmt.Errorf("%w: manifest is nil", ErrManifestInvalid)
	}
	var conflicts []string
	if v := strings.TrimSpace(legacy.PluginID); v != "" && v != m.ID {
		conflicts = append(conflicts, fmt.Sprintf("plugin_id=%q != manifest.id=%q", v, m.ID))
	}
	if v := strings.TrimSpace(legacy.PluginName); v != "" && v != m.Name {
		conflicts = append(conflicts, fmt.Sprintf("plugin_name=%q != manifest.name=%q", v, m.Name))
	}
	if v := strings.TrimSpace(legacy.Author); v != "" && v != m.Author {
		conflicts = append(conflicts, fmt.Sprintf("author=%q != manifest.author=%q", v, m.Author))
	}
	if v := strings.TrimSpace(legacy.Description); v != "" && v != m.Description {
		conflicts = append(conflicts, fmt.Sprintf("description mismatch"))
	}
	if v := strings.TrimSpace(legacy.Homepage); v != "" && v != m.Homepage {
		conflicts = append(conflicts, fmt.Sprintf("homepage=%q != manifest.homepage=%q", v, m.Homepage))
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("%w: %s", ErrIdentityConflict, strings.Join(conflicts, "; "))
	}
	return nil
}

// CheckVersionMatch ensures manifest.version matches an expected artifact/release version.
func CheckVersionMatch(m *Manifest, expectedVersion string) error {
	if m == nil {
		return fmt.Errorf("%w: manifest is nil", ErrManifestInvalid)
	}
	want := strings.TrimSpace(expectedVersion)
	if want == "" {
		return nil
	}
	if err := ValidateSemVer(want); err != nil {
		return fmt.Errorf("%w: expected version invalid: %v", ErrManifestInvalid, err)
	}
	if m.Version != want {
		return fmt.Errorf("%w: manifest version %q != expected version %q", ErrManifestInvalid, m.Version, want)
	}
	return nil
}

// View returns a UI-safe summary of the manifest (or error when invalid).
func ManifestStatusView(m *Manifest, loadErr error) ManifestView {
	if loadErr != nil || m == nil {
		msg := "manifest not loaded"
		if loadErr != nil {
			msg = loadErr.Error()
		}
		return ManifestView{
			Valid: false,
			Error: msg,
		}
	}
	return ManifestView{
		Valid:           true,
		Error:           "",
		ID:              m.ID,
		Kind:            m.Kind,
		Type:            m.Type,
		Name:            m.Name,
		Version:         m.Version,
		ProtocolVersion: m.ProtocolVersion,
		Mode:            m.Mode,
		Author:          m.Author,
		Description:     m.Description,
		Homepage:        m.Homepage,
		Icon:            m.Icon,
		IconSHA256:      m.IconSHA256,
	}
}
