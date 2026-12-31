package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

const (
	// The new Traefik keeps this name until its sites are known to work.
	traefikNextName = "clank-traefik-next"
	traefikACMEFile = traefikACMEMount + "/acme.json"
	// Open connections get this long to finish. New ones wait for the swap.
	traefikDrainSeconds = 5
	maxACMEFileBytes    = 64 << 20
	restoreTimeout      = time.Minute
)

// ErrTraefikCurrent means there is nothing to update.
var ErrTraefikCurrent = errors.New("traefik is up to date")

// TraefikLatestVersion is the version UpdateTraefik installs.
func TraefikLatestVersion() string { return traefikVersion }

// UpdateTraefik replaces a running Traefik with the version tested with this
// agent. verify runs while the new one serves traffic; if it fails, the old
// container is started again. Its addresses, networks and certificates carry
// over. Sites are unreachable from when the old one stops until the new one
// has loaded its routes, usually a few seconds.
func (m *Manager) UpdateTraefik(ctx context.Context, verify func(context.Context) error) error {
	m.traefikMu.Lock()
	defer m.traefikMu.Unlock()

	if err := m.recoverTraefikUpdate(ctx); err != nil {
		return fmt.Errorf("recovering from an interrupted update: %w", err)
	}
	old, err := m.InspectTraefikConfig(ctx)
	if err != nil {
		return err
	}
	if !old.HasACMEConfig() {
		return errors.New("traefik is not running with Clank's configuration")
	}
	if !newerVersion(traefikVersion, old.Version) {
		return ErrTraefikCurrent
	}
	config, hostConfig, networkConfig := traefikContainerConfig(old.PortBindings)
	for _, arg := range old.Cmd {
		if !slices.Contains(config.Cmd, arg) {
			// Someone set this Traefik up differently. Don't undo their work.
			return fmt.Errorf("traefik has a custom option (%s), update it by hand", arg)
		}
	}

	// Everything slow or likely to fail happens while the old one still serves.
	if err := m.pullOrUseLocal(ctx, traefikImage); err != nil {
		return fmt.Errorf("pulling traefik: %w", err)
	}
	next, err := m.createContainer(ctx, config, hostConfig, networkConfig, traefikNextName)
	if err != nil {
		return fmt.Errorf("creating the new traefik: %w", err)
	}
	discard := func() {
		cleanupCtx, cancel := swapContext(ctx)
		defer cancel()
		if err := m.forceRemoveContainer(cleanupCtx, next.ID); err != nil {
			log.Printf("Warning: could not remove %s: %v", traefikNextName, err)
		}
	}
	for _, name := range old.Networks {
		if err := m.ConnectToNetworkIfNeeded(ctx, next.ID, name); err != nil {
			discard()
			return fmt.Errorf("connecting the new traefik to %s: %w", name, err)
		}
	}
	certificates, err := m.readACMEFile(ctx, old.ContainerID)
	if err != nil {
		discard()
		return fmt.Errorf("backing up certificates: %w", err)
	}

	log.Printf("Updating Traefik %s to %s", old.Version, traefikVersion)
	// From here on the host must end up with a working proxy, whatever
	// happens to the command that asked for the update.
	swapCtx := context.WithoutCancel(ctx)
	drain := traefikDrainSeconds
	started := time.Now()
	_, err = m.cli.ContainerStop(swapCtx, old.ContainerID, client.ContainerStopOptions{Timeout: &drain})
	if err == nil {
		err = m.StartContainer(swapCtx, next.ID)
	}
	if err == nil {
		log.Printf("New Traefik started after %s, checking sites", time.Since(started).Round(100*time.Millisecond))
		err = verify(swapCtx)
	}
	if err != nil {
		if restoreErr := m.restoreTraefik(swapCtx, next.ID, old.ContainerID, certificates); restoreErr != nil {
			return fmt.Errorf("%w; starting Traefik %s again also failed: %w", err, old.Version, restoreErr)
		}
		return fmt.Errorf("went back to Traefik %s: %w", old.Version, err)
	}

	if err := m.forceRemoveContainer(swapCtx, old.ContainerID); err != nil {
		// recoverTraefikUpdate would take this for an interrupted update.
		if restoreErr := m.restoreTraefik(swapCtx, next.ID, old.ContainerID, nil); restoreErr != nil {
			return fmt.Errorf("removing the old traefik: %w; starting it again also failed: %w", err, restoreErr)
		}
		return fmt.Errorf("went back to Traefik %s: removing it failed: %w", old.Version, err)
	}
	if err := m.renameContainer(swapCtx, next.ID, traefikContainerName); err != nil {
		// It serves all the same, and the next agent start renames it.
		log.Printf("Warning: could not rename the new Traefik: %v", err)
	}
	log.Printf("Traefik updated to %s", traefikVersion)
	return nil
}

// recoverTraefikUpdate cleans up after an update that the agent or the host
// didn't live to finish. The old container is only removed once the new one is
// known to work, so if it's still there, it is the one to keep.
func (m *Manager) recoverTraefikUpdate(ctx context.Context) error {
	containers, err := m.listContainers(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return err
	}
	named := func(name string) string {
		for _, c := range containers {
			if slices.Contains(c.Names, "/"+name) {
				return c.ID
			}
		}
		return ""
	}
	next, old := named(traefikNextName), named(traefikContainerName)
	if next == "" {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	if old == "" {
		return m.renameContainer(ctx, next, traefikContainerName)
	}
	log.Println("A Traefik update was interrupted, going back to the previous version")
	return m.restoreTraefik(ctx, next, old, nil)
}

// restoreTraefik removes the new container and starts the old one, putting
// back certificates if there are any.
func (m *Manager) restoreTraefik(ctx context.Context, next, old string, certificates []byte) error {
	ctx, cancel := context.WithTimeout(ctx, restoreTimeout)
	defer cancel()
	if err := m.forceRemoveContainer(ctx, next); err != nil {
		// It may hold the ports, but still try to start the old one.
		log.Printf("Warning: could not remove the new Traefik: %v", err)
	}
	if len(certificates) > 0 {
		if err := m.CopyToContainer(ctx, old, traefikACMEMount, bytes.NewReader(certificates)); err != nil {
			log.Printf("Warning: could not put back the certificates: %v", err)
		}
	}
	for {
		err := m.StartContainer(ctx, old)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

// readACMEFile returns a tar archive with Traefik's certificates, or nil if it
// has none yet. It holds private keys, so it only ever stays in memory.
func (m *Manager) readACMEFile(ctx context.Context, containerID string) ([]byte, error) {
	archive, err := m.CopyFromContainer(ctx, containerID, traefikACMEFile)
	if errdefs.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	data, err := io.ReadAll(io.LimitReader(archive, maxACMEFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxACMEFileBytes {
		return nil, errors.New("the certificate file is too large")
	}
	return data, nil
}

func (m *Manager) renameContainer(ctx context.Context, id, name string) error {
	_, err := m.cli.ContainerRename(ctx, id, client.ContainerRenameOptions{NewName: name})
	return err
}

// newerVersion reports whether a is a later release than b. A version it can't
// read is never older, so it is left alone.
func newerVersion(a, b string) bool {
	va, okA := parseVersion(a)
	vb, okB := parseVersion(b)
	return okA && okB && slices.Compare(va, vb) > 0
}

func parseVersion(s string) ([]int, bool) {
	parts := strings.Split(strings.TrimPrefix(s, "v"), ".")
	if len(parts) != 3 {
		return nil, false
	}
	v := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		v[i] = n
	}
	return v, true
}
