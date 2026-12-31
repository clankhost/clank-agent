package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestTraefikContainerConfig_IncludesACMEAndMount(t *testing.T) {
	cfg, hostCfg, netCfg := traefikContainerConfig(mustPortBindings(t, nil))

	if !slices.Contains(cfg.Cmd, traefikACMEChallenge) {
		t.Fatalf("expected Cmd to contain %q, got %v", traefikACMEChallenge, cfg.Cmd)
	}
	if !slices.Contains(cfg.Cmd, traefikACMEStorage) {
		t.Fatalf("expected Cmd to contain %q, got %v", traefikACMEStorage, cfg.Cmd)
	}
	if !slices.Contains(cfg.Env, traefikACMEWaitEnv) {
		t.Fatalf("expected Env to contain %q, got %v", traefikACMEWaitEnv, cfg.Env)
	}
	if cfg.Labels["clank.traefik"] != "true" || cfg.Labels["clank.traefik.acme"] != "true" || cfg.Labels["clank.managed"] != "true" {
		t.Fatalf("unexpected traefik labels: %+v", cfg.Labels)
	}

	foundACMEMount := false
	for _, m := range hostCfg.Mounts {
		if m.Source == "clank-acme" && m.Target == "/acme" {
			foundACMEMount = true
			break
		}
	}
	if !foundACMEMount {
		t.Fatalf("expected clank-acme:/acme mount, got %+v", hostCfg.Mounts)
	}

	if _, ok := netCfg.EndpointsConfig[servicesNetwork]; !ok {
		t.Fatalf("expected %s in EndpointsConfig, got %+v", servicesNetwork, netCfg.EndpointsConfig)
	}
}

func TestEnsureTraefik_FreshBootstrapCreatesWithACMEAndMount(t *testing.T) {
	var mu sync.Mutex
	var createdCmd []string
	var createdLabels map[string]string
	var createdMounts []struct {
		Type   string `json:"Type"`
		Source string `json:"Source"`
		Target string `json:"Target"`
	}
	started := false

	mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/networks/create"):
			_, _ = w.Write([]byte(`{"Id":"net-services"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			_, _ = w.Write([]byte(`{"status":"Pull complete"}` + "\n"))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			var body struct {
				Cmd        []string          `json:"Cmd"`
				Labels     map[string]string `json:"Labels"`
				HostConfig struct {
					Mounts []struct {
						Type   string `json:"Type"`
						Source string `json:"Source"`
						Target string `json:"Target"`
					} `json:"Mounts"`
				} `json:"HostConfig"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create body: %v", err)
			}
			mu.Lock()
			createdCmd = body.Cmd
			createdLabels = body.Labels
			createdMounts = body.HostConfig.Mounts
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"traefik-new-1234567890"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/traefik-new-1234567890/start"):
			mu.Lock()
			started = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/traefik-new-1234567890/json"):
			_, _ = w.Write([]byte(`{"Id":"traefik-new-1234567890","State":{"Running":true},"NetworkSettings":{"Ports":{"80/tcp":[{"HostPort":"80"}]}}}`))
		default:
			http.NotFound(w, r)
		}
	}))

	if err := mgr.EnsureTraefik(context.Background(), nil); err != nil {
		t.Fatalf("EnsureTraefik failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !started {
		t.Fatal("expected traefik container to be started")
	}
	if !slices.Contains(createdCmd, traefikACMEChallenge) {
		t.Fatalf("missing ACME challenge arg in %v", createdCmd)
	}
	if !slices.Contains(createdCmd, traefikACMEStorage) {
		t.Fatalf("missing ACME storage arg in %v", createdCmd)
	}
	if createdLabels["clank.traefik.acme"] != "true" {
		t.Fatalf("expected clank.traefik.acme=true label, got %+v", createdLabels)
	}
	hasMount := false
	for _, m := range createdMounts {
		if m.Source == "clank-acme" && m.Target == "/acme" {
			hasMount = true
		}
	}
	if !hasMount {
		t.Fatalf("expected clank-acme:/acme mount, got %+v", createdMounts)
	}
}

func TestEnsureTraefik_AutoReconcilesMissingACMEAndPreservesNetworks(t *testing.T) {
	var mu sync.Mutex
	removedOld := false
	reconnectedNets := []string{}
	createdWithACME := false

	mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[{"Id":"traefik-old-1111111111","Names":["/clank-traefik"],"State":"running","Labels":{"clank.traefik":"true"}}]`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/traefik-old-1111111111/json"):
			// Missing ACME flags and /acme mount, but attached to a project network
			_, _ = w.Write([]byte(`{
				"Id":"traefik-old-1111111111",
				"State":{"Running":true},
				"Config":{"Cmd":["--providers.docker=true","--entrypoints.web.address=:80"]},
				"Mounts":[{"Destination":"/var/run/docker.sock"}],
				"NetworkSettings":{"Networks":{"clank-services":{},"clank-project-alpha":{}}}
			}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/traefik-old-1111111111/stop"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/traefik-old-1111111111"):
			mu.Lock()
			removedOld = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/networks/create"):
			_, _ = w.Write([]byte(`{"Id":"net-services"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			_, _ = w.Write([]byte(`{"status":"Pull complete"}` + "\n"))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			var body struct {
				Cmd []string `json:"Cmd"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createdWithACME = slices.Contains(body.Cmd, traefikACMEChallenge) && slices.Contains(body.Cmd, traefikACMEStorage)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"traefik-new-2222222222"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/traefik-new-2222222222/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/traefik-new-2222222222/json"):
			_, _ = w.Write([]byte(`{"Id":"traefik-new-2222222222","State":{"Running":true},"NetworkSettings":{"Networks":{"clank-services":{}},"Ports":{"80/tcp":[{"HostPort":"80"}]}}}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/networks/") && strings.HasSuffix(r.URL.Path, "/connect"):
			parts := strings.Split(r.URL.Path, "/")
			netName := parts[len(parts)-2]
			mu.Lock()
			reconnectedNets = append(reconnectedNets, netName)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))

	if err := mgr.EnsureTraefik(context.Background(), nil); err != nil {
		t.Fatalf("EnsureTraefik reconcile failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !removedOld {
		t.Fatal("expected old traefik without ACME to be removed")
	}
	if !createdWithACME {
		t.Fatal("expected recreated traefik to include ACME flags")
	}
	if !slices.Contains(reconnectedNets, "clank-project-alpha") {
		t.Fatalf("expected clank-project-alpha to be reconnected, got %v", reconnectedNets)
	}
}

func TestHasACME_VerifiesFlagsAndMount(t *testing.T) {
	tests := []struct {
		name        string
		inspectJSON string
		want        bool
	}{
		{
			name: "healthy with flags and mount",
			inspectJSON: `{
				"Id":"traefik-1",
				"State":{"Running":true},
				"Config":{"Cmd":["--certificatesresolvers.letsencrypt.acme.httpchallenge.entrypoint=web","--certificatesresolvers.letsencrypt.acme.storage=/acme/acme.json"]},
				"Mounts":[{"Destination":"/acme"}]
			}`,
			want: true,
		},
		{
			name: "missing /acme mount",
			inspectJSON: `{
				"Id":"traefik-1",
				"State":{"Running":true},
				"Config":{"Cmd":["--certificatesresolvers.letsencrypt.acme.httpchallenge.entrypoint=web","--certificatesresolvers.letsencrypt.acme.storage=/acme/acme.json"]},
				"Mounts":[{"Destination":"/var/run/docker.sock"}]
			}`,
			want: false,
		},
		{
			name: "missing storage flag",
			inspectJSON: `{
				"Id":"traefik-1",
				"State":{"Running":true},
				"Config":{"Cmd":["--certificatesresolvers.letsencrypt.acme.httpchallenge.entrypoint=web"]},
				"Mounts":[{"Destination":"/acme"}]
			}`,
			want: false,
		},
		{
			name: "stopped container",
			inspectJSON: `{
				"Id":"traefik-1",
				"State":{"Running":false},
				"Config":{"Cmd":["--certificatesresolvers.letsencrypt.acme.httpchallenge.entrypoint=web","--certificatesresolvers.letsencrypt.acme.storage=/acme/acme.json"]},
				"Mounts":[{"Destination":"/acme"}]
			}`,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					_, _ = w.Write([]byte(`[{"Id":"traefik-1","Names":["/clank-traefik"],"State":"running"}]`))
				case strings.HasSuffix(r.URL.Path, "/containers/traefik-1/json"):
					_, _ = w.Write([]byte(tc.inspectJSON))
				default:
					http.NotFound(w, r)
				}
			}))
			if got, err := mgr.HasACME(context.Background()); err != nil || got != tc.want {
				t.Fatalf("HasACME() = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

func TestFindTraefikContainer_NameFirstThenLabelFallback(t *testing.T) {
	var queries []string
	mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			f := r.URL.Query().Get("filters")
			queries = append(queries, f)
			if strings.Contains(f, "^/clank-traefik$") {
				_, _ = w.Write([]byte(`[{"Id":"traefik-by-name","Names":["/clank-traefik"],"State":"running"}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"Id":"traefik-by-label","Names":["/custom-traefik"],"State":"running"}]`))
			return
		}
		http.NotFound(w, r)
	}))

	id := mgr.FindTraefikContainer(context.Background())
	if id != "traefik-by-name" {
		t.Fatalf("expected traefik-by-name, got %q", id)
	}
	if len(queries) != 1 || !strings.Contains(queries[0], "^/clank-traefik$") || !strings.Contains(queries[0], "running") {
		t.Fatalf("expected single running name-filter query, got %v", queries)
	}

	// Now test label fallback when exact name is not found
	queries = nil
	mgrFallback := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			f := r.URL.Query().Get("filters")
			queries = append(queries, f)
			if strings.Contains(f, "^/clank-traefik$") {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write([]byte(`[{"Id":"traefik-by-label","Names":["/custom-traefik"],"State":"running"}]`))
			return
		}
		http.NotFound(w, r)
	}))

	id = mgrFallback.FindTraefikContainer(context.Background())
	if id != "traefik-by-label" {
		t.Fatalf("expected traefik-by-label fallback, got %q", id)
	}
	if len(queries) != 2 || !strings.Contains(queries[1], "clank.traefik=true") {
		t.Fatalf("expected fallback label query, got %v", queries)
	}
}

// Servers set up earlier still run an older Traefik, and the tag this agent
// would install may not be on them.
func TestNudgeTraefik_UsesTheImageTraefikRuns(t *testing.T) {
	var created struct {
		Image  string
		Labels map[string]string
	}
	started, running, removed, helper := false, true, false, ""
	mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			if strings.Contains(r.URL.RawQuery, traefikNudgeName) {
				if helper != "" {
					_, _ = w.Write([]byte(`[{"Id":"nudge-id","Names":["/clank-traefik-nudge"],"State":"` + helper + `"}]`))
				} else {
					_, _ = w.Write([]byte(`[]`))
				}
				return
			}
			_, _ = w.Write([]byte(`[{"Id":"traefik-id-123456","Names":["/clank-traefik"]}]`))
		case strings.HasSuffix(r.URL.Path, "/traefik-id-123456/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "traefik-id-123456", "Image": "sha256:older", "State": map[string]any{"Running": running},
			})
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			_ = json.NewDecoder(r.Body).Decode(&created)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"nudge-id"}`))
		case strings.HasSuffix(r.URL.Path, "/nudge-id/start"):
			started = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/nudge-id"):
			removed = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))

	if err := mgr.NudgeTraefik(context.Background()); err != nil {
		t.Fatal(err)
	}
	if created.Image != "sha256:older" || !started {
		t.Fatalf("image = %q, started = %v, want the running Traefik's image, started", created.Image, started)
	}
	if created.Labels["traefik.enable"] != "true" || created.Labels["clank.managed"] != "" {
		t.Fatalf("labels = %v, want a Traefik route that Clank doesn't count as a service", created.Labels)
	}

	// Starting and stopping would each make Traefik ask, so one call does one.
	started, helper = false, "running"
	if err := mgr.NudgeTraefik(context.Background()); err != nil || !removed || started {
		t.Fatalf("second nudge: err = %v, removed = %v, started = %v, want only a removal", err, removed, started)
	}

	// Removing a stopped one changes no routes, so it takes a new one.
	removed, helper = false, "exited"
	if err := mgr.NudgeTraefik(context.Background()); err != nil || !removed || !started {
		t.Fatalf("stopped helper: err = %v, removed = %v, started = %v, want it replaced", err, removed, started)
	}

	running, started, removed, helper = false, false, false, "running"
	if err := mgr.NudgeTraefik(context.Background()); err == nil || started || removed {
		t.Fatalf("Traefik stopped: err = %v, started = %v, removed = %v, want only an error", err, started, removed)
	}

	if err := mgr.EndTraefikNudge(context.Background()); err != nil || !removed {
		t.Fatalf("EndTraefikNudge: err = %v, removed = %v", err, removed)
	}
	removed, helper = false, ""
	if err := mgr.EndTraefikNudge(context.Background()); err != nil || removed {
		t.Fatalf("EndTraefikNudge with nothing there: err = %v, removed = %v", err, removed)
	}
}
