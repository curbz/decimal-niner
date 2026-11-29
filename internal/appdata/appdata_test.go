package appdata

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveCreatesFirstRunUserFiles(t *testing.T) {
	originalDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	workingDir := t.TempDir()
	if err := os.Chdir(workingDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(originalDir) })

	configHome := t.TempDir()
	dataHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("LOCALAPPDATA", dataHome)
	t.Setenv("APPDATA", configHome)

	defaultConfigDir := filepath.Join(workingDir, "default-config")
	if err := os.MkdirAll(filepath.Join(defaultConfigDir, "resources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultConfigDir, "config.yaml"), []byte("d9:\n  resources_path: resources\n  logging_level: info\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultConfigDir, "resources", "phrases.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	paths, err := Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	if !paths.FirstRun {
		t.Fatal("FirstRun = false, want true")
	}
	if _, err := os.Stat(paths.ConfigFile); err != nil {
		t.Fatalf("config was not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(paths.ResourcesDir, "phrases.json")); err != nil {
		t.Fatalf("resource was not copied: %v", err)
	}
	config, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), paths.ResourcesDir) {
		t.Fatalf("copied config does not contain resource path %q:\n%s", paths.ResourcesDir, config)
	}
}

func TestResolveDoesNotOverwriteExistingUserFiles(t *testing.T) {
	originalDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	workingDir := t.TempDir()
	if err := os.Chdir(workingDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(originalDir) })

	configHome := t.TempDir()
	dataHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("LOCALAPPDATA", dataHome)
	t.Setenv("APPDATA", configHome)

	paths, err := Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	customResource := filepath.Join(paths.ResourcesDir, "custom.json")
	if err := os.WriteFile(customResource, []byte("custom"), 0o644); err != nil {
		t.Fatal(err)
	}

	pathsAgain, err := Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(customResource)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "custom" {
		t.Fatalf("existing resource changed: %q", content)
	}
	if pathsAgain.FirstRun {
		t.Fatal("second resolution incorrectly reported first run")
	}
}

func TestResolveExplicitConfig(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "custom.yaml")
	paths, err := Resolve(configFile, "")
	if err != nil {
		t.Fatal(err)
	}
	absolute, err := filepath.Abs(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if paths.ConfigFile != absolute {
		t.Fatalf("ConfigFile = %q, want %q", paths.ConfigFile, absolute)
	}
}
