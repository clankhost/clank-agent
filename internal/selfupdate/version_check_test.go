package selfupdate

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

func TestParseVersionOutput(t *testing.T) {
	if got, err := parseVersionOutput("clank-agent 0.6.86 (commit: abc, built: now)\n"); err != nil || got != "0.6.86" {
		t.Errorf("parseVersionOutput() = %q, %v", got, err)
	}
	for _, out := range []string{"", "clank-agent", "Usage: something else"} {
		if got, err := parseVersionOutput(out); err == nil {
			t.Errorf("parseVersionOutput(%q) = %q, want an error", out, got)
		}
	}
}

// A validly signed old release must not install under a newer version label.
func TestApplyRejectsMislabelledSignedBinary(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	archive, sha := createFakeArchive(t, "new")
	digest, _ := hex.DecodeString(sha)
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest)
	if err != nil {
		t.Fatal(err)
	}
	srv := serveArchive(t, archive)
	defer srv.Close()

	dir := t.TempDir()
	bin := filepath.Join(dir, "clank-agent")
	origKey, origResolver, origVersion := SigningPublicKey, execPathResolver, binaryVersion
	t.Cleanup(func() { SigningPublicKey, execPathResolver, binaryVersion = origKey, origResolver, origVersion })
	SigningPublicKey = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	execPathResolver = func() (string, error) { return bin, nil }

	for _, tc := range []struct{ actual, wantPhase, wantBinary string }{
		{"0.9.0", "version", "old"},
		{"2.0.0", "", "new"},
	} {
		if err := os.WriteFile(bin, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
		binaryVersion = func(context.Context, string) (string, error) { return tc.actual, nil }
		err := Apply(srv.URL, sha, hex.EncodeToString(sig), "1.0.0", "2.0.0")
		if (err == nil) != (tc.wantPhase == "") || ErrorPhase(err) != tc.wantPhase {
			t.Errorf("actual version %s: err = %v, want phase %q", tc.actual, err, tc.wantPhase)
		}
		if got, _ := os.ReadFile(bin); string(got) != tc.wantBinary {
			t.Errorf("actual version %s: installed binary = %q, want %q", tc.actual, got, tc.wantBinary)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, ".clank-update-*")); len(left) != 0 {
			t.Errorf("staging directories left behind: %v", left)
		}
	}
}
