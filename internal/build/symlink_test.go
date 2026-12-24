package build

import (
	"os"
	"path/filepath"
	"testing"
)

// symlinkOrSkip creates a symlink, skipping the test where the OS does not
// allow it (e.g. Windows without Developer Mode).
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInspectRepoPathRejectsSymlinks(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "client.key")
	writeFile(t, secret, "-----BEGIN PRIVATE KEY-----")

	cases := map[string]func(clone string) string{
		// The reproduced exploit: a directory symlink to a host credential dir.
		"directory symlink to host dir": func(clone string) string {
			symlinkOrSkip(t, outside, filepath.Join(clone, "cfg"))
			return "cfg/client.key"
		},
		"file symlink to host file": func(clone string) string {
			symlinkOrSkip(t, secret, filepath.Join(clone, "Dockerfile"))
			return "Dockerfile"
		},
		"dangling symlink": func(clone string) string {
			symlinkOrSkip(t, filepath.Join(outside, "missing"), filepath.Join(clone, "Dockerfile"))
			return "Dockerfile"
		},
		"symlink inside the repo": func(clone string) string {
			writeFile(t, filepath.Join(clone, "real.Dockerfile"), "FROM scratch")
			symlinkOrSkip(t, "real.Dockerfile", filepath.Join(clone, "Dockerfile"))
			return "Dockerfile"
		},
		"directory where a file is expected": func(clone string) string {
			if err := os.MkdirAll(filepath.Join(clone, "Dockerfile"), 0o755); err != nil {
				t.Fatal(err)
			}
			return "Dockerfile"
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			clone := t.TempDir()
			rel := setup(clone)
			if exists, err := inspectRepoPath(clone, rel); err == nil {
				t.Fatalf("inspectRepoPath(%q) = exists=%v, nil; want error", rel, exists)
			}
		})
	}
}

func TestInspectRepoPathRegularFiles(t *testing.T) {
	clone := t.TempDir()
	writeFile(t, filepath.Join(clone, "docker", "Dockerfile.prod"), "FROM scratch")

	if exists, err := inspectRepoPath(clone, "docker/Dockerfile.prod"); err != nil || !exists {
		t.Fatalf("regular file: exists=%v err=%v, want true, nil", exists, err)
	}
	if exists, err := inspectRepoPath(clone, "missing/Dockerfile"); err != nil || exists {
		t.Fatalf("missing file: exists=%v err=%v, want false, nil", exists, err)
	}
}

func TestWriteRepoFileNeverWritesThroughSymlinks(t *testing.T) {
	t.Run("dangling file symlink", func(t *testing.T) {
		outside, clone := t.TempDir(), t.TempDir()
		target := filepath.Join(outside, "planted")
		symlinkOrSkip(t, target, filepath.Join(clone, "Dockerfile"))

		if err := writeRepoFile(clone, "Dockerfile", []byte("FROM scratch")); err == nil {
			t.Fatal("writeRepoFile wrote through a dangling symlink")
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Fatalf("file created outside the clone: %v", err)
		}
	})

	t.Run("directory symlink", func(t *testing.T) {
		outside, clone := t.TempDir(), t.TempDir()
		symlinkOrSkip(t, outside, filepath.Join(clone, "sub"))

		if err := writeRepoFile(clone, "sub/Dockerfile", []byte("FROM scratch")); err == nil {
			t.Fatal("writeRepoFile wrote through a directory symlink")
		}
		if _, err := os.Lstat(filepath.Join(outside, "Dockerfile")); !os.IsNotExist(err) {
			t.Fatalf("file created outside the clone: %v", err)
		}
	})

	t.Run("existing file is not overwritten", func(t *testing.T) {
		clone := t.TempDir()
		writeFile(t, filepath.Join(clone, "Dockerfile"), "FROM repo")
		if err := writeRepoFile(clone, "Dockerfile", []byte("FROM generated")); err == nil {
			t.Fatal("writeRepoFile overwrote an existing file")
		}
	})

	t.Run("creates nested file", func(t *testing.T) {
		clone := t.TempDir()
		if err := writeRepoFile(clone, "deploy/web/Dockerfile", []byte("FROM scratch")); err != nil {
			t.Fatalf("writeRepoFile: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(clone, "deploy", "web", "Dockerfile"))
		if err != nil || string(got) != "FROM scratch" {
			t.Fatalf("written content = %q, %v", got, err)
		}
	})
}
