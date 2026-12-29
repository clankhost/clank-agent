package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
)

func TestRunContainerRestartPolicy(t *testing.T) {
	cases := []struct {
		name string
		opts RunOpts
		want container.RestartPolicyMode
	}{
		{"services default to unless-stopped", RunOpts{Image: "app", Name: "svc"}, container.RestartPolicyUnlessStopped},
		{"one-shot helpers can disable restarts", RunOpts{Image: "app", Name: "helper", RestartPolicy: container.RestartPolicyDisabled}, container.RestartPolicyDisabled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got container.RestartPolicyMode
			mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/images/") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"Id":"sha256:img","Config":{}}`))
					return
				}
				if strings.HasSuffix(r.URL.Path, "/containers/create") {
					var body struct{ HostConfig container.HostConfig }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decoding create request: %v", err)
					}
					got = body.HostConfig.RestartPolicy.Name
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"Id":"cid"}`))
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			if _, err := mgr.RunContainer(context.Background(), tc.opts); err != nil {
				t.Fatalf("RunContainer() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("restart policy = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestContainerOutputOmitsTimestamps(t *testing.T) {
	var timestamps []string
	mgr := newTestDockerManager(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		timestamps = append(timestamps, r.URL.Query().Get("timestamps"))
	}))

	output, err := mgr.ContainerOutput(context.Background(), "cid")
	if err != nil {
		t.Fatalf("ContainerOutput() error = %v", err)
	}
	_ = output.Close()
	logs, err := mgr.ContainerLogs(context.Background(), "cid", false, "all", time.Time{})
	if err != nil {
		t.Fatalf("ContainerLogs() error = %v", err)
	}
	_ = logs.Close()

	// The log collector parses timestamps, so ContainerLogs must keep them.
	if len(timestamps) != 2 || timestamps[0] != "" || timestamps[1] != "1" {
		t.Fatalf("timestamps params = %q, want [\"\" \"1\"]", timestamps)
	}
}

// Docker before v25 allows several networks with one name, and then refuses to use any of them.
func TestEnsureNetworkCreatesItOnce(t *testing.T) {
	var mu sync.Mutex
	created := 0
	mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost:
			created++
			_, _ = w.Write([]byte(`{"Id":"net"}`))
		case created == 0:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"network app not found"}`))
		default:
			_, _ = w.Write([]byte(`{"Name":"app","Id":"net"}`))
		}
	}))
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := mgr.EnsureNetwork(context.Background(), "app"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if created != 1 {
		t.Errorf("created %d networks, want 1", created)
	}
}
