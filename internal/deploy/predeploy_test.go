package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"

	"github.com/clankhost/clank-agent/internal/docker"
)

// preDeployDocker gives every container its own ID and lets a test decide how
// the pre-deploy container ends.
type preDeployDocker struct {
	*fakeReplicaDocker
	run     []docker.RunOpts
	exit    int64
	hang    bool
	waitErr error
	onWait  func()
}

func (p *preDeployDocker) RunContainer(ctx context.Context, opts docker.RunOpts) (string, error) {
	for _, c := range p.containers {
		if c.Name == opts.Name {
			return "", errors.New("name is already in use")
		}
	}
	p.run = append(p.run, opts)
	return p.fakeReplicaDocker.RunContainer(ctx, opts)
}

func (p *preDeployDocker) StopAndRemove(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.fakeReplicaDocker.StopAndRemove(ctx, id)
}

func (p *preDeployDocker) WaitContainer(ctx context.Context, _ string) (int64, error) {
	if p.onWait != nil {
		p.onWait()
	}
	if p.hang {
		<-ctx.Done()
		return -1, ctx.Err()
	}
	return p.exit, p.waitErr
}

func (p *preDeployDocker) FollowOutput(_ context.Context, _ string, onLine func(string)) error {
	onLine("migrating")
	return nil
}

func TestPreDeployCommand(t *testing.T) {
	ip, port, srv := startHealthTestServer(t)
	const (
		old = "clank-api-old00000"
		pre = "clank-alpha-api-predeploy-dep12345"
	)

	for _, tc := range []struct {
		name     string
		replicas string
		leftover bool // a pre-deploy container of an earlier attempt exists
		recreate bool // the service has a volume
		setup    func(*preDeployDocker, context.CancelFunc)
		wantRuns int // containers started, the pre-deploy one included
		wantErr  string
	}{
		{name: "success", wantRuns: 2},
		{name: "once for all replicas", replicas: "3", wantRuns: 4},
		{
			name: "failure", wantRuns: 1, wantErr: "failed with exit code 3",
			setup: func(p *preDeployDocker, _ context.CancelFunc) { p.exit = 3 },
		},
		{
			name: "timeout", wantRuns: 1, wantErr: "timed out after 50ms",
			setup: func(p *preDeployDocker, _ context.CancelFunc) { p.hang = true },
		},
		{
			name: "service removed", wantRuns: 1, wantErr: context.Canceled.Error(),
			setup: func(p *preDeployDocker, cancel context.CancelFunc) { p.hang, p.onWait = true, cancel },
		},
		{
			name: "Docker error", wantRuns: 1, wantErr: "daemon gone",
			setup: func(p *preDeployDocker, _ context.CancelFunc) { p.waitErr = errors.New("daemon gone") },
		},
		{name: "left over from an earlier attempt", leftover: true, wantRuns: 2},
		{name: "recreate", recreate: true, wantRuns: 2},
		{
			name: "failed recreate", recreate: true, wantRuns: 1, wantErr: "failed with exit code 3",
			setup: func(p *preDeployDocker, _ context.CancelFunc) { p.exit = 3 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fake := &preDeployDocker{fakeReplicaDocker: newStrictDocker(ip, old).fakeReplicaDocker}
			if tc.leftover {
				fake.containers["leftover"] = docker.ContainerRef{ID: "leftover", Name: pre, State: "running"}
			}
			var volumes []docker.VolumeMount
			if tc.recreate {
				volumes = []docker.VolumeMount{{Name: "clank-api-data", MountPath: "/data"}}
			}
			if tc.setup != nil {
				tc.setup(fake, cancel)
			}
			d := &Deployer{docker: fake, traefikEndpoint: srv.URL, traefikReadyTimeout: time.Second,
				traefikPollInterval: 10 * time.Millisecond, crashCheckDelay: -1, cutoverDelay: -1}
			env := map[string]string{"DATABASE_URL": "db"}
			if tc.replicas != "" {
				env["__CLANK_REPLICAS"] = tc.replicas
			}
			var logs []string
			_, err := d.Deploy(ctx, DeployOpts{
				DeploymentID: "dep12345", ServiceSlug: "api", ImageTag: "clank-api:new", Port: port, Env: env,
				HealthConfig:     HealthConfig{Path: "/health", Retries: 1, TimeoutSeconds: 2},
				ProjectNetwork: "clank-project-alpha", Volumes: volumes, CPULimit: 0.5, MemoryLimitMB: 256,
				PreDeployCommand: "migrate up", PreDeployTimeout: 50 * time.Millisecond,
				OnLog: func(line string) { logs = append(logs, line) },
			}, func(string, string, string, string) {})

			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("Deploy() error = %v, want %q", err, tc.wantErr)
			}
			if len(fake.run) != tc.wantRuns {
				t.Fatalf("started %d containers, want %d", len(fake.run), tc.wantRuns)
			}
			got := fake.run[0]
			if got.Name != pre || !slices.Equal(got.Command, []string{"/bin/sh", "-c", "migrate up"}) ||
				!slices.Equal(got.Entrypoint, []string{""}) || got.RestartPolicy != container.RestartPolicyDisabled ||
				got.Env["DATABASE_URL"] != "db" || got.Image != "clank-api:new" ||
				got.Network != "clank-project-alpha" || !slices.Equal(got.Volumes, volumes) ||
				got.CPULimit != 0.5 || got.MemoryLimitMB != 256 {
				t.Errorf("pre-deploy container = %+v", got)
			}
			for _, label := range []string{"clank.managed", "clank.service_slug", "traefik.enable"} {
				if _, ok := got.Labels[label]; ok {
					t.Errorf("pre-deploy container has label %s", label)
				}
			}
			if !slices.Contains(logs, "migrating") {
				t.Errorf("command output missing from logs: %v", logs)
			}

			var names []string
			for _, c := range fake.containers {
				names = append(names, c.Name)
			}
			if slices.Contains(names, pre) {
				t.Error("pre-deploy container was not removed")
			}
			if slices.Contains(names, old) != (tc.wantErr != "") {
				t.Errorf("containers afterwards = %v", names)
			}
		})
	}
}

func TestPreDeployCommandIsNotRepeatedForAStartedDeployment(t *testing.T) {
	ref := func(names ...string) (out []docker.ContainerRef) {
		for _, n := range names {
			out = append(out, docker.ContainerRef{Name: n})
		}
		return out
	}
	for _, tc := range []struct {
		containers []docker.ContainerRef
		want       bool
	}{
		{ref("clank-api-new00000"), true},
		{ref("clank-api-old00000", "clank-api-new00000-r1"), true},
		{ref("clank-api-old00000", "clank-api-old00000-r0"), false},
		{nil, false},
	} {
		if got := alreadyDeployed(tc.containers, "clank-api-new00000"); got != tc.want {
			t.Errorf("alreadyDeployed(%v) = %v, want %v", tc.containers, got, tc.want)
		}
	}
}
