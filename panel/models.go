package panel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const modelsConfigEnv = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_MODELS_CONFIG"

// ModelAlias identifies one entry in the deployment model registry.
type ModelAlias string

type modelSelection struct {
	Name    ModelAlias
	SHA256  string
	Version string
}

func (c Config) modelSelection() modelSelection {
	return modelSelection{c.ModelName, c.ModelWeightSHA256, c.ModelVersion}
}

func modelRegistryPath(configPath, pkgDir string) (string, error) {
	if path := strings.TrimSpace(configPath); path != "" {
		return filepath.Abs(path)
	}
	path := strings.TrimSpace(os.Getenv(modelsConfigEnv))
	if path == "" {
		return "", errors.New("未配置模型映射文件")
	}
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			return home, nil
		}
		path = filepath.Join(home, path[2:])
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(pkgDir, path)
	}
	return path, nil
}

func modelAliases(configPath, pkgDir string) ([]ModelAlias, error) {
	path, err := modelRegistryPath(configPath, pkgDir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("无法读取模型映射文件")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("无法读取模型映射文件")
	}

	var entries []struct {
		Name ModelAlias `json:"name"`
	}
	if strings.HasPrefix(strings.TrimSpace(string(data)), "[") {
		err = json.Unmarshal(data, &entries)
	} else {
		var registry struct {
			Models json.RawMessage `json:"models"`
		}
		if err = json.Unmarshal(data, &registry); err == nil {
			err = json.Unmarshal(registry.Models, &entries)
		}
	}
	if err != nil || entries == nil {
		return nil, errors.New("模型映射文件必须包含有效的模型列表")
	}

	aliases := make([]ModelAlias, 0, len(entries))
	seen := make(map[ModelAlias]bool, len(entries))
	for _, entry := range entries {
		name := ModelAlias(strings.TrimSpace(string(entry.Name)))
		if name == "" || seen[name] {
			return nil, errors.New("模型映射文件包含空别名或重复别名")
		}
		seen[name] = true
		aliases = append(aliases, name)
	}
	return aliases, nil
}

func validateModelAlias(alias ModelAlias, configPath, pkgDir string) error {
	aliases, err := modelAliases(configPath, pkgDir)
	if err != nil {
		return err
	}
	if !slices.Contains(aliases, alias) {
		return fmt.Errorf("模型别名 %q 未在模型映射文件中配置", alias)
	}
	return nil
}
