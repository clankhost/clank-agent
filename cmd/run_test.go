package cmd

import (
	"testing"

	"github.com/clankhost/clank-agent/internal/selfupdate"
)

func TestRunCountsUpdateAttemptBeforeLoadingConfig(t *testing.T) {
	dir := selfupdate.BinDir() // next to the test binary, in go's temp dir
	if err := selfupdate.SaveState(dir, &selfupdate.UpdateState{Status: "pending", FromVersion: "0.0.1", ToVersion: "0.0.2"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { selfupdate.ClearState(dir) })
	orig := cfgFile
	cfgFile = t.TempDir() // no config: startup fails right after
	t.Cleanup(func() { cfgFile = orig })

	if err := runAgent(runCmd, nil); err == nil {
		t.Fatal("expected startup to fail without a config")
	}
	if state := selfupdate.LoadState(dir); state == nil || state.Attempts != 1 {
		t.Fatalf("state = %+v, want the failed start counted", state)
	}
}
