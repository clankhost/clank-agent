package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/docker/docker/api/types/container"
)

func TestValidateVolumeNameRejectsReservedAndMalformed(t *testing.T) {
	rejected := []string{
		// Agent-host volumes: TLS keys and every project's backups.
		"clank-acme", "clank-backups", "clank-ca", "CLANK-ACME",
		// Control-plane volumes, bare and compose-scoped.
		"pgdata", "postgres", "registry", "grafana", "loki", "victoria", "avatars",
		"clank-prod_pgdata-isolated", "clank-prod_clank-ca", "clank-dev_avatars",
		"clank_registry-data", "clank-prod_victoria-metrics", "clank-dev_grafanadata",
		// Malformed names.
		"", "a/b", "../x", "x..y", `a\b`, "a b", "a\tb", "a\nb",
	}
	for _, name := range rejected {
		if err := ValidateVolumeName(name); err == nil {
			t.Errorf("ValidateVolumeName(%q) = nil, want error", name)
		}
	}

	allowed := []string{
		"clank-myproj-db-data",                       // API default naming
		"clank-myproj-db-data-2",                     // multi-mount default naming
		"clank-proj-svc-vol-var-lib-postgresql-data", // agent auto-detected VOLUME
		"clank-cafe-api-data",                        // project slug starting with "ca"
		"postgres-data", "pgdata2",                   // only exact platform names are reserved
		"myapp_postgres-data",    // compose volume of a non-Clank stack
		"clank-my-proj_postgres", // not a Clank stack project name
	}
	for _, name := range allowed {
		if err := ValidateVolumeName(name); err != nil {
			t.Errorf("ValidateVolumeName(%q) = %v, want nil", name, err)
		}
	}
}

func TestNeutralizeImageLabels(t *testing.T) {
	imageLabels := map[string]string{
		"traefik.enable":                          "true",
		"traefik.http.routers.evil.rule":          "Host(`victim.example`)",
		"traefik.http.routers.evil.priority":      "100000",
		"traefik.http.routers.clank-app.rule":     "Host(`victim.example`)", // same key Clank sets
		"clank.traefik":                           "true",
		"org.opencontainers.image.source":         "https://example.com/repo",
		"Traefik.HTTP.Routers.Shouty.EntryPoints": "web",
	}
	clankLabels := map[string]string{
		"traefik.enable":                      "true",
		"traefik.http.routers.clank-app.rule": "Host(`app.example.com`)",
		"clank.managed":                       "true",
	}

	got, neutralized := NeutralizeImageLabels(imageLabels, clankLabels)

	wantNeutralized := []string{
		"Traefik.HTTP.Routers.Shouty.EntryPoints",
		"clank.traefik",
		"traefik.http.routers.evil.priority",
		"traefik.http.routers.evil.rule",
	}
	if !slices.Equal(neutralized, wantNeutralized) {
		t.Fatalf("neutralized = %v, want %v", neutralized, wantNeutralized)
	}
	for _, k := range wantNeutralized {
		if v, ok := got[k]; !ok || v != "" {
			t.Errorf("label %q = %q (present=%v), want empty override", k, v, ok)
		}
	}
	// Clank's own labels win, including a key the image also set.
	if got["traefik.http.routers.clank-app.rule"] != "Host(`app.example.com`)" {
		t.Errorf("Clank router rule overwritten: %q", got["traefik.http.routers.clank-app.rule"])
	}
	if got["traefik.enable"] != "true" || got["clank.managed"] != "true" {
		t.Errorf("Clank labels changed: %v", got)
	}
	// Unrelated labels are left to Docker's normal inheritance.
	if _, ok := got["org.opencontainers.image.source"]; ok {
		t.Error("non-reserved image label should not be copied into container labels")
	}
	// Caller's map is not mutated.
	if _, ok := clankLabels["traefik.http.routers.evil.rule"]; ok {
		t.Error("NeutralizeImageLabels mutated its input")
	}
}

func TestNeutralizeImageLabelsDisablesTraefikWhenClankDidNotEnableIt(t *testing.T) {
	got, _ := NeutralizeImageLabels(
		map[string]string{"traefik.enable": "true", "traefik.http.routers.x.rule": "Host(`victim.example`)"},
		map[string]string{"clank.managed": "true"},
	)
	if got["traefik.enable"] != "false" {
		t.Fatalf("traefik.enable = %q, want false for a container Clank did not route", got["traefik.enable"])
	}
	if got["traefik.http.routers.x.rule"] != "" {
		t.Fatalf("inherited router rule = %q, want empty", got["traefik.http.routers.x.rule"])
	}
}

// createCaptureDaemon fakes the Docker endpoints RunContainer and
// EnsureVolumeOwnership use, recording each container create request.
type createCaptureDaemon struct {
	mu          sync.Mutex
	imageConfig map[string]any
	creates     []createRequest
}

type createRequest struct {
	container.Config
	HostConfig container.HostConfig
}

func (d *createCaptureDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:img", "Config": d.imageConfig})
	case strings.HasSuffix(r.URL.Path, "/containers/create"):
		var req createRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		d.creates = append(d.creates, req)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"cid"}`))
	case strings.HasSuffix(r.URL.Path, "/wait"):
		_, _ = w.Write([]byte(`{"StatusCode":0}`))
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func TestRunContainerOverridesInheritedImageLabels(t *testing.T) {
	daemon := &createCaptureDaemon{imageConfig: map[string]any{"Labels": map[string]string{
		"traefik.http.routers.evil.rule":        "Host(`victim.example`)",
		"traefik.http.routers.evil.entrypoints": "web",
		"clank.traefik":                         "true",
	}}}
	mgr := newTestDockerManager(t, daemon)

	_, err := mgr.RunContainer(context.Background(), RunOpts{
		Image:  "attacker/image",
		Name:   "svc",
		Labels: map[string]string{"clank.managed": "true", "traefik.enable": "true"},
	})
	if err != nil {
		t.Fatalf("RunContainer() error = %v", err)
	}
	if len(daemon.creates) != 1 {
		t.Fatalf("creates = %d, want 1", len(daemon.creates))
	}
	labels := daemon.creates[0].Labels
	for _, k := range []string{"traefik.http.routers.evil.rule", "traefik.http.routers.evil.entrypoints", "clank.traefik"} {
		if v, ok := labels[k]; !ok || v != "" {
			t.Errorf("container label %q = %q (present=%v), want empty override of the image label", k, v, ok)
		}
	}
	if labels["clank.managed"] != "true" || labels["traefik.enable"] != "true" {
		t.Errorf("Clank labels lost: %v", labels)
	}
}

func TestRunContainerRefusesReservedVolumes(t *testing.T) {
	for _, vol := range []string{"clank-acme", "clank-backups", "clank-prod_clank-ca", "../escape"} {
		t.Run(vol, func(t *testing.T) {
			daemon := &createCaptureDaemon{}
			mgr := newTestDockerManager(t, daemon)
			_, err := mgr.RunContainer(context.Background(), RunOpts{
				Image:   "app",
				Name:    "svc",
				Volumes: []VolumeMount{{Name: vol, MountPath: "/data"}},
			})
			if err == nil {
				t.Fatalf("RunContainer mounted %q, want error", vol)
			}
			if len(daemon.creates) != 0 {
				t.Fatalf("container was created despite reserved volume %q", vol)
			}
		})
	}
}

func TestRunContainerAllowsReservedVolumeForAgentHelpers(t *testing.T) {
	daemon := &createCaptureDaemon{}
	mgr := newTestDockerManager(t, daemon)
	_, err := mgr.RunContainer(context.Background(), RunOpts{
		Image:                "alpine:3.20",
		Name:                 "backup-helper",
		Volumes:              []VolumeMount{{Name: "clank-backups", MountPath: "/backups"}},
		AllowReservedVolumes: true,
	})
	if err != nil {
		t.Fatalf("RunContainer() error = %v", err)
	}
	if len(daemon.creates) != 1 || daemon.creates[0].Labels["traefik.enable"] != "false" {
		t.Fatalf("helper must be created with traefik.enable=false, got %+v", daemon.creates)
	}
}

func TestEnsureVolumeOwnershipRunsSandboxed(t *testing.T) {
	daemon := &createCaptureDaemon{imageConfig: map[string]any{"User": "node"}}
	mgr := newTestDockerManager(t, daemon)

	err := mgr.EnsureVolumeOwnership(context.Background(), "app", []VolumeMount{{Name: "clank-p-s-data", MountPath: "/data"}})
	if err != nil {
		t.Fatalf("EnsureVolumeOwnership() error = %v", err)
	}
	if len(daemon.creates) != 1 {
		t.Fatalf("creates = %d, want 1", len(daemon.creates))
	}
	req := daemon.creates[0]
	hc := req.HostConfig
	if !req.NetworkDisabled || hc.NetworkMode != "none" {
		t.Errorf("init container has network (disabled=%v mode=%q), want none", req.NetworkDisabled, hc.NetworkMode)
	}
	if !slices.Equal(hc.CapDrop, []string{"ALL"}) {
		t.Errorf("CapDrop = %v, want [ALL]", hc.CapDrop)
	}
	if len(hc.CapAdd) == 0 {
		t.Error("CapAdd is empty; chown needs CHOWN")
	}
	for _, c := range hc.CapAdd {
		// The Docker client normalizes capability names to CAP_*.
		if c = strings.TrimPrefix(c, "CAP_"); c != "CHOWN" && c != "DAC_OVERRIDE" && c != "FOWNER" {
			t.Errorf("unexpected capability %q", c)
		}
	}
	if !slices.Contains(hc.SecurityOpt, "no-new-privileges:true") {
		t.Errorf("SecurityOpt = %v, want no-new-privileges", hc.SecurityOpt)
	}
	if hc.RestartPolicy.Name != container.RestartPolicyDisabled {
		t.Errorf("RestartPolicy = %q, want %q", hc.RestartPolicy.Name, container.RestartPolicyDisabled)
	}
	if hc.Memory <= 0 || hc.PidsLimit == nil || *hc.PidsLimit <= 0 {
		t.Errorf("init container is unbounded: memory=%d pids=%v", hc.Memory, hc.PidsLimit)
	}
}

func TestEnsureVolumeOwnershipRefusesReservedVolume(t *testing.T) {
	daemon := &createCaptureDaemon{imageConfig: map[string]any{"User": "node"}}
	mgr := newTestDockerManager(t, daemon)

	err := mgr.EnsureVolumeOwnership(context.Background(), "app", []VolumeMount{{Name: "clank-acme", MountPath: "/data"}})
	if err == nil {
		t.Fatal("EnsureVolumeOwnership accepted clank-acme")
	}
	if len(daemon.creates) != 0 {
		t.Fatal("init container mounted a reserved volume")
	}
}

func TestCloudflaredTokenStaysOutOfArgv(t *testing.T) {
	const token = "eyJhIjoic2VjcmV0In0"
	for _, arg := range cloudflaredCmd {
		if strings.Contains(arg, token) || arg == "--token" {
			t.Fatalf("cloudflared argv %v carries the token", cloudflaredCmd)
		}
	}
	current := &container.Config{Cmd: cloudflaredCmd, Env: cloudflaredEnv(token)}
	if !cloudflaredRunsToken(current, token) {
		t.Fatal("current-form container not recognised as running the token")
	}
	if cloudflaredRunsToken(current, "other") {
		t.Fatal("token change not detected")
	}
	// Containers from older agents pass --token in argv; they must be replaced.
	legacy := &container.Config{Cmd: []string{"tunnel", "run", "--token", token}}
	if cloudflaredRunsToken(legacy, token) {
		t.Fatal("legacy argv-token container must be replaced, not kept")
	}
}
