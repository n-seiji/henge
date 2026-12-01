package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLoadHidesGoogleServiceAccountKeyFromCodex(t *testing.T) {
	clearConfigEnv(t)
	setRequiredEnv(t)
	home := t.TempDir()
	withWorkingDir(t, home)
	t.Setenv("HENGE_HOME", home)
	keyFile := filepath.Join(t.TempDir(), "google.json")
	if err := os.WriteFile(keyFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HENGE_GOOGLE_SERVICE_ACCOUNT_KEY", keyFile)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.GoogleServiceAccount == nil || !slices.Contains(cfg.ProtectedPaths, cfg.GoogleServiceAccount.KeyPath) {
		t.Fatalf("ProtectedPaths = %v, want the service account key %+v", cfg.ProtectedPaths, cfg.GoogleServiceAccount)
	}
}
