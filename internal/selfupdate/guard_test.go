package selfupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// installUpdate simulates a 1.0.0 -> 2.0.0 update that just replaced the binary.
func installUpdate(t *testing.T) (dir string, binary func() string) {
	t.Helper()
	dir = t.TempDir()
	bin := filepath.Join(dir, "clank-agent")
	for path, content := range map[string]string{bin: "new", filepath.Join(dir, "clank-agent.prev"): "old"} {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := SaveState(dir, &UpdateState{Status: "pending", FromVersion: "1.0.0", ToVersion: "2.0.0"}); err != nil {
		t.Fatal(err)
	}
	orig := execPathResolver
	execPathResolver = func() (string, error) { return bin, nil }
	t.Cleanup(func() { execPathResolver = orig })
	return dir, func() string {
		data, err := os.ReadFile(bin)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
}

func mustBegin(t *testing.T) *Guard {
	t.Helper()
	g, err := BeginStartup("2.0.0")
	if err != nil || g == nil {
		t.Fatalf("BeginStartup() = %v, %v, want a pending guard", g, err)
	}
	return g
}

func TestCrashLoopingUpdateIsRolledBack(t *testing.T) {
	dir, binary := installUpdate(t)
	for i := 0; i < maxStartupAttempts; i++ {
		mustBegin(t) // the process then dies before connecting
	}
	if binary() != "new" {
		t.Fatal("rolled back before the attempts were used up")
	}
	if _, err := BeginStartup("2.0.0"); !errors.Is(err, ErrRolledBack) {
		t.Fatalf("BeginStartup() error = %v, want ErrRolledBack", err)
	}
	if binary() != "old" || LoadState(dir) != nil {
		t.Fatalf("binary=%q state=%+v, want the old binary and no pending update", binary(), LoadState(dir))
	}
}

func TestUpdateThatNeverConnectsIsRolledBack(t *testing.T) {
	dir, binary := installUpdate(t)
	exited := false
	mustBegin(t).Watch(context.Background(), time.Millisecond, func() { exited = true })
	if !exited || binary() != "old" || LoadState(dir) != nil {
		t.Fatalf("exited=%v binary=%q state=%+v", exited, binary(), LoadState(dir))
	}
}

func TestConfirmedUpdateIsKept(t *testing.T) {
	dir, binary := installUpdate(t)
	g := mustBegin(t)
	g.Confirm()
	g.Confirm() // every reconnect may confirm again
	g.Watch(context.Background(), time.Hour, func() { t.Error("exited after confirmation") })
	if g.rollback() || binary() != "new" || LoadState(dir) != nil {
		t.Fatalf("binary=%q state=%+v, want the confirmed update kept", binary(), LoadState(dir))
	}
	if _, err := os.Stat(filepath.Join(dir, "clank-agent.prev")); !os.IsNotExist(err) {
		t.Fatalf("backup not cleaned up: %v", err)
	}
}

func TestShutdownDoesNotRollBack(t *testing.T) {
	_, binary := installUpdate(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mustBegin(t).Watch(ctx, time.Hour, func() { t.Error("exited on shutdown") })
	if binary() != "new" {
		t.Fatal("shutdown rolled the update back")
	}
}

func TestMissingBackupKeepsAgentRunning(t *testing.T) {
	dir, binary := installUpdate(t)
	if err := os.Remove(filepath.Join(dir, "clank-agent.prev")); err != nil {
		t.Fatal(err)
	}
	mustBegin(t).Watch(context.Background(), time.Millisecond, func() { t.Error("exited with nothing to roll back to") })
	if binary() != "new" {
		t.Fatal("binary changed")
	}
}

func TestUpdateThatNeverReplacedTheBinaryIsDiscarded(t *testing.T) {
	dir, binary := installUpdate(t)
	if g, err := BeginStartup("v1.0.0"); g != nil || err != nil {
		t.Fatalf("BeginStartup() = %v, %v", g, err)
	}
	if binary() != "new" || LoadState(dir) != nil {
		t.Fatal("stale update state was not simply discarded")
	}
}

func TestSaveStateAtomicLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	want := &UpdateState{Status: "pending", FromVersion: "1.0.0", ToVersion: "2.0.0", Attempts: 1}
	if err := SaveState(dir, want); err != nil {
		t.Fatalf("SaveState failed: %v", err)
	}
	got := LoadState(dir)
	if got == nil || *got != *want {
		t.Fatalf("LoadState = %+v, want %+v", got, want)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != stateFile {
		t.Fatalf("unexpected files in state dir: %v", entries)
	}
}
