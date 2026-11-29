package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadEnvFileAndDefaults(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := "# comment\nDATABASE_URL=postgresql://u:p@127.0.0.1:5432/aetrix\nEMBY_IMAGE_WEBP_QUALITY='90'\nEMPTY=\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.DatabaseURL(); got != "postgresql://u:p@127.0.0.1:5432/aetrix" {
		t.Errorf("DatabaseURL = %q", got)
	}
	if got := cfg.ImageWebPQuality(); got != 90 {
		t.Errorf("ImageWebPQuality = %d, want 90 (quotes stripped)", got)
	}
	if got := cfg.DBPoolSize(); got != 25 {
		t.Errorf("DBPoolSize default = %d, want 25", got)
	}
	if got := cfg.Get("EMPTY", "fallback"); got != "fallback" {
		t.Errorf("empty value should fall back, got %q", got)
	}
}

func TestProcessEnvOverridesFile(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://env-wins/db")
	cfg, err := Load(filepath.Join(t.TempDir(), "does-not-exist.env"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.DatabaseURL(); got != "postgresql://env-wins/db" {
		t.Errorf("process env should win, got %q", got)
	}
}
