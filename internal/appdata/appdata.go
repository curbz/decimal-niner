package appdata

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"gopkg.in/yaml.v3"
)

const (
	AppName = "decimal-niner"
)

// Paths contains the resolved editable files and packaged assets.
type Paths struct {
	ConfigFile   string
	ConfigDir    string
	ResourcesDir string
	WebDir       string
	FirstRun     bool
}

// Resolve prepares the first-run user configuration and resource directories.
// Explicit config and D9_CONFIG_PATH continue to take precedence.
func Resolve(explicitConfig, resourcesEnv string) (Paths, error) {
	var result Paths

	if explicitConfig != "" {
		configFile, err := filepath.Abs(explicitConfig)
		if err != nil {
			return result, err
		}
		result.ConfigFile = configFile
		result.ConfigDir = filepath.Dir(configFile)
		if resourcesEnv != "" {
			result.ResourcesDir = absolutePath(resourcesEnv)
		} else {
			result.ResourcesDir = filepath.Join(filepath.Dir(configFile), "resources")
		}
		result.WebDir = findWebDir()
		return result, ensureExplicitResources(result, resourcesEnv)
	}

	if envConfig := os.Getenv("D9_CONFIG_PATH"); envConfig != "" {
		configFile, err := filepath.Abs(envConfig)
		if err != nil {
			return result, err
		}
		result.ConfigFile = configFile
		result.ConfigDir = filepath.Dir(configFile)
		if resourcesEnv != "" {
			result.ResourcesDir = absolutePath(resourcesEnv)
		} else {
			result.ResourcesDir = filepath.Join(filepath.Dir(configFile), "resources")
		}
		result.WebDir = findWebDir()
		return result, ensureExplicitResources(result, resourcesEnv)
	}

	// Source-checkout convenience: continue using files alongside the working
	// directory instead of immediately creating OS user-data copies.
	if fileExists("config.yaml") && dirExists("resources") {
		configFile, _ := filepath.Abs("config.yaml")
		resourcesDir, _ := filepath.Abs("resources")
		return Paths{
			ConfigFile:   configFile,
			ConfigDir:    filepath.Dir(configFile),
			ResourcesDir: resourcesDir,
			WebDir:       findWebDir(),
		}, nil
	}

	configDir, resourcesDir, err := userDirectories()
	if err != nil {
		return result, err
	}
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return result, err
	}
	if err := os.MkdirAll(resourcesDir, 0o755); err != nil {
		return result, err
	}

	configFile := filepath.Join(configDir, "config.yaml")
	result = Paths{
		ConfigFile:   configFile,
		ConfigDir:    configDir,
		ResourcesDir: resourcesDir,
		WebDir:       findWebDir(),
	}

	if !fileExists(configFile) {
		result.FirstRun = true
		defaultConfig := findDefaultConfig()
		if defaultConfig != "" {
			if err := copyFileNoOverwrite(defaultConfig, configFile); err != nil {
				return result, err
			}
			if err := setResourcesPath(configFile, resourcesDir); err != nil {
				return result, err
			}
		} else if err := writeMinimalConfig(configFile, resourcesDir); err != nil {
			return result, err
		}
	}

	if resourcesEnv != "" {
		result.ResourcesDir = absolutePath(resourcesEnv)
		if err := os.MkdirAll(result.ResourcesDir, 0o755); err != nil {
			return result, err
		}
	}

	defaultResources := findDefaultResources()
	if defaultResources != "" {
		if err := copyDirectoryNoOverwrite(defaultResources, result.ResourcesDir); err != nil {
			return result, err
		}
	}

	return result, nil
}

func ensureExplicitResources(paths Paths, resourcesEnv string) error {
	if resourcesEnv != "" {
		return os.MkdirAll(paths.ResourcesDir, 0o755)
	}
	return nil
}

func absolutePath(path string) string {
	absolute, err := filepath.Abs(path)
	if err == nil {
		return absolute
	}
	return filepath.Clean(path)
}

func userDirectories() (string, string, error) {
	configRoot, err := os.UserConfigDir()
	if err != nil {
		return "", "", fmt.Errorf("resolve user config directory: %w", err)
	}

	if runtime.GOOS == "linux" {
		configDir := filepath.Join(configRoot, AppName)
		dataRoot := os.Getenv("XDG_DATA_HOME")
		if dataRoot == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", "", err
			}
			dataRoot = filepath.Join(home, ".local", "share")
		}
		return configDir, filepath.Join(dataRoot, AppName, "resources"), nil
	}

	if runtime.GOOS == "darwin" {
		base := filepath.Join(configRoot, AppName)
		return base, filepath.Join(base, "resources"), nil
	}

	dataRoot := os.Getenv("LOCALAPPDATA")
	if dataRoot == "" {
		dataRoot = configRoot
	}
	base := filepath.Join(dataRoot, AppName)
	return filepath.Join(configRoot, AppName), filepath.Join(base, "resources"), nil
}

func findWebDir() string {
	candidates := []string{"web"}
	if executable, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(executable), "web"))
	}
	for _, candidate := range candidates {
		if fileExists(filepath.Join(candidate, "config.html")) {
			absolute, err := filepath.Abs(candidate)
			if err == nil {
				return absolute
			}
			return candidate
		}
	}
	return "web"
}

func findDefaultConfig() string {
	candidates := []string{
		filepath.Join("default-config", "config.yaml"),
		filepath.Join("config.yaml"),
	}
	if executable, err := os.Executable(); err == nil {
		executableDir := filepath.Dir(executable)
		candidates = append(candidates,
			filepath.Join(executableDir, "default-config", "config.yaml"),
			filepath.Join(executableDir, "config.yaml"),
		)
	}
	for _, candidate := range candidates {
		if fileExists(candidate) {
			absolute, err := filepath.Abs(candidate)
			if err == nil {
				return absolute
			}
			return candidate
		}
	}
	return ""
}

func findDefaultResources() string {
	candidates := []string{
		filepath.Join("default-config", "resources"),
		filepath.Join("resources"),
	}
	if executable, err := os.Executable(); err == nil {
		executableDir := filepath.Dir(executable)
		candidates = append(candidates,
			filepath.Join(executableDir, "default-config", "resources"),
			filepath.Join(executableDir, "resources"),
		)
	}
	for _, candidate := range candidates {
		if dirExists(candidate) {
			absolute, err := filepath.Abs(candidate)
			if err == nil {
				return absolute
			}
			return candidate
		}
	}
	return ""
}

func writeMinimalConfig(path, resourcesDir string) error {
	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	d9 := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	pairs := [][2]string{
		{"resources_path", resourcesDir},
		{"logging_level", "info"},
		{"traffic_engine", "vat"},
		{"auto_start_traffic_engine", "false"},
		{"auto_open_ui_in_browser", "true"},
	}
	for _, pair := range pairs {
		key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: pair[0]}
		valueTag := "!!str"
		if pair[0] == "auto_start_traffic_engine" {
			valueTag = "!!bool"
		}
		if pair[0] == "auto_open_ui_in_browser" {
			valueTag = "!!bool"
		}
		value := &yaml.Node{Kind: yaml.ScalarNode, Tag: valueTag, Value: pair[1]}
		if pair[0] == "auto_start_traffic_engine" || pair[0] == "auto_open_ui_in_browser" {
			value.Value = pair[1]
		}
		d9.Content = append(d9.Content, key, value)
	}
	root.Content = append(root.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "d9"}, d9,
	)
	data, err := yaml.Marshal(root)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func setResourcesPath(configFile, resourcesDir string) error {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return err
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}
	if len(root.Content) == 0 {
		return nil
	}
	mapping := root.Content[0]

	if d9Index := mappingIndex(mapping, "d9"); d9Index >= 0 {
		d9 := mapping.Content[d9Index+1]
		if resourceIndex := mappingIndex(d9, "resources_path"); resourceIndex >= 0 {
			d9.Content[resourceIndex+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: resourcesDir}
		} else {
			d9.Content = append(d9.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "resources_path"},
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: resourcesDir},
			)
		}
	}

	if atcIndex := mappingIndex(mapping, "atc"); atcIndex >= 0 {
		atc := mapping.Content[atcIndex+1]
		if airlinesIndex := mappingIndex(atc, "airlines_file"); airlinesIndex >= 0 {
			airlinesFile := atc.Content[airlinesIndex+1].Value
			if airlinesFile == "resources/airlines.json" {
				atc.Content[airlinesIndex+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: filepath.Join(resourcesDir, "airlines.json")}
			}
		}
	}

	encoded, err := yaml.Marshal(&root)
	if err != nil {
		return err
	}
	return os.WriteFile(configFile, encoded, 0o644)
}

func mappingIndex(node *yaml.Node, key string) int {
	if node.Kind != yaml.MappingNode {
		return -1
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return i
		}
	}
	return -1
}

func resourcesDirEmpty(path string) bool {
	entries, err := os.ReadDir(path)
	return err == nil && len(entries) == 0
}

func copyDirectoryNoOverwrite(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if fileExists(target) {
			return nil
		}
		return copyWalkFile(path, target)
	})
}

func copyFileNoOverwrite(source, destination string) error {
	if fileExists(destination) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	sourceFile, err := os.Open(source)
	if err != nil {
		return err
	}
	defer sourceFile.Close()
	info, err := sourceFile.Stat()
	if err != nil {
		return err
	}
	destinationFile, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(destinationFile, sourceFile)
	closeErr := destinationFile.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func copyWalkFile(source, destination string) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	sourceFile, err := os.Open(source)
	if err != nil {
		return err
	}
	defer sourceFile.Close()
	destinationFile, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(destinationFile, sourceFile)
	closeErr := destinationFile.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
