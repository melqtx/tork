package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/melqtx/tork/internal/config"
)

func TestRunUpdateModePersistsConfig(t *testing.T) {
	dir := t.TempDir()
	if err := runUpdate([]string{"--config-dir", dir, "--mode", "notify"}); err != nil {
		t.Fatalf("runUpdate --mode notify: %v", err)
	}
	cfg, err := config.LoadReadOnlyFrom(dir)
	if err != nil {
		t.Fatalf("LoadReadOnlyFrom: %v", err)
	}
	if got := cfg.UpdatesMode(); got != "notify" {
		t.Fatalf("UpdatesMode() = %q, want notify", got)
	}

	if err := runUpdate([]string{"--config-dir", dir, "--mode", "off"}); err != nil {
		t.Fatalf("runUpdate --mode off: %v", err)
	}
	cfg, err = config.LoadReadOnlyFrom(dir)
	if err != nil {
		t.Fatalf("LoadReadOnlyFrom: %v", err)
	}
	if got := cfg.UpdatesMode(); got != "off" {
		t.Fatalf("UpdatesMode() = %q, want off", got)
	}

	if err := runUpdate([]string{"--config-dir", dir, "--mode", "bogus"}); err == nil {
		t.Fatalf("expected error for invalid updates mode")
	}
}

func TestConfigUpdatesModeDefaultIsAuto(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.LoadReadOnlyFrom(dir)
	if err != nil {
		t.Fatalf("LoadReadOnlyFrom: %v", err)
	}
	if got := cfg.UpdatesMode(); got != "auto" {
		t.Fatalf("default UpdatesMode() = %q, want auto", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.yaml")); !os.IsNotExist(err) {
		t.Fatalf("read-only load should not create config.yaml")
	}
}
