package deploy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
)

func TestTraefikNamespace(t *testing.T) {
	tests := []struct {
		name           string
		projectNetwork string
		serviceSlug    string
		serviceID      string
		want           string
	}{
		{
			name:           "project network prefix",
			projectNetwork: "clank-project-lines-terminal",
			serviceSlug:    "site",
			serviceID:      "svc-1234567890",
			want:           "clank-lines-terminal-site",
		},
		{
			name:           "service id fallback when no clank-project prefix",
			projectNetwork: "clank-services",
			serviceSlug:    "site",
			serviceID:      "svc-1234567890",
			want:           "clank-site-svc-1234",
		},
		{
			name:           "empty project suffix falls back to service id",
			projectNetwork: "clank-project-",
			serviceSlug:    "site",
			serviceID:      "abcdef123456",
			want:           "clank-site-abcdef12",
		},
		{
			name:           "legacy fallback when neither provided",
			projectNetwork: "",
			serviceSlug:    "site",
			serviceID:      "",
			want:           "clank-site",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := traefikNamespace(tc.projectNetwork, tc.serviceSlug, tc.serviceID); got != tc.want {
				t.Fatalf("traefikNamespace(%q, %q, %q) = %q, want %q",
					tc.projectNetwork, tc.serviceSlug, tc.serviceID, got, tc.want)
			}
		})
	}
}

func TestTwoProjectsSameSlugHaveDistinctNamesAndTraefikLabelsAndIsolatedSweeps(t *testing.T) {
	ip, port, srv := startHealthTestServer(t)

	fake := &fakeDeployDocker{
		containers:     map[string]docker.ContainerRef{},
		labels:         map[string]map[string]string{},
		newContainerID: "lines-site-00001",
		containerIP:    ip,
	}

	d := &Deployer{
		docker:              fake,
		traefikEndpoint:     srv.URL,
		traefikReadyTimeout: time.Second,
		traefikPollInterval: 10 * time.Millisecond,
		crashCheckDelay:     -1,
		cutoverDelay:        -1,
	}

	// Deploy project 1: lines-terminal / site
	_, err := d.Deploy(context.Background(), DeployOpts{
		DeploymentID:   "dep-lines-1111",
		ServiceSlug:    "site",
		ImageTag:       "clank-site:lines",
		Port:           port,
		ProjectNetwork: "clank-project-lines-terminal",
		Env: map[string]string{
			"__CLANK_SERVICE_ID": "svc-lines-site",
		},
		Endpoints: []EndpointInfo{
			{EndpointID: "ep-lines", Provider: "public_direct", Hostname: "lines.example.com", TLSMode: "lets_encrypt_http01"},
		},
		HealthConfig: HealthConfig{Path: "/health", Retries: 1, TimeoutSeconds: 2},
	}, func(status, message, containerID, containerName string) {})
	if err != nil {
		t.Fatalf("deploy lines-terminal failed: %v", err)
	}

	// Deploy project 2: chord-site / site
	fake.newContainerID = "chord-site-00001"
	_, err = d.Deploy(context.Background(), DeployOpts{
		DeploymentID:   "dep-chord-2222",
		ServiceSlug:    "site",
		ImageTag:       "clank-site:chord",
		Port:           port,
		ProjectNetwork: "clank-project-chord-site",
		Env: map[string]string{
			"__CLANK_SERVICE_ID": "svc-chord-site",
		},
		Endpoints: []EndpointInfo{
			{EndpointID: "ep-chord", Provider: "public_direct", Hostname: "chord.example.com", TLSMode: "lets_encrypt_http01"},
		},
		HealthConfig: HealthConfig{Path: "/health", Retries: 1, TimeoutSeconds: 2},
	}, func(status, message, containerID, containerName string) {})
	if err != nil {
		t.Fatalf("deploy chord-site failed: %v", err)
	}

	if len(fake.runOpts) != 2 {
		t.Fatalf("expected 2 containers started, got %d", len(fake.runOpts))
	}

	linesOpts := fake.runOpts[0]
	chordOpts := fake.runOpts[1]

	// Distinct container names
	if linesOpts.Name != "clank-lines-terminal-site-dep-line" {
		t.Fatalf("lines container name = %q, want clank-lines-terminal-site-dep-line", linesOpts.Name)
	}
	if chordOpts.Name != "clank-chord-site-site-dep-chor" {
		t.Fatalf("chord container name = %q, want clank-chord-site-site-dep-chor", chordOpts.Name)
	}

	// Intra-project DNS alias stays unchanged ("site")
	if linesOpts.NetworkAlias != "site" || chordOpts.NetworkAlias != "site" {
		t.Fatalf("expected NetworkAlias=site for both, got %q and %q", linesOpts.NetworkAlias, chordOpts.NetworkAlias)
	}

	// Distinct Traefik service, legacy router/middleware, and endpoint router/middleware names
	assertLabel(t, linesOpts.Labels, "traefik.http.services.clank-lines-terminal-site.loadbalancer.server.port", linesOpts.Labels["traefik.http.services.clank-lines-terminal-site.loadbalancer.server.port"])
	assertLabel(t, linesOpts.Labels, "traefik.http.routers.clank-lines-terminal-site-ep0-secure.service", "clank-lines-terminal-site")
	assertLabel(t, linesOpts.Labels, "traefik.http.routers.clank-lines-terminal-site-ep0-http.middlewares", "clank-lines-terminal-site-ep0-redirect")
	assertLabel(t, linesOpts.Labels, "traefik.http.routers.clank-lines-terminal-site-https-redir.middlewares", "clank-lines-terminal-site-to-http")

	assertLabel(t, chordOpts.Labels, "traefik.http.services.clank-chord-site-site.loadbalancer.server.port", chordOpts.Labels["traefik.http.services.clank-chord-site-site.loadbalancer.server.port"])
	assertLabel(t, chordOpts.Labels, "traefik.http.routers.clank-chord-site-site-ep0-secure.service", "clank-chord-site-site")
	assertLabel(t, chordOpts.Labels, "traefik.http.routers.clank-chord-site-site-ep0-http.middlewares", "clank-chord-site-site-ep0-redirect")
	assertLabel(t, chordOpts.Labels, "traefik.http.routers.clank-chord-site-site-https-redir.middlewares", "clank-chord-site-site-to-http")

	// Deploying chord-site must NOT have stopped lines-terminal's container
	if len(fake.stoppedIDs) != 0 {
		t.Fatalf("deploying chord-site should not stop lines-terminal container, stopped: %v", fake.stoppedIDs)
	}
	if _, ok := fake.containers["lines-site-00001"]; !ok {
		t.Fatal("lines-site-00001 must still be running")
	}
	if _, ok := fake.containers["chord-site-00001"]; !ok {
		t.Fatal("chord-site-00001 must still be running")
	}
}

// orderingDocker records the exact chronological sequence of StopAndRemove,
// ConnectToNetworkIfNeeded, ReconfigureTraefikACME, and Traefik HTTP probe events.
type orderingDocker struct {
	*fakeDeployDocker
	mu               sync.Mutex
	events           []string
	traefikID        string
	hasACME          bool
	connectedNets    []string
	reconfigureCount int
}

func (o *orderingDocker) FindTraefikContainer(ctx context.Context) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.traefikID
}

func (o *orderingDocker) HasACME(ctx context.Context) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.hasACME, nil
}

func (o *orderingDocker) ReconfigureTraefikACME(ctx context.Context, bindIPs []string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.reconfigureCount++
	o.hasACME = true
	o.traefikID = "traefik-reconfigured-id"
	o.events = append(o.events, "reconfigure_acme")
	return nil
}

func (o *orderingDocker) ConnectToNetworkIfNeeded(ctx context.Context, containerID, networkName string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.connectedNets = append(o.connectedNets, containerID+":"+networkName)
	o.events = append(o.events, "connect_traefik:"+containerID+":"+networkName)
	return nil
}

func (o *orderingDocker) StopAndRemove(ctx context.Context, containerID string) error {
	o.mu.Lock()
	o.events = append(o.events, "stop:"+containerID)
	o.mu.Unlock()
	return o.fakeDeployDocker.StopAndRemove(ctx, containerID)
}

func TestDeploySweepsOldContainerAndConnectsTraefikBeforeWaitForTraefikReady(t *testing.T) {
	ip, port, _ := startHealthTestServer(t)

	ord := &orderingDocker{
		fakeDeployDocker: &fakeDeployDocker{
			containers: map[string]docker.ContainerRef{
				"old-site-0000001": {ID: "old-site-0000001", Name: "clank-myproj-site-old", State: "running"},
			},
			labels: map[string]map[string]string{
				"old-site-0000001": {
					"clank.service_slug":    "site",
					"clank.service_id":      "svc-site-1",
					"clank.project_network": "clank-project-myproj",
				},
			},
			newContainerID: "new-site-0000002",
			containerIP:    ip,
		},
		traefikID: "traefik-initial-id",
		hasACME:   false, // trigger ACME reconciliation on public_direct endpoint
	}

	traefikSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ord.mu.Lock()
		ord.events = append(ord.events, "traefik_probe:"+r.Host)
		ord.mu.Unlock()
		w.WriteHeader(http.StatusMovedPermanently)
	}))
	t.Cleanup(traefikSrv.Close)

	d := &Deployer{
		docker:              ord,
		traefikEndpoint:     traefikSrv.URL,
		traefikReadyTimeout: time.Second,
		traefikPollInterval: 10 * time.Millisecond,
		crashCheckDelay:     -1,
		cutoverDelay:        -1,
	}

	_, err := d.Deploy(context.Background(), DeployOpts{
		DeploymentID:   "dep-redeploy-1",
		ServiceSlug:    "site",
		ImageTag:       "clank-site:v2",
		Port:           port,
		ProjectNetwork: "clank-project-myproj",
		Env: map[string]string{
			"__CLANK_SERVICE_ID": "svc-site-1",
		},
		Endpoints: []EndpointInfo{
			{EndpointID: "ep1", Provider: "public_direct", Hostname: "new-domain.example.com", TLSMode: "lets_encrypt_http01"},
		},
		HealthConfig: HealthConfig{
			Path:           "/health",
			Retries:        1,
			TimeoutSeconds: 2,
		},
	}, func(status, message, containerID, containerName string) {})
	if err != nil {
		t.Fatalf("Deploy failed: %v", err)
	}

	ord.mu.Lock()
	events := append([]string{}, ord.events...)
	ord.mu.Unlock()

	stopIdx := -1
	reconfIdx := -1
	connectAfterReconfIdx := -1
	probeIdx := -1
	for i, ev := range events {
		switch {
		case ev == "stop:old-site-0000001" && stopIdx == -1:
			stopIdx = i
		case ev == "reconfigure_acme" && reconfIdx == -1:
			reconfIdx = i
		case ev == "connect_traefik:traefik-reconfigured-id:clank-project-myproj":
			connectAfterReconfIdx = i
		case strings.HasPrefix(ev, "traefik_probe:") && probeIdx == -1:
			probeIdx = i
		}
	}

	if stopIdx == -1 {
		t.Fatalf("expected old container to be swept, events: %v", events)
	}
	if probeIdx == -1 {
		t.Fatalf("expected traefik probe to run, events: %v", events)
	}
	if stopIdx > probeIdx {
		t.Fatalf("old container MUST be swept BEFORE waitForTraefikReady; events: %v", events)
	}
	if reconfIdx == -1 || reconfIdx > probeIdx {
		t.Fatalf("expected ACME reconciliation BEFORE waitForTraefikReady; events: %v", events)
	}
	if connectAfterReconfIdx == -1 || connectAfterReconfIdx < reconfIdx || connectAfterReconfIdx > probeIdx {
		t.Fatalf("expected fresh traefik container to be connected to project network AFTER ACME reconfig and BEFORE waitForTraefikReady; events: %v", events)
	}
}

func TestReconnectFastPathConnectsTraefikBeforeReady(t *testing.T) {
	ip, port, _ := startHealthTestServer(t)

	existingName := "clank-alpha-web-dep-fast"
	ord := &orderingDocker{
		fakeDeployDocker: &fakeDeployDocker{
			containers: map[string]docker.ContainerRef{
				"existing-fast-01": {ID: "existing-fast-01", Name: existingName, State: "running"},
			},
			labels: map[string]map[string]string{
				"existing-fast-01": {
					"clank.service_slug":    "web",
					"clank.project_network": "clank-project-alpha",
				},
			},
			containerIP: ip,
		},
		traefikID: "traefik-live-id",
		hasACME:   true,
	}

	traefikSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ord.mu.Lock()
		ord.events = append(ord.events, "traefik_probe:"+r.Host)
		ord.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(traefikSrv.Close)

	d := &Deployer{
		docker:              ord,
		traefikEndpoint:     traefikSrv.URL,
		traefikReadyTimeout: time.Second,
		traefikPollInterval: 10 * time.Millisecond,
		crashCheckDelay:     -1,
		cutoverDelay:        -1,
	}

	_, err := d.Deploy(context.Background(), DeployOpts{
		DeploymentID:   "dep-fast1234",
		ServiceSlug:    "web",
		ImageTag:       "clank-web:v1",
		Port:           port,
		ProjectNetwork: "clank-project-alpha",
		Endpoints: []EndpointInfo{
			{EndpointID: "ep1", Provider: "public_tunnel_cloudflare", Hostname: "web.example.com"},
		},
		HealthConfig: HealthConfig{Path: "/health"},
	}, func(status, message, containerID, containerName string) {})
	if err != nil {
		t.Fatalf("Deploy fast path failed: %v", err)
	}

	ord.mu.Lock()
	events := append([]string{}, ord.events...)
	ord.mu.Unlock()

	connectIdx := -1
	probeIdx := -1
	for i, ev := range events {
		if ev == "connect_traefik:traefik-live-id:clank-project-alpha" && connectIdx == -1 {
			connectIdx = i
		}
		if strings.HasPrefix(ev, "traefik_probe:") && probeIdx == -1 {
			probeIdx = i
		}
	}
	if connectIdx == -1 || probeIdx == -1 || connectIdx > probeIdx {
		t.Fatalf("expected reconnect fast path to connect traefik BEFORE waitForTraefikReady, events: %v", events)
	}
}
