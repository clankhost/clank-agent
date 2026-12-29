package cmd

import (
	"testing"

	"github.com/clankhost/clank-agent/internal/agent"
)

func TestEnrollingAgainKeepsLocalSettings(t *testing.T) {
	dir := t.TempDir()
	keepLocalSettings(&agent.Config{ServerID: "a"}, dir) // first enrollment: nothing saved yet

	old := &agent.Config{ServerID: "a", GRPCEndpoint: "g", AuthToken: "revoked", TunnelToken: "t", TunnelID: "i", MaxConcurrentBuilds: 4}
	if err := agent.SaveConfig(dir, old); err != nil {
		t.Fatal(err)
	}
	same := &agent.Config{ServerID: "a", AuthToken: "new"}
	keepLocalSettings(same, dir)
	if same.TunnelToken != "t" || same.TunnelID != "i" || same.MaxConcurrentBuilds != 4 || same.AuthToken != "new" {
		t.Errorf("same server: %+v", same)
	}
	other := &agent.Config{ServerID: "b"}
	keepLocalSettings(other, dir)
	if other.TunnelToken != "" || other.MaxConcurrentBuilds != 0 {
		t.Errorf("another server got the old settings: %+v", other)
	}
}
