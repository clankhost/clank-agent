package doctor

import (
	"errors"
	"strings"
	"testing"

	"github.com/clankhost/clank-agent/internal/docker"
)

func TestEvaluateTraefikStatus(t *testing.T) {
	tests := []struct {
		name       string
		status     *docker.TraefikStatus
		err        error
		wantStatus Severity
		wantSubstr string
		wantFix    bool
	}{
		{
			name:       "inspect error",
			status:     nil,
			err:        errors.New("socket permission denied"),
			wantStatus: Error,
			wantSubstr: "cannot inspect clank-traefik",
			wantFix:    true,
		},
		{
			name:       "missing container",
			status:     &docker.TraefikStatus{},
			wantStatus: Error,
			wantSubstr: "not found",
			wantFix:    true,
		},
		{
			name: "stopped container",
			status: &docker.TraefikStatus{
				ContainerID: "traefik-123",
				Running:     false,
			},
			wantStatus: Error,
			wantSubstr: "not running",
			wantFix:    true,
		},
		{
			name: "missing ACME flags",
			status: &docker.TraefikStatus{
				ContainerID:      "traefik-123",
				Running:          true,
				HasACMEChallenge: false,
				HasACMEStorage:   false,
				HasACMEMount:     true,
			},
			wantStatus: Warn,
			wantSubstr: "ACME resolver flags",
			wantFix:    true,
		},
		{
			name: "missing /acme mount",
			status: &docker.TraefikStatus{
				ContainerID:      "traefik-123",
				Running:          true,
				HasACMEChallenge: true,
				HasACMEStorage:   true,
				HasACMEMount:     false,
			},
			wantStatus: Warn,
			wantSubstr: "/acme volume mount",
			wantFix:    true,
		},
		{
			name: "missing both ACME flags and mount",
			status: &docker.TraefikStatus{
				ContainerID:      "traefik-123",
				Running:          true,
				HasACMEChallenge: false,
				HasACMEStorage:   false,
				HasACMEMount:     false,
			},
			wantStatus: Warn,
			wantSubstr: "ACME resolver flags and /acme volume mount",
			wantFix:    true,
		},
		{
			name: "healthy",
			status: &docker.TraefikStatus{
				ContainerID:      "traefik-123",
				Running:          true,
				HasACMEChallenge: true,
				HasACMEStorage:   true,
				HasACMEMount:     true,
			},
			wantStatus: OK,
			wantSubstr: "Let's Encrypt ACME",
			wantFix:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := EvaluateTraefikStatus(tc.status, tc.err)
			if res.Status != tc.wantStatus {
				t.Fatalf("Status = %v, want %v (message=%q)", res.Status, tc.wantStatus, res.Message)
			}
			if !strings.Contains(res.Message, tc.wantSubstr) {
				t.Fatalf("Message = %q, want substring %q", res.Message, tc.wantSubstr)
			}
			if tc.wantFix && res.Fix == "" {
				t.Fatalf("expected non-empty actionable Fix for status %v", res.Status)
			}
			if !tc.wantFix && res.Fix != "" {
				t.Fatalf("expected empty Fix for OK status, got %q", res.Fix)
			}
		})
	}
}
