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

	return status, nil
}

// EnsureTraefik ensures a Traefik container is running on the agent host with
// Let's Encrypt ACME support and the clank-acme:/acme volume mount.
// If an existing clank-traefik is missing ACME flags, the /acme mount, or is not
// running, it automatically reconfigures it while preserving attached networks.
// publicIP binds Traefik to a specific IP (avoids conflicts with Tailscale on 0.0.0.0).
// Pass "" to bind to all interfaces (default behavior).
func (m *Manager) EnsureTraefik(ctx context.Context, publicIP string) error {
	status, err := m.InspectTraefikConfig(ctx)
	if err != nil {
		return fmt.Errorf("checking for traefik: %w", err)
	}
	if status.ContainerID != "" {
		if status.HasACMEConfig() {
			log.Println("Traefik already running with ACME")
			return nil
		}
		log.Printf("Existing Traefik (%s) is missing ACME configuration or not running (running=%v challenge=%v storage=%v mount=%v) — reconfiguring...",
			status.ContainerID[:min(12, len(status.ContainerID))],
			status.Running, status.HasACMEChallenge, status.HasACMEStorage, status.HasACMEMount)
		return m.ReconfigureTraefikACME(ctx, publicIP)
	}

	// Ensure the services network exists
	if err := m.EnsureNetwork(ctx, servicesNetwork); err != nil {
		return fmt.Errorf("ensuring services network: %w", err)
	}

	log.Println("Starting Traefik with ACME (Let's Encrypt)...")

	// Pull traefik image
	if err := m.PullImage(ctx, traefikImage, nil, func(msg string) {
		log.Printf("  %s", msg)
	}); err != nil {
		return fmt.Errorf("pulling traefik image: %w", err)
	}

	config, hostConfig, networkConfig := traefikContainerConfig(publicIP)

	resp, err := m.cli.ContainerCreate(ctx, config, hostConfig, networkConfig, nil, traefikContainerName)
	if err != nil {
		return fmt.Errorf("creating traefik container: %w", err)
	}

	if err := m.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		_ = m.cli.ContainerRemove(ctx, resp.ID, container.RemoveOptions{Force: true})
		return fmt.Errorf("starting traefik container: %w", err)
	}

	// Verify port bindings took effect (Docker can silently skip bindings on conflict)
	inspect, inspErr := m.cli.ContainerInspect(ctx, resp.ID)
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
	return nil
}

// ReconfigureTraefikACME stops and recreates Traefik with Let's Encrypt ACME
// support enabled. Preserves all attached project networks.
// Uses HTTP-01 challenge on the existing :80 entrypoint.
func (m *Manager) ReconfigureTraefikACME(ctx context.Context, publicIP string) error {
	// Inspect existing Traefik (by exact name first, then label) to preserve its network memberships
	var extraNetworks []string
	id, _, err := m.FindContainerByName(ctx, traefikContainerName)
	if err != nil {
		return fmt.Errorf("checking for traefik by name: %w", err)
	}
	if id == "" {
		id, _, err = m.FindContainerByLabel(ctx, "clank.traefik", "true")
		if err != nil {
			return fmt.Errorf("checking for traefik: %w", err)
		}
	}
	if id != "" {
		inspect, inspErr := m.cli.ContainerInspect(ctx, id)
		if inspErr == nil && inspect.NetworkSettings != nil {
			for netName := range inspect.NetworkSettings.Networks {
				if netName != servicesNetwork {
					extraNetworks = append(extraNetworks, netName)
				}
			}
		}
		log.Println("Stopping Traefik for ACME reconfiguration...")
		if err := m.StopAndRemove(ctx, id); err != nil {
			return fmt.Errorf("stopping traefik: %w", err)
		}
	}

	if err := m.EnsureNetwork(ctx, servicesNetwork); err != nil {
		return fmt.Errorf("ensuring services network: %w", err)
	}

	log.Println("Starting Traefik with ACME (Let's Encrypt)...")

	if err := m.PullImage(ctx, traefikImage, nil, func(msg string) {
		log.Printf("  %s", msg)
	}); err != nil {
		return fmt.Errorf("pulling traefik image: %w", err)
	}

	config, hostConfig, networkConfig := traefikContainerConfig(publicIP)

	resp, err := m.cli.ContainerCreate(ctx, config, hostConfig, networkConfig, nil, traefikContainerName)
	if err != nil {
		return fmt.Errorf("creating traefik container (ACME): %w", err)
	}

	if err := m.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		_ = m.cli.ContainerRemove(ctx, resp.ID, container.RemoveOptions{Force: true})
		return fmt.Errorf("starting traefik container (ACME): %w", err)
	}

	// Verify port bindings took effect
	inspect, inspErr := m.cli.ContainerInspect(ctx, resp.ID)
	if inspErr == nil && inspect.NetworkSettings != nil {
		bound := 0
		for _, bindings := range inspect.NetworkSettings.Ports {
			bound += len(bindings)
		}
		if bound == 0 {
			log.Printf("Warning: Traefik ACME started but has no port bindings — another process may hold ports 80/443")
		} else {
			log.Printf("Traefik ACME port bindings OK (%d bindings)", bound)
		}
	}

	log.Printf("Traefik with ACME started (container %s)", resp.ID[:min(12, len(resp.ID))])

	// Reconnect to project networks the old Traefik was on (e.g. clank-project-*)
	for _, netName := range extraNetworks {
		if err := m.ConnectToNetworkIfNeeded(ctx, resp.ID, netName); err != nil {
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

// HasACME checks if the running Traefik instance has both ACME resolver flags
// and the /acme volume mount configured.
func (m *Manager) HasACME(ctx context.Context) bool {
	status, err := m.InspectTraefikConfig(ctx)
	return err == nil && status != nil && status.HasACMEConfig()
}
