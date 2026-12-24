package docker

import (
	"context"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/docker/docker/api/types/container"
)

const (
	cloudflaredContainerName = "clank-cloudflared"
	cloudflaredImage         = "cloudflare/cloudflared:latest"
)

// cloudflaredCmd is the tunnel command. The token is passed through the
// TUNNEL_TOKEN environment variable rather than "--token <value>": process
// arguments are readable by every local user via ps and /proc/<pid>/cmdline.
var cloudflaredCmd = []string{"tunnel", "--no-autoupdate", "run"}

const cloudflaredTokenEnv = "TUNNEL_TOKEN"

func cloudflaredEnv(tunnelToken string) []string {
	return []string{cloudflaredTokenEnv + "=" + tunnelToken}
}

// cloudflaredRunsToken reports whether a cloudflared container config runs
// tunnelToken in the current (environment-variable) form. Containers started
// by older agents with --token in argv do not match, so they get replaced.
func cloudflaredRunsToken(cfg *container.Config, tunnelToken string) bool {
	if cfg == nil || !slices.Equal(cfg.Cmd, cloudflaredCmd) {
		return false
	}
	return slices.Contains(cfg.Env, cloudflaredTokenEnv+"="+tunnelToken)
}

// EnsureCloudflared ensures a cloudflared tunnel container is running with
// tunnelToken. A running tunnel is replaced only when its token changed or a
// newer image was pulled, and only once the replacement image is available
// locally, so a registry outage never takes a working tunnel down.
func (m *Manager) EnsureCloudflared(ctx context.Context, tunnelToken string) error {
	if tunnelToken == "" {
		return fmt.Errorf("tunnel token is empty")
	}

	m.cloudflaredMu.Lock()
	defer m.cloudflaredMu.Unlock()

	// Everything up to the swap leaves an existing tunnel untouched on error.
	id, _, err := m.FindContainerByLabel(ctx, "clank.cloudflared", "true")
	if err != nil {
		return fmt.Errorf("checking for cloudflared: %w", err)
	}
	sameToken, runningImage := false, ""
	if id != "" {
		inspect, err := m.cli.ContainerInspect(ctx, id)
		if err != nil {
			return fmt.Errorf("inspecting cloudflared: %w", err)
		}
		runningImage = inspect.Image
		sameToken = cloudflaredRunsToken(inspect.Config, tunnelToken)
	}

	if err := m.pullOrUseLocal(ctx, cloudflaredImage); err != nil {
		if sameToken {
			log.Printf("Warning: could not refresh cloudflared image (%v), keeping the running tunnel", err)
			return nil
		}
		return fmt.Errorf("pulling cloudflared image: %w", err)
	}
	if sameToken {
		latest, _, err := m.cli.ImageInspectWithRaw(ctx, cloudflaredImage)
		if err != nil || latest.ID == runningImage {
			log.Println("Cloudflared already running with the current token and image")
			return nil
		}
	}

	ctx, cancel := swapContext(ctx)
	defer cancel()

	if id != "" {
		log.Println("Stopping existing cloudflared container...")
		if err := m.StopAndRemove(ctx, id); err != nil {
			log.Printf("Warning: failed to remove old cloudflared: %v", err)
		}
	}
	// Also force-remove by name in case an orphan container exists without
	// the expected label (e.g. from a previous crash or manual creation).
	_ = m.cli.ContainerRemove(ctx, cloudflaredContainerName, container.RemoveOptions{Force: true})
	time.Sleep(1 * time.Second)

	log.Println("Starting cloudflared...")

	config := &container.Config{
		Image: cloudflaredImage,
		Cmd:   cloudflaredCmd,
		Env:   cloudflaredEnv(tunnelToken),
		Labels: map[string]string{
			"clank.cloudflared": "true",
			"clank.managed":     "true",
		},
	}

	hostConfig := &container.HostConfig{
		NetworkMode:   "host",
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		LogConfig:     defaultLogConfig(),
	}

	resp, err := m.cli.ContainerCreate(ctx, config, hostConfig, nil, nil, cloudflaredContainerName)
	if err != nil {
		return fmt.Errorf("creating cloudflared container: %w", err)
	}

	if err := m.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		_ = m.cli.ContainerRemove(ctx, resp.ID, container.RemoveOptions{Force: true})
		return fmt.Errorf("starting cloudflared container: %w", err)
	}

	log.Printf("Cloudflared started (container %s)", resp.ID[:min(12, len(resp.ID))])
	return nil
}

// EnsureCloudflaredNamed starts a named cloudflared tunnel container for BYO
// Cloudflare endpoints.  Multiple named instances can coexist (one per unique
// tunnel token).  The platform cloudflared (clank-cloudflared) is separate.
func (m *Manager) EnsureCloudflaredNamed(ctx context.Context, name, tunnelToken string) error {
	if tunnelToken == "" {
		return fmt.Errorf("tunnel token is empty")
	}

	m.cloudflaredMu.Lock()
	defer m.cloudflaredMu.Unlock()

	// Check if this named container is already running
	id, _, err := m.FindContainerByLabel(ctx, "clank.cftunnel.name", name)
	if err != nil {
		return fmt.Errorf("checking for cloudflared %s: %w", name, err)
	}
	if id != "" {
		log.Printf("Cloudflared %s already running", name)
		return nil
	}
	if err := m.pullOrUseLocal(ctx, cloudflaredImage); err != nil {
		return fmt.Errorf("pulling cloudflared image: %w", err)
	}

	ctx, cancel := swapContext(ctx)
	defer cancel()

	// Force-remove any orphan container with this name but without the label
	_ = m.cli.ContainerRemove(ctx, name, container.RemoveOptions{Force: true})
	time.Sleep(500 * time.Millisecond)

	log.Printf("Starting cloudflared %s...", name)

	config := &container.Config{
		Image: cloudflaredImage,
		Cmd:   cloudflaredCmd,
		Env:   cloudflaredEnv(tunnelToken),
		Labels: map[string]string{
			"clank.cftunnel.name":     name,
			"clank.cftunnel.endpoint": "true",
			"clank.managed":           "true",
		},
	}

	hostConfig := &container.HostConfig{
		NetworkMode:   "host",
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		LogConfig:     defaultLogConfig(),
	}

	resp, err := m.cli.ContainerCreate(ctx, config, hostConfig, nil, nil, name)
	if err != nil {
		return fmt.Errorf("creating cloudflared %s: %w", name, err)
	}

	if err := m.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		_ = m.cli.ContainerRemove(ctx, resp.ID, container.RemoveOptions{Force: true})
		return fmt.Errorf("starting cloudflared %s: %w", name, err)
	}

	log.Printf("Cloudflared %s started (container %s)", name, resp.ID[:min(12, len(resp.ID))])
	return nil
}

// RemoveCloudflaredNamed stops and removes a named BYO cloudflared container,
// synchronized with EnsureCloudflaredNamed via cloudflaredMu.
func (m *Manager) RemoveCloudflaredNamed(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}

	m.cloudflaredMu.Lock()
	defer m.cloudflaredMu.Unlock()

	id, _, err := m.FindContainerByLabel(ctx, "clank.cftunnel.name", name)
	if err != nil {
		return fmt.Errorf("checking for cloudflared %s: %w", name, err)
	}
	if id == "" {
		return nil
	}
	log.Printf("Stopping cloudflared container %s", name)
	return m.StopAndRemove(ctx, id)
}
