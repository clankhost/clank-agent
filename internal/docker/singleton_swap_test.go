package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// singletonDaemon fakes a Docker daemon with one running container ("old") and
// records the calls that matter for replacing it.
type singletonDaemon struct {
	mu          sync.Mutex
	calls       []string
	cmd         []string // command of the running container
	env         []string // environment of the running container
	imageID     string   // image of the running container
	localImage  string   // image ID available locally before the pull, if any
	pulledImage string   // image ID after a successful pull; empty = registry down
	inspectFail bool
	onStop      func()
	createdCfg  map[string]any // last JSON body sent to /containers/create
}

func (d *singletonDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	fail := func(code int) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"message":"simulated failure"}`))
	}
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/containers/json"):
		_, _ = w.Write([]byte(`[{"Id":"old","Names":["/old"],"State":"running"}]`))
	case strings.HasSuffix(path, "/containers/old/json"):
		if d.inspectFail {
			fail(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": "old", "Image": d.imageID, "State": map[string]any{"Running": true},
			"Config": map[string]any{"Cmd": d.cmd, "Env": d.env},
		})
	case strings.HasSuffix(path, "/images/create"):
		d.calls = append(d.calls, "pull")
		if d.pulledImage == "" {
			fail(http.StatusInternalServerError)
			return
		}
		d.localImage = d.pulledImage
		_, _ = w.Write([]byte(`{"status":"done"}`))
	case strings.Contains(path, "/images/"):
		if d.localImage == "" {
			fail(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"Id":"` + d.localImage + `"}`))
	case r.Method == http.MethodGet && strings.Contains(path, "/networks/"):
		w.WriteHeader(http.StatusNotFound)
	case strings.HasSuffix(path, "/networks/create"):
		_, _ = w.Write([]byte(`{"Id":"net"}`))
	case strings.HasSuffix(path, "/containers/old/stop"):
		d.calls = append(d.calls, "stop")
		if d.onStop != nil {
			d.onStop()
		}
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(path, "/containers/create"):
		d.calls = append(d.calls, "create")
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			d.createdCfg = body
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"new"}`))
	case strings.HasSuffix(path, "/containers/new/start"):
		d.calls = append(d.calls, "start")
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

var swapped = []string{"pull", "stop", "create", "start"}

func TestReconfigureTraefikNeverStrandsTheHost(t *testing.T) {
	for _, tc := range []struct {
		name    string
		daemon  *singletonDaemon
		want    []string
		wantErr bool
	}{
		{"pulls before stopping", &singletonDaemon{pulledImage: "v2"}, swapped, false},
		{"registry down, no local image", &singletonDaemon{}, []string{"pull"}, true},
		{"registry down, local image", &singletonDaemon{localImage: "v1"}, swapped, false},
		{"inspect error", &singletonDaemon{pulledImage: "v2", inspectFail: true}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := newTestDockerManager(t, tc.daemon)
			err := mgr.ReconfigureTraefikACME(context.Background(), nil)
			if (err != nil) != tc.wantErr || !slices.Equal(tc.daemon.calls, tc.want) {
				t.Fatalf("err=%v calls=%v, want error=%v calls=%v", err, tc.daemon.calls, tc.wantErr, tc.want)
			}
		})
	}
}

func TestReconfigureTraefikFinishesSwapWhenStreamIsRecycled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	daemon := &singletonDaemon{pulledImage: "v2", onStop: cancel}
	if err := newTestDockerManager(t, daemon).ReconfigureTraefikACME(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(daemon.calls, swapped) {
		t.Fatalf("calls = %v, want %v", daemon.calls, swapped)
	}
}

func TestHasACMEReportsInspectError(t *testing.T) {
	if _, err := newTestDockerManager(t, &singletonDaemon{inspectFail: true}).HasACME(context.Background()); err == nil {
		t.Fatal("a failed inspect must not look like missing ACME configuration")
	}
}

func TestEnsureCloudflaredKeepsWorkingTunnel(t *testing.T) {
	for _, tc := range []struct {
		name, runningToken string
		pulled             string
		want               []string
		wantErr            bool
	}{
		{"same token and image", "tok", "v1", []string{"pull"}, false},
		{"same token, registry down", "tok", "", []string{"pull"}, false},
		{"same token, newer image", "tok", "v2", swapped, false},
		{"new token", "old-tok", "v1", swapped, false},
		{"new token, registry down", "old-tok", "", []string{"pull"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			daemon := &singletonDaemon{cmd: cloudflaredCmd, env: cloudflaredEnv(tc.runningToken), imageID: "v1", pulledImage: tc.pulled}
			err := newTestDockerManager(t, daemon).EnsureCloudflared(context.Background(), "tok")
			if (err != nil) != tc.wantErr || !slices.Equal(daemon.calls, tc.want) {
				t.Fatalf("err=%v calls=%v, want error=%v calls=%v", err, daemon.calls, tc.wantErr, tc.want)
			}
		})
	}
}

func TestCloudflaredNamedEnsureAndRemoveAreSynchronized(t *testing.T) {
	var inFlight atomic.Int32
	var maxConcurrent atomic.Int32
	daemon := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)

		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[{"Id":"cf-1","Names":["/clank-cftunnel-abc"],"State":"running"}]`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})

	mgr := newTestDockerManager(t, daemon)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = mgr.EnsureCloudflaredNamed(context.Background(), "clank-cftunnel-abc", "tok")
		}()
		go func() {
			defer wg.Done()
			_ = mgr.RemoveCloudflaredNamed(context.Background(), "clank-cftunnel-abc")
		}()
	}
	wg.Wait()

	if maxConcurrent.Load() > 1 {
		t.Fatalf("concurrent cloudflared named ops overlapped (max=%d), want 1", maxConcurrent.Load())
	}
}

func TestCloudflaredImageIsPinned(t *testing.T) {
	if strings.HasSuffix(cloudflaredImage, ":latest") || !strings.Contains(cloudflaredImage, ":") {
		t.Fatalf("cloudflaredImage = %q, must be pinned to a specific version tag", cloudflaredImage)
	}
}

func TestEnsureCloudflaredNamedDetectsTokenAndArgvDrift(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cmd         []string
		env         []string
		pulled      string
		inspectFail bool
		want        []string
		wantErr     bool
	}{
		{"same token and image", cloudflaredCmd, cloudflaredEnv("tok"), "v1", false, []string{"pull"}, false},
		{"same token, registry down", cloudflaredCmd, cloudflaredEnv("tok"), "", false, []string{"pull"}, false},
		{"same token, newer image", cloudflaredCmd, cloudflaredEnv("tok"), "v2", false, swapped, false},
		{"token changed", cloudflaredCmd, cloudflaredEnv("old-tok"), "v1", false, swapped, false},
		{"legacy --token argv", []string{"tunnel", "--no-autoupdate", "run", "--token", "tok"}, nil, "v1", false, swapped, false},
		{"token changed, registry down", cloudflaredCmd, cloudflaredEnv("old-tok"), "", false, []string{"pull"}, true},
		{"inspect error", cloudflaredCmd, cloudflaredEnv("tok"), "v1", true, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			daemon := &singletonDaemon{
				cmd:         tc.cmd,
				env:         tc.env,
				imageID:     "v1",
				pulledImage: tc.pulled,
				inspectFail: tc.inspectFail,
			}
			err := newTestDockerManager(t, daemon).EnsureCloudflaredNamed(context.Background(), "clank-cftunnel-abc", "tok")
			if (err != nil) != tc.wantErr || !slices.Equal(daemon.calls, tc.want) {
				t.Fatalf("err=%v calls=%v, want error=%v calls=%v", err, daemon.calls, tc.wantErr, tc.want)
			}
			if slices.Equal(tc.want, swapped) {
				hc, ok := daemon.createdCfg["Healthcheck"].(map[string]any)
				if !ok || hc == nil {
					t.Fatalf("expected Healthcheck in created container config, got %#v", daemon.createdCfg["Healthcheck"])
				}
				testCmd, _ := hc["Test"].([]any)
				if len(testCmd) < 2 || testCmd[0] != "CMD" || testCmd[1] != "cloudflared" {
					t.Fatalf("unexpected Healthcheck.Test = %#v", testCmd)
				}
			}
		})
	}
}

func TestEnsureCloudflaredSetsHealthcheck(t *testing.T) {
	daemon := &singletonDaemon{
		cmd:         cloudflaredCmd,
		env:         cloudflaredEnv("old-tok"),
		imageID:     "v1",
		pulledImage: "v1",
	}
	if err := newTestDockerManager(t, daemon).EnsureCloudflared(context.Background(), "tok"); err != nil {
		t.Fatalf("EnsureCloudflared: %v", err)
	}
	hc, ok := daemon.createdCfg["Healthcheck"].(map[string]any)
	if !ok || hc == nil {
		t.Fatalf("expected Healthcheck in created container config, got %#v", daemon.createdCfg["Healthcheck"])
	}
	testCmd, _ := hc["Test"].([]any)
	if len(testCmd) < 2 || testCmd[0] != "CMD" || testCmd[1] != "cloudflared" {
		t.Fatalf("unexpected Healthcheck.Test = %#v", testCmd)
	}
}
