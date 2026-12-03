package panel

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeValidPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.Set(0, 0, color.RGBA{R: 200, G: 50, B: 50, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func writeValidTestPackage(t *testing.T, manifestJSON string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "icon.png"), makeValidPNGBytes(t), 0o644); err != nil {
		t.Fatal(err)
	}
	if manifestJSON != "" {
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifestJSON), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const validExternalManifestJSON = `{
  "schema_version": 1,
  "id": "lumichera_plugin_imgtext_to_vector",
  "kind": "expand",
  "type": "ImageTextToVector",
  "name": "图文转向量",
  "version": "1.0.0",
  "author": "Lumichera",
  "homepage": "",
  "description": "把中文文本或图片转成向量，供主程序做语义检索与图文匹配。",
  "icon": "icon.png",
  "protocol_version": "1",
  "mode": "external",
  "health": {
    "path": "/model/status",
    "interval_sec": 15,
    "timeout_sec": 5,
    "ready_timeout_sec": 600
  }
}`

func TestManifestLoadRepoPackage(t *testing.T) {
	repoPkg := filepath.Join("..", "src")
	m, err := LoadAndValidateManifest(repoPkg)
	if err != nil {
		t.Fatalf("LoadAndValidateManifest(%s) failed: %v", repoPkg, err)
	}
	if m.ID != DefaultPluginID || m.Type != ExpandPluginType || m.Mode != "external" || m.ProtocolVersion != "1" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	if len(m.IconSHA256) != 64 || !strings.HasPrefix(m.IconDataURL, "data:image/png;base64,") {
		t.Fatalf("expected valid icon digest and data URL")
	}
}

func TestManifestValidationRejectsInvalidCases(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
		mutate   func(dir string)
	}{
		{
			name:     "missing manifest",
			manifest: "",
		},
		{
			name:     "malformed json",
			manifest: "{bad json",
		},
		{
			name:     "wrong mode managed",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"external"`, `"managed"`),
		},
		{
			name:     "runtime block present",
			manifest: strings.Replace(validExternalManifestJSON, `"mode": "external",`, `"mode": "external", "runtime": {"env_type": "python"},`, 1),
		},
		{
			name:     "wrong id",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"lumichera_plugin_imgtext_to_vector"`, `"other-id"`),
		},
		{
			name:     "wrong type",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"ImageTextToVector"`, `"OtherType"`),
		},
		{
			name:     "legacy nonstandard type",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"ImageTextToVector"`, `"LumicheraPluginImgTextToVector"`),
		},
		{
			name:     "wrong protocol",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"protocol_version": "1"`, `"protocol_version": "2"`),
		},
		{
			name:     "semver with v prefix",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"1.0.0"`, `"v1.0.0"`),
		},
		{
			name:     "semver with build metadata",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"1.0.0"`, `"1.0.0+build1"`),
		},
		{
			name:     "icon path traversal",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"icon.png"`, `"../icon.png"`),
		},
		{
			name:     "icon absolute path",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"icon.png"`, `"/tmp/icon.png"`),
		},
		{
			name:     "icon missing",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"icon.png"`, `"missing.png"`),
		},
		{
			name:     "icon not valid png",
			manifest: validExternalManifestJSON,
			mutate: func(dir string) {
				_ = os.WriteFile(filepath.Join(dir, "icon.png"), []byte("not-a-png-file-at-all"), 0o644)
			},
		},
		{
			name:     "wrong health path",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"/model/status"`, `"/healthz"`),
		},
		{
			name:     "name exceeds 32 utf8 bytes",
			manifest: strings.ReplaceAll(validExternalManifestJSON, `"图文转向量"`, `"一二三四五六七八九十甲"`),
		},
		{
			name:     "icon exceeds 1024x1024",
			manifest: validExternalManifestJSON,
			mutate: func(dir string) {
				img := image.NewRGBA(image.Rect(0, 0, 1025, 16))
				var buf bytes.Buffer
				_ = png.Encode(&buf, img)
				_ = os.WriteFile(filepath.Join(dir, "icon.png"), buf.Bytes(), 0o644)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeValidTestPackage(t, tc.manifest)
			if tc.mutate != nil {
				tc.mutate(dir)
			}
			if m, err := LoadAndValidateManifest(dir); err == nil {
				t.Fatalf("expected error for %s, got valid manifest %+v", tc.name, m)
			}
		})
	}
}

func TestManifestSemVerAndLegacyConflict(t *testing.T) {
	for _, ok := range []string{"1.0.0", "2.1.3-rc.1", "0.1.0-alpha.0"} {
		if err := ValidateSemVer(ok); err != nil {
			t.Fatalf("expected valid semver %q, got %v", ok, err)
		}
	}
	for _, bad := range []string{"", "v1.0.0", "1.0.0+meta", "01.0.0", "1.0", "1.0.0-"} {
		if err := ValidateSemVer(bad); err == nil {
			t.Fatalf("expected invalid semver %q", bad)
		}
	}

	dir := writeValidTestPackage(t, validExternalManifestJSON)
	m, err := LoadAndValidateManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Matching legacy identity -> no conflict
	if err := CheckLegacyIdentityConflict(m, LegacyIdentityFields{
		PluginID:    m.ID,
		PluginName:  m.Name,
		Author:      m.Author,
		Description: m.Description,
		Homepage:    m.Homepage,
	}); err != nil {
		t.Fatalf("expected no conflict for matching legacy fields, got %v", err)
	}

	// Conflicting plugin_id -> fail-closed
	if err := CheckLegacyIdentityConflict(m, LegacyIdentityFields{PluginID: "custom-id"}); err == nil {
		t.Fatal("expected identity conflict when legacy plugin_id differs")
	}

	// Version check
	if err := CheckVersionMatch(m, "1.0.0"); err != nil {
		t.Fatalf("expected matching version: %v", err)
	}
	if err := CheckVersionMatch(m, "1.0.1"); err == nil {
		t.Fatal("expected version mismatch error")
	}
}
