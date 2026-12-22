package deploy

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
)

// recreateDocker records the order of deploy steps and can fail any of them.
type recreateDocker struct {
	*fakeDeployDocker
	steps  []string
	failOn string
	onStep func(string)
}

func (r *recreateDocker) step(name string) error {
	r.steps = append(r.steps, name)
	if r.onStep != nil {
		r.onStep(name)
	}
	if r.failOn == name {
		return errors.New(name + " failed")
	}
	return nil
}

func (r *recreateDocker) PullImage(context.Context, string, *docker.RegistryAuth, func(string)) error {
	return r.step("pull")
}

func (r *recreateDocker) InspectImage(context.Context, string) (*docker.ImageMeta, error) {
	return &docker.ImageMeta{}, r.step("inspect")
}

func (r *recreateDocker) GetHealthStatus(context.Context, string) string {
	_ = r.step("companion")
	return "healthy"
}

func (r *recreateDocker) EnsureVolumeOwnership(context.Context, string, []docker.VolumeMount) error {
	return r.step("volumes")
}

func (r *recreateDocker) StopAndRemove(ctx context.Context, id string) error {
	_ = r.step("stop")
	return r.fakeDeployDocker.StopAndRemove(ctx, id)
}

func (r *recreateDocker) RunContainer(ctx context.Context, opts docker.RunOpts) (string, error) {
	_ = r.step("run")
	return r.fakeDeployDocker.RunContainer(ctx, opts)
}

func TestRecreateKeepsOldContainerUntilNewOneIsReadyToStart(t *testing.T) {
	ip, port, srv := startHealthTestServer(t)

	for _, tc := range []struct {
		name, failOn, cancelOn string
		wantSteps              []string
	}{
		{"success", "", "", []string{"pull", "inspect", "companion", "volumes", "stop", "run"}},
		{"pull fails", "pull", "", []string{"pull"}},
		{"image missing", "inspect", "", []string{"pull", "inspect"}},
		{"cancelled during preparation", "", "volumes", []string{"pull", "inspect", "companion", "volumes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fake := &recreateDocker{failOn: tc.failOn, fakeDeployDocker: &fakeDeployDocker{
				containers: map[string]docker.ContainerRef{
					"old-db-000000001": {ID: "old-db-000000001", Name: "clank-db-old", State: "running"},
					"cache-0000000001": {ID: "cache-0000000001", Name: "clank-cache", State: "running"},
				},
				labels: map[string]map[string]string{
					"old-db-000000001": {"clank.service_slug": "db"},
					"cache-0000000001": {"clank.service_slug": "cache"},
				},
				newContainerID: "new-db-000000001",
				containerIP:    ip,
			}}
			fake.onStep = func(step string) {
				if step == tc.cancelOn {
					cancel()
				}
			}
			d := &Deployer{docker: fake, traefikEndpoint: srv.URL, traefikReadyTimeout: time.Second,
				traefikPollInterval: 10 * time.Millisecond, crashCheckDelay: -1, cutoverDelay: -1}

			_, err := d.Deploy(ctx, DeployOpts{
				DeploymentID:   "dep-db123456",
				ServiceSlug:    "db",
				ImageTag:       "postgres:17",
				Port:           port,
				CompanionSlugs: []string{"cache"},
				Volumes:        []docker.VolumeMount{{Name: "clank-db-data", MountPath: "/data"}},
				HealthConfig:   HealthConfig{Path: "/health", Retries: 1, TimeoutSeconds: 2},
			}, func(string, string, string, string) {})

			if !slices.Equal(fake.steps, tc.wantSteps) {
				t.Fatalf("steps = %v, want %v", fake.steps, tc.wantSteps)
			}
			success := tc.failOn == "" && tc.cancelOn == ""
			if (err == nil) != success {
				t.Fatalf("Deploy() error = %v, want success = %v", err, success)
			}
			if _, oldRunning := fake.containers["old-db-000000001"]; oldRunning == success {
				t.Fatalf("old container running = %v after success = %v", oldRunning, success)
			}
		})
	}
}

type unknownACMEDocker struct{ orderingDocker }

func (*unknownACMEDocker) HasACME(context.Context) (bool, error) {
	return false, errors.New("docker daemon busy")
}

func TestEnsureTraefikACMEIgnoresInspectErrors(t *testing.T) {
	fake := &unknownACMEDocker{}
	if err := (&Deployer{docker: fake}).EnsureTraefikACME(context.Background()); err == nil {
		t.Error("expected the inspect error to be reported")
	}
	if fake.reconfigureCount != 0 {
		t.Error("Traefik was reconfigured although its state is unknown")
	}
}
