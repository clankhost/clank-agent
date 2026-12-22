package docker

import (
	"context"
	"fmt"
	"log"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
)

const (
	traefikContainerName = "clank-traefik"
	traefikImage         = "traefik:v3.6"
	servicesNetwork      = "clank-services"
	traefikACMEVolume    = "clank-acme"
	traefikACMEMount     = "/acme"
	traefikACMEChallenge = "--certificatesresolvers.letsencrypt.acme.httpchallenge.entrypoint=web"
	traefikACMEStorage   = "--certificatesresolvers.letsencrypt.acme.storage=/acme/acme.json"
)

// TraefikStatus describes the observed runtime configuration of clank-traefik.
type TraefikStatus struct {
	ContainerID      string
	Running          bool
	HasACMEChallenge bool
	HasACMEStorage   bool
	HasACMEMount     bool
	Networks         []string
}

// HasACMEConfig reports whether clank-traefik is running with both Let's Encrypt
// ACME resolver flags and the /acme volume mount.
func (s TraefikStatus) HasACMEConfig() bool {
	return s.Running && s.HasACMEChallenge && s.HasACMEStorage && s.HasACMEMount
}

func traefikContainerConfig(publicIP string) (*container.Config, *container.HostConfig, *network.NetworkingConfig) {
	config := &container.Config{
		Image: traefikImage,
		Cmd: []string{
			"--providers.docker=true",
			"--providers.docker.exposedByDefault=false",
			"--providers.docker.network=" + servicesNetwork,
			"--entrypoints.web.address=:80",
			"--entrypoints.websecure.address=:443",
			traefikACMEChallenge,
			traefikACMEStorage,
		},
		Labels: map[string]string{
			"clank.traefik":      "true",
			"clank.traefik.acme": "true",
			"clank.managed":      "true",
		},
		ExposedPorts: nat.PortSet{
			"80/tcp":  {},
			"443/tcp": {},
		},
	}

	hostConfig := &container.HostConfig{
		PortBindings: traefikPortBindings(publicIP),
		Mounts: []mount.Mount{
			{
				Type:     mount.TypeBind,
				Source:   "/var/run/docker.sock",
				Target:   "/var/run/docker.sock",
				ReadOnly: true,
			},
			{
				Type:   mount.TypeVolume,
				Source: traefikACMEVolume,
				Target: traefikACMEMount,
			},
		},
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
	}

	networkConfig := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			servicesNetwork: {},
		},
	}

	return config, hostConfig, networkConfig
}

// InspectTraefikConfig inspects the clank-traefik container (found by exact name
// first, falling back to label clank.traefik=true) and reports its running state,
// ACME resolver flags, and /acme mount presence.
func (m *Manager) InspectTraefikConfig(ctx context.Context) (*TraefikStatus, error) {
	id, _, err := m.FindContainerByName(ctx, traefikContainerName)
	if err != nil {
		return nil, fmt.Errorf("checking for traefik by name: %w", err)
	}
	if id == "" {
		id, _, err = m.FindContainerByLabel(ctx, "clank.traefik", "true")
		if err != nil {
			return nil, fmt.Errorf("checking for traefik by label: %w", err)
		}
	}
	if id == "" {
		return &TraefikStatus{}, nil
	}

	inspect, err := m.cli.ContainerInspect(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("inspecting traefik container %s: %w", id, err)
	}

	status := &TraefikStatus{
		ContainerID: inspect.ID,
		Running:     inspect.State != nil && inspect.State.Running,
	}
	if inspect.Config != nil {
		for _, arg := range inspect.Config.Cmd {
			if arg == traefikACMEChallenge {
				status.HasACMEChallenge = true
			}
			if arg == traefikACMEStorage {
				status.HasACMEStorage = true
			}
		}
	}
	for _, mp := range inspect.Mounts {
		if mp.Destination == traefikACMEMount {
			status.HasACMEMount = true
			break
		}
	}
	if inspect.NetworkSettings != nil {
		for netName := range inspect.NetworkSettings.Networks {
			status.Networks = append(status.Networks, netName)
		}
	}

	return status, nil
}

// EnsureTraefik ensures a Traefik container is running on the agent host with
// Let's Encrypt ACME support and the clank-acme:/acme volume mount.
// If an existing clank-traefik is missing ACME flags, the /acme mount, or is not
// running, it automatically reconfigures it while preserving attached networks.
// publicIP binds Traefik to a specific IP (avoids conflicts with Tailscale on 0.0.0.0).
// Pass "" to bind to all interfaces (default behavior).
func (m *Manager) EnsureTraefik(ctx context.Context, publicIP string) error {
	return m.ReconfigureTraefikACME(ctx, publicIP)
}

// ReconfigureTraefikACME starts Traefik with Let's Encrypt ACME support, replacing
// an existing container that lacks it. A correctly configured Traefik is left
// alone. Preserves all attached project networks.
//
// Everything that can fail without touching the running proxy (inspection, image
// pull, network) happens first: any error there leaves the old container serving.
func (m *Manager) ReconfigureTraefikACME(ctx context.Context, publicIP string) error {
	m.traefikMu.Lock()
	defer m.traefikMu.Unlock()

	// Checked under the lock: a concurrent caller may have just fixed it.
	status, err := m.InspectTraefikConfig(ctx)
	if err != nil {
		return fmt.Errorf("checking for traefik: %w", err)
	}
	if status.HasACMEConfig() {
		log.Println("Traefik already running with ACME")
		return nil
	}

	log.Println("Preparing Traefik with ACME (Let's Encrypt)...")
	if err := m.pullOrUseLocal(ctx, traefikImage); err != nil {
		return fmt.Errorf("pulling traefik image: %w", err)
	}
	if err := m.EnsureNetwork(ctx, servicesNetwork); err != nil {
		return fmt.Errorf("ensuring services network: %w", err)
	}

	swapCtx, cancel := swapContext(ctx)
	defer cancel()

	if status.ContainerID != "" {
		log.Printf("Replacing Traefik (%s): missing ACME configuration or not running (running=%v challenge=%v storage=%v mount=%v)",
			status.ContainerID[:min(12, len(status.ContainerID))],
			status.Running, status.HasACMEChallenge, status.HasACMEStorage, status.HasACMEMount)
		if err := m.StopAndRemove(swapCtx, status.ContainerID); err != nil {
			// It may already be stopped; an outdated proxy beats none.
			_ = m.cli.ContainerStart(swapCtx, status.ContainerID, container.StartOptions{})
			return fmt.Errorf("stopping traefik: %w", err)
		}
	}

	config, hostConfig, networkConfig := traefikContainerConfig(publicIP)

	resp, err := m.cli.ContainerCreate(swapCtx, config, hostConfig, networkConfig, nil, traefikContainerName)
	if err != nil {
		return fmt.Errorf("creating traefik container: %w", err)
	}

	if err := m.cli.ContainerStart(swapCtx, resp.ID, container.StartOptions{}); err != nil {
		_ = m.cli.ContainerRemove(swapCtx, resp.ID, container.RemoveOptions{Force: true})
		return fmt.Errorf("starting traefik container: %w", err)
	}

	// Verify port bindings took effect (Docker can silently skip bindings on conflict)
	inspect, inspErr := m.cli.ContainerInspect(swapCtx, resp.ID)
	if inspErr == nil && inspect.NetworkSettings != nil {
		bound := 0
		for _, bindings := range inspect.NetworkSettings.Ports {
			bound += len(bindings)
		}
		if bound == 0 {
			log.Printf("Warning: Traefik started but has no port bindings — another process may hold ports 80/443")
		} else {
			log.Printf("Traefik port bindings OK (%d bindings)", bound)
		}
	}

	log.Printf("Traefik with ACME started (container %s)", resp.ID[:min(12, len(resp.ID))])

	// Reconnect to project networks the old Traefik was on (e.g. clank-project-*)
	for _, netName := range status.Networks {
		if netName == servicesNetwork {
			continue
		}
		if err := m.ConnectToNetworkIfNeeded(swapCtx, resp.ID, netName); err != nil {
			log.Printf("Warning: failed to reconnect Traefik to network %s: %v", netName, err)
		} else {
			log.Printf("Reconnected Traefik to network %s", netName)
		}
	}

	return nil
}

// traefikPortBindings builds port bindings for Traefik.
// When bindIP is set (e.g. Tailscale conflict), we dual-bind: LAN IP (for
// external NAT traffic) + 127.0.0.1 (for Tailscale Serve and local health checks).
// When bindIP is "", we bind to 0.0.0.0 which already includes localhost.
func traefikPortBindings(bindIP string) nat.PortMap {
	if bindIP == "" {
		return nat.PortMap{
			"80/tcp":  {{HostIP: "", HostPort: "80"}},
			"443/tcp": {{HostIP: "", HostPort: "443"}},
		}
	}
	return nat.PortMap{
		"80/tcp": {
			{HostIP: bindIP, HostPort: "80"},
			{HostIP: "127.0.0.1", HostPort: "80"},
		},
		"443/tcp": {
			{HostIP: bindIP, HostPort: "443"},
			{HostIP: "127.0.0.1", HostPort: "443"},
		},
	}
}

// HasACME reports whether the running Traefik instance has both ACME resolver
// flags and the /acme volume mount configured. An error means the state is
// unknown, which callers must not treat as "needs reconfiguring".
func (m *Manager) HasACME(ctx context.Context) (bool, error) {
	status, err := m.InspectTraefikConfig(ctx)
	if err != nil {
		return false, err
	}
	return status.HasACMEConfig(), nil
}
