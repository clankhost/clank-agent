package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveAgentConfigDir_RefusesNonConfigDir(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(other, []byte("important"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := removeAgentConfigDir(dir); err == nil {
		t.Fatal("expected error when config.yaml is absent")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("unrelated file should remain intact: %v", err)
	}
}

func TestRemoveAgentConfigDir_RemovesOnlyKnownFilesAndPreservesSharedDir(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"config.yaml", "client.key", "unrelated.conf"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	if err := removeAgentConfigDir(dir); err != nil {
		t.Fatalf("removeAgentConfigDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.yaml")); !os.IsNotExist(err) {
		t.Fatal("expected config.yaml to be removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "client.key")); !os.IsNotExist(err) {
		t.Fatal("expected client.key to be removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "unrelated.conf")); err != nil {
		t.Fatalf("unrelated.conf must not be deleted: %v", err)
	}
}

func TestResolveUninstallConfigDir_AcceptsFilePath(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte("server_id: s1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := resolveUninstallConfigDir(cfg); got != dir {
		t.Fatalf("got %q, want %q", got, dir)
	}
}
