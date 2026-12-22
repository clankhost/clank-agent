package deploy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
)

// strictDocker fails removals on a dead context like the real client does, and
// can declare image volumes.
type strictDocker struct {
	*fakeReplicaDocker
	imageVolumes []string
	volumes      map[string]bool
	volumeErr    error
}

func (s *strictDocker) StopAndRemove(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.fakeReplicaDocker.StopAndRemove(ctx, id)
}

func (s *strictDocker) FindAllContainersByLabel(ctx context.Context, key, value string) ([]docker.ContainerRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.fakeReplicaDocker.FindAllContainersByLabel(ctx, key, value)
}

func (s *strictDocker) InspectImage(context.Context, string) (*docker.ImageMeta, error) {
	return &docker.ImageMeta{Volumes: s.imageVolumes}, nil
}

func (s *strictDocker) VolumeExists(_ context.Context, name string) (bool, error) {
	return s.volumes[name], s.volumeErr
}

func (s *strictDocker) names() []string {
	var names []string
	for _, c := range s.containers {
		names = append(names, c.Name)
	}
	slices.Sort(names)
	return names
}

// newStrictDocker returns a host running the given containers of service "api"
// in project alpha.
func newStrictDocker(ip string, names ...string) *strictDocker {
	s := &strictDocker{fakeReplicaDocker: &fakeReplicaDocker{
		containers: map[string]docker.ContainerRef{}, labels: map[string]map[string]string{}, defaultIP: ip,
	}}
	for _, name := range names {
		id := "id-of-" + name + "-000000"
		s.containers[id] = docker.ContainerRef{ID: id, Name: name, State: "running"}
		s.labels[id] = map[string]string{"clank.service_slug": "api", "clank.service_id": "svc-a", "clank.project_network": "clank-project-alpha"}
	}
	return s
}

func deployAPI(ctx context.Context, dc DockerClient, port int, replicas string, hc HealthConfig) ([]string, error) {
	d := &Deployer{docker: dc, traefikReadyTimeout: time.Second, crashCheckDelay: -1, cutoverDelay: -1}
	var statuses []string
	_, err := d.Deploy(ctx, DeployOpts{
		DeploymentID: "dep-1234", ServiceSlug: "api", ImageTag: "clank-api:v2", Port: port,
		ProjectNetwork: "clank-project-alpha", HealthConfig: hc,
		Env: map[string]string{"__CLANK_SERVICE_ID": "svc-a", "__CLANK_REPLICAS": replicas},
	}, func(status, _, _, _ string) { statuses = append(statuses, status) })
	return statuses, err
}

// startUnhealthyServer serves 500s and calls onRequest for each health check.
func startUnhealthyServer(t *testing.T, onRequest func()) (string, int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			onRequest()
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

func TestExpiredDeployRemovesItsUnverifiedContainers(t *testing.T) {
	for _, replicas := range []string{"1", "3"} {
		t.Run(replicas+" replicas", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ip, port := startUnhealthyServer(t, cancel)
			fake := newStrictDocker(ip, "clank-api-old")

			_, err := deployAPI(ctx, fake, port, replicas, HealthConfig{Path: "/health", Retries: 5, IntervalSeconds: 60})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Deploy() error = %v, want context.Canceled", err)
			}
			if got := fake.names(); !slices.Equal(got, []string{"clank-api-old"}) {
				t.Fatalf("containers after rollback = %v, want only the old one", got)
			}
		})
	}
}

func TestExpiredRecreateKeepsTheOnlyContainer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ip, port := startUnhealthyServer(t, cancel)
	fake := newStrictDocker(ip, "clank-api-old")
	fake.imageVolumes = []string{"/data"}
	if _, err := deployAPI(ctx, fake, port, "1", HealthConfig{Path: "/health", Retries: 5, IntervalSeconds: 60}); err == nil {
		t.Fatal("Deploy() succeeded")
	}
	if got := fake.names(); !slices.Equal(got, []string{"clank-alpha-api-dep-1234"}) {
		t.Fatalf("containers = %v, want the new one left running", got)
	}
}

func TestResumedDeployIsVerifiedAndSweepsOldVersion(t *testing.T) {
	const resumed = "clank-alpha-api-dep-1234"
	t.Run("unhealthy", func(t *testing.T) {
		ip, port := startUnhealthyServer(t, func() {})
		fake := newStrictDocker(ip, "clank-api-old", resumed)
		statuses, err := deployAPI(context.Background(), fake, port, "1", HealthConfig{Path: "/health", Retries: 1})
		if err == nil || slices.Contains(statuses, "active") {
			t.Fatalf("err=%v statuses=%v, want a failed deploy", err, statuses)
		}
		if got := fake.names(); !slices.Equal(got, []string{"clank-api-old"}) {
			t.Fatalf("containers = %v, want only the old one", got)
		}
	})
	t.Run("healthy", func(t *testing.T) {
		ip, port, _ := startHealthTestServer(t)
		fake := newStrictDocker(ip, "clank-api-old", resumed)
		statuses, err := deployAPI(context.Background(), fake, port, "1", HealthConfig{Path: "/health", Retries: 1})
		if err != nil || !slices.Contains(statuses, "active") {
			t.Fatalf("err=%v statuses=%v", err, statuses)
		}
		if got := fake.names(); !slices.Equal(got, []string{resumed}) || len(fake.runOpts) != 0 {
			t.Fatalf("containers = %v, started %d, want the existing container reused", got, len(fake.runOpts))
		}
	})
}

func TestImageVolumesPreventSharedAccess(t *testing.T) {
	ip, port, _ := startHealthTestServer(t)

	fake := newStrictDocker(ip, "clank-api-old")
	fake.imageVolumes = []string{"/var/data"}
	if _, err := deployAPI(context.Background(), fake, port, "1", HealthConfig{Path: "/health", Retries: 1}); err != nil {
		t.Fatal(err)
	}
	if len(fake.stoppedBeforeRun) != 1 {
		t.Error("old container was still running when the new one mounted its volume")
	}
	if got := fake.runOpts[0].Volumes[0].Name; got != "clank-alpha-api-vol-var-data" {
		t.Errorf("volume = %q, want a project-scoped name", got)
	}

	fake = newStrictDocker(ip, "clank-api-old")
	fake.imageVolumes = []string{"/var/data"}
	if _, err := deployAPI(context.Background(), fake, port, "2", HealthConfig{}); err == nil || !strings.Contains(err.Error(), "/var/data") {
		t.Errorf("multi-replica deploy with a volume: err = %v", err)
	}
	if len(fake.runOpts) != 0 || len(fake.stoppedIDs) != 0 {
		t.Error("the rejected deploy touched containers")
	}
}

func TestAutoVolumeName(t *testing.T) {
	const scoped, legacy = "clank-alpha-api-vol-data", "clank-api-vol-data"
	container := func(service, volume string) docker.ContainerRef {
		return docker.ContainerRef{
			Labels:  map[string]string{"clank.service_id": service},
			Volumes: []docker.VolumeMount{{Name: volume, MountPath: "/data"}},
		}
	}
	for _, tc := range []struct {
		name       string
		containers []docker.ContainerRef
		volumes    []string
		want       string
	}{
		{"new service", nil, nil, scoped},
		{"own container uses the legacy volume", []docker.ContainerRef{container("svc-a", legacy)}, []string{legacy, scoped}, legacy},
		{"own container uses the scoped volume", []docker.ContainerRef{container("svc-a", scoped)}, []string{legacy, scoped}, scoped},
		{"another project uses the legacy volume", []docker.ContainerRef{container("svc-b", legacy)}, []string{legacy}, scoped},
		{"own container is gone, legacy data left", nil, []string{legacy}, legacy},
		{"own container is gone, both exist", nil, []string{legacy, scoped}, scoped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &strictDocker{volumes: map[string]bool{}}
			for _, v := range tc.volumes {
				fake.volumes[v] = true
			}
			got, err := (&Deployer{docker: fake}).autoVolumeName(context.Background(), tc.containers, "clank-alpha-api", "svc-a",
				DeployOpts{ServiceSlug: "api", ProjectNetwork: "clank-project-alpha"}, "/data")
			if err != nil || got != tc.want {
				t.Fatalf("autoVolumeName() = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
	// Guessing here could start a database on an empty volume.
	fake := &strictDocker{volumeErr: errors.New("docker busy")}
	if _, err := (&Deployer{docker: fake}).autoVolumeName(context.Background(), nil, "clank-alpha-api", "svc-a", DeployOpts{ServiceSlug: "api"}, "/data"); err == nil {
		t.Fatal("volume lookup error was ignored")
	}
}
