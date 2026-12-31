package docker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

const (
	traefikContainerName = "clank-traefik"
	// Traefik is only updated to a version tested with this agent. The digest is
	// the multi-platform index: docker buildx imagetools inspect traefik:v<version>
	traefikVersion       = "3.7.23"
	traefikImage         = "traefik:v" + traefikVersion + "@sha256:b6dce0b5902ca369f049d44a97f4932856472682764e2572f760694a9e61c968"
	traefikVersionLabel  = "org.opencontainers.image.version"
	servicesNetwork      = "clank-services"
	traefikACMEVolume    = "clank-acme"
	traefikACMEMount     = "/acme"
	traefikACMEChallenge = "--certificatesresolvers.letsencrypt.acme.httpchallenge.entrypoint=web"
	// Let's Encrypt often answers "404 certificate not found" for a certificate
	// it issued a moment ago. Traefik (3.7.23 or later) only waits for it with
	// this set; otherwise it gives up and the certificate is lost.
	traefikACMEWaitEnv = "LEGO_EXPERIMENTAL_NOT_FOUND_RETRY=true"
	traefikACMEStorage = "--certificatesresolvers.letsencrypt.acme.storage=/acme/acme.json"
)

var (
	httpPort  = network.MustParsePort("80/tcp")
	httpsPort = network.MustParsePort("443/tcp")
)

// TraefikStatus describes the observed runtime configuration of clank-traefik.
type TraefikStatus struct {
	ContainerID      string
	ImageID          string
	Version          string // empty if the image does not say
	Running          bool
	HasACMEChallenge bool
	HasACMEStorage   bool
	HasACMEMount     bool
	Networks         []string
	PortBindings     network.PortMap

	cmd, env []string
	mounts   []container.MountPoint
}

// HasACMEConfig reports whether clank-traefik is running with both Let's Encrypt
// ACME resolver flags and the /acme volume mount.
func (s TraefikStatus) HasACMEConfig() bool {
	return s.Running && s.HasACMEChallenge && s.HasACMEStorage && s.HasACMEMount
}

// missingBindIP returns the first of bindIPs that Traefik does not listen on,
// or "" if it covers them all, listens on every interface, or is unknown.
func (s TraefikStatus) missingBindIP(bindIPs []string) string {
	bindings := s.PortBindings[httpPort]
	if len(bindings) == 0 {
		return ""
	}
	bound := make(map[string]bool, len(bindings))
	for _, b := range bindings {
		if !b.HostIP.IsValid() || b.HostIP == netip.IPv4Unspecified() {
			return ""
		}
		bound[b.HostIP.String()] = true
	}
	for _, ip := range bindIPs {
		if !bound[ip] {
			return ip
		}
	}
	return ""
}

func traefikContainerConfig(ports network.PortMap) (*container.Config, *container.HostConfig, *network.NetworkingConfig) {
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
		Env: []string{traefikACMEWaitEnv},
		Labels: map[string]string{
			"clank.traefik":      "true",
			"clank.traefik.acme": "true",
			"clank.managed":      "true",
		},
		ExposedPorts: network.PortSet{
			httpPort:  {},
			httpsPort: {},
		},
	}

	hostConfig := &container.HostConfig{
		PortBindings: ports,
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
		LogConfig:     defaultLogConfig(),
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

	inspect, err := m.inspectContainer(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("inspecting traefik container %s: %w", id, err)
	}

	status := &TraefikStatus{
		ContainerID: inspect.ID,
		ImageID:     inspect.Image,
		Running:     inspect.State != nil && inspect.State.Running,
	}
	if inspect.Config != nil {
		status.Version = strings.TrimPrefix(inspect.Config.Labels[traefikVersionLabel], "v")
		status.cmd, status.env = inspect.Config.Cmd, inspect.Config.Env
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
	if inspect.HostConfig != nil {
		status.PortBindings = inspect.HostConfig.PortBindings
	}
	status.mounts = inspect.Mounts
	if inspect.NetworkSettings != nil {
		for netName := range inspect.NetworkSettings.Networks {
			status.Networks = append(status.Networks, netName)
		}
	}

	return status, nil
}

// EnsureTraefik ensures a Traefik container is running on the agent host with
// Let's Encrypt ACME support and the clank-acme:/acme volume mount.
// If an existing clank-traefik is missing ACME flags, the /acme mount, one of
// bindIPs, or is not running, it automatically reconfigures it while preserving
// attached networks.
// bindIPs binds Traefik to specific IPs (avoids conflicts with Tailscale on 0.0.0.0).
// Pass nil to bind to all interfaces (default behavior).
func (m *Manager) EnsureTraefik(ctx context.Context, bindIPs []string) error {
	return m.ReconfigureTraefikACME(ctx, bindIPs)
}

// ReconfigureTraefikACME starts Traefik with Let's Encrypt ACME support, replacing
// an existing container that lacks it or one of bindIPs. A correctly configured Traefik is left
// alone. Preserves all attached project networks.
//
// Everything that can fail without touching the running proxy (inspection, image
// pull, network) happens first: any error there leaves the old container serving.
func (m *Manager) ReconfigureTraefikACME(ctx context.Context, bindIPs []string) error {
	m.traefikMu.Lock()
	defer m.traefikMu.Unlock()

	if err := m.recoverTraefikUpdate(ctx); err != nil {
		return fmt.Errorf("recovering from an interrupted traefik update: %w", err)
	}

	// Checked under the lock: a concurrent caller may have just fixed it.
	status, err := m.InspectTraefikConfig(ctx)
	if err != nil {
		return fmt.Errorf("checking for traefik: %w", err)
	}
	missingIP := status.missingBindIP(bindIPs)
	if status.HasACMEConfig() && missingIP == "" {
		log.Println("Traefik already running with ACME")
		return nil
	}

	ports, err := traefikPortBindings(bindIPs)
	if err != nil {
		return err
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
		log.Printf("Replacing Traefik (%s): missing ACME configuration, a bind address, or not running (running=%v challenge=%v storage=%v mount=%v missing_ip=%q)",
			status.ContainerID[:min(12, len(status.ContainerID))],
			status.Running, status.HasACMEChallenge, status.HasACMEStorage, status.HasACMEMount, missingIP)
		if err := m.StopAndRemove(swapCtx, status.ContainerID); err != nil {
			// It may already be stopped; an outdated proxy beats none.
			_ = m.StartContainer(swapCtx, status.ContainerID)
			return fmt.Errorf("stopping traefik: %w", err)
		}
	}

	containerID, err := m.startTraefik(swapCtx, ports)
	if err != nil && missingIP != "" {
		// Another process may hold the ports on the added address. The previous
		// bindings are known to work, so don't leave the host without a proxy.
		log.Printf("Warning: Traefik cannot listen on %v, going back to its previous addresses: %v", bindIPs, err)
		containerID, err = m.startTraefik(swapCtx, status.PortBindings)
	}
	if err != nil {
		return err
	}

	// Verify port bindings took effect (Docker can silently skip bindings on conflict)
	inspect, inspErr := m.inspectContainer(swapCtx, containerID)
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

	log.Printf("Traefik with ACME started (container %s)", containerID[:min(12, len(containerID))])

	// Reconnect to project networks the old Traefik was on (e.g. clank-project-*)
	for _, netName := range status.Networks {
		if netName == servicesNetwork {
			continue
		}
		if err := m.ConnectToNetworkIfNeeded(swapCtx, containerID, netName); err != nil {
			log.Printf("Warning: failed to reconnect Traefik to network %s: %v", netName, err)
		} else {
			log.Printf("Reconnected Traefik to network %s", netName)
		}
	}

	return nil
}

// startTraefik creates and starts clank-traefik with the given port bindings.
func (m *Manager) startTraefik(ctx context.Context, ports network.PortMap) (string, error) {
	config, hostConfig, networkConfig := traefikContainerConfig(ports)

	resp, err := m.createContainer(ctx, config, hostConfig, networkConfig, traefikContainerName)
	if err != nil {
		return "", fmt.Errorf("creating traefik container: %w", err)
	}
	if err := m.StartContainer(ctx, resp.ID); err != nil {
		_ = m.forceRemoveContainer(ctx, resp.ID)
		return "", fmt.Errorf("starting traefik container: %w", err)
	}
	return resp.ID, nil
}

// traefikPortBindings builds port bindings for Traefik.
// When bindIPs is set (e.g. Tailscale conflict), we bind each of them (for
// external traffic) + 127.0.0.1 (for Tailscale Serve and local health checks).
// When it is empty, we bind to 0.0.0.0 which already includes localhost.
func traefikPortBindings(bindIPs []string) (network.PortMap, error) {
	if len(bindIPs) == 0 {
		return network.PortMap{
			httpPort:  {{HostPort: "80"}},
			httpsPort: {{HostPort: "443"}},
		}, nil
	}
	addrs := make([]netip.Addr, 0, len(bindIPs)+1)
	for _, ip := range bindIPs {
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			return nil, fmt.Errorf("traefik bind address %q: %w", ip, err)
		}
		addrs = append(addrs, addr)
	}
	addrs = append(addrs, netip.AddrFrom4([4]byte{127, 0, 0, 1}))

	ports := network.PortMap{}
	for _, port := range []network.Port{httpPort, httpsPort} {
		for _, addr := range addrs {
			ports[port] = append(ports[port], network.PortBinding{HostIP: addr, HostPort: port.Port()})
		}
	}
	return ports, nil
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

const traefikNudgeName = "clank-traefik-nudge"

// NudgeTraefik makes Traefik ask again for the certificates it is missing.
// Traefik only does that when its routes change, so this adds one unreachable
// route by starting a tiny container, or removes it again if it's there. That
// is one change, and so one request for each certificate, per call. Unlike
// restarting Traefik, it doesn't interrupt any site.
func (m *Manager) NudgeTraefik(ctx context.Context) error {
	// Traefik's own image is on this host for sure, whatever version it is.
	traefik, err := m.InspectTraefikConfig(ctx)
	if err != nil {
		return err
	}
	if !traefik.Running {
		return errors.New("traefik is not running")
	}

	if wasRunning, err := m.removeTraefikNudge(ctx); wasRunning || err != nil {
		return err
	}

	config, hostConfig, networkConfig := traefikNudgeConfig(traefik.ImageID)
	resp, err := m.createContainer(ctx, config, hostConfig, networkConfig, traefikNudgeName)
	if err != nil {
		return fmt.Errorf("creating nudge container: %w", err)
	}
	if err := m.StartContainer(ctx, resp.ID); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = m.forceRemoveContainer(cleanupCtx, resp.ID)
		return fmt.Errorf("starting nudge container: %w", err)
	}
	return nil
}

// EndTraefikNudge removes what NudgeTraefik may have left running. Only call it
// when no certificate is missing, because it changes Traefik's routes too.
func (m *Manager) EndTraefikNudge(ctx context.Context) error {
	_, err := m.removeTraefikNudge(ctx)
	return err
}

// removeTraefikNudge reports whether the container was running. Removing one
// that wasn't doesn't change Traefik's routes.
func (m *Manager) removeTraefikNudge(ctx context.Context) (wasRunning bool, err error) {
	found, err := m.listContainers(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("name", "^/"+traefikNudgeName+"$"),
	})
	if err != nil {
		return false, fmt.Errorf("checking for the nudge container: %w", err)
	}
	if len(found) == 0 {
		return false, nil
	}
	if err := m.forceRemoveContainer(ctx, found[0].ID); err != nil {
		return false, fmt.Errorf("removing the nudge container: %w", err)
	}
	return found[0].State == container.StateRunning, nil
}

func traefikNudgeConfig(image string) (*container.Config, *container.HostConfig, *network.NetworkingConfig) {
	router := "traefik.http.routers." + traefikNudgeName
	return &container.Config{
			Image:      image,
			Entrypoint: []string{"sleep"},
			Cmd:        []string{"infinity"},
			User:       "65534:65534",
			Labels: map[string]string{
				"traefik.enable":        "true",
				router + ".rule":        "Host(`" + traefikNudgeName + ".invalid`)",
				router + ".entrypoints": "web",
				"traefik.http.services." + traefikNudgeName + ".loadbalancer.server.port": "80",
			},
		}, &container.HostConfig{
			AutoRemove:     true,
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges"},
		}, &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{servicesNetwork: {}},
		}
}
