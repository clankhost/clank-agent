package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	goarchive "github.com/moby/go-archive"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
	"github.com/shirou/gopsutil/v4/disk"
)

const (
	artifactInventoryVersion  = 1
	artifactInventoryMaxItems = 2000
)

// Manager wraps the Docker Engine API.
type Manager struct {
	cli *client.Client

	// Serialize reconfiguration of the shared singleton containers so
	// concurrent handlers cannot collide on the container name.
	traefikMu     sync.Mutex
	cloudflaredMu sync.Mutex
	networkMu     sync.Mutex
}

// NewManager creates a Docker manager from the environment.
func NewManager() (*Manager, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("creating docker client: %w", err)
	}
	return &Manager{cli: cli}, nil
}

// inspectContainer returns the engine's description of a container.
func (m *Manager) inspectContainer(ctx context.Context, containerID string) (container.InspectResponse, error) {
	res, err := m.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	return res.Container, err
}

func (m *Manager) listContainers(ctx context.Context, opts client.ContainerListOptions) ([]container.Summary, error) {
	res, err := m.cli.ContainerList(ctx, opts)
	return res.Items, err
}

func (m *Manager) listImages(ctx context.Context) ([]image.Summary, error) {
	res, err := m.cli.ImageList(ctx, client.ImageListOptions{})
	return res.Items, err
}

func (m *Manager) createContainer(ctx context.Context, config *container.Config, host *container.HostConfig, networking *network.NetworkingConfig, name string) (client.ContainerCreateResult, error) {
	return m.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           config,
		HostConfig:       host,
		NetworkingConfig: networking,
		Name:             name,
	})
}

func (m *Manager) forceRemoveContainer(ctx context.Context, containerID string) error {
	_, err := m.cli.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true})
	return err
}

// diskUsage lists every artifact with its size. Verbose is required: without it
// Docker 29+ returns only totals, which would look like a server with nothing on it.
func (m *Manager) diskUsage(ctx context.Context) (client.DiskUsageResult, error) {
	return m.cli.DiskUsage(ctx, client.DiskUsageOptions{
		Containers: true,
		Images:     true,
		BuildCache: true,
		Volumes:    true,
		Verbose:    true,
	})
}

// NewManagerWithClient wraps an existing Docker Engine API client.
func NewManagerWithClient(cli *client.Client) *Manager {
	return &Manager{cli: cli}
}

// RegistryAuth holds credentials for authenticating with a Docker registry.
type RegistryAuth struct {
	Username string
	Password string
}

// DecodeRegistryAuth decodes a base64-encoded JSON auth string from the
// control plane into a RegistryAuth struct. Returns nil on decode failure.
func DecodeRegistryAuth(encoded string) *RegistryAuth {
	if encoded == "" {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil
	}
	var auth struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(raw, &auth); err != nil {
		return nil
	}
	if auth.Username == "" {
		return nil
	}
	return &RegistryAuth{Username: auth.Username, Password: auth.Password}
}

// encodeRegistryAuth encodes registry credentials as a base64 JSON string
// for the Docker API's X-Registry-Auth header.
func encodeRegistryAuth(auth *RegistryAuth) string {
	if auth == nil || (auth.Username == "" && auth.Password == "") {
		return ""
	}
	cfg := registry.AuthConfig{
		Username: auth.Username,
		Password: auth.Password,
	}
	jsonBytes, _ := json.Marshal(cfg)
	return base64.URLEncoding.EncodeToString(jsonBytes)
}

// PullImage pulls a Docker image, logging progress.
// If auth is non-nil, the credentials are sent with the pull request.
func (m *Manager) PullImage(ctx context.Context, img string, auth *RegistryAuth, onLog func(string)) error {
	onLog(fmt.Sprintf("Pulling image %s...", img))

	opts := client.ImagePullOptions{
		RegistryAuth: encodeRegistryAuth(auth),
	}
	reader, err := m.cli.ImagePull(ctx, img, opts)
	if err != nil {
		return fmt.Errorf("pulling image %s: %w", img, err)
	}
	defer reader.Close()

	// Drain the pull output (JSON stream)
	dec := json.NewDecoder(reader)
	for {
		var msg struct {
			Status   string `json:"status"`
			Progress string `json:"progress"`
			Error    string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("reading pull progress: %w", err)
		}
		if msg.Error != "" {
			return fmt.Errorf("pull error: %s", msg.Error)
		}
	}

	onLog(fmt.Sprintf("Image %s pulled", img))
	return nil
}

// swapTimeout bounds replacing a singleton container once the old one is touched.
const swapTimeout = 2 * time.Minute

// swapContext returns a context for replacing a running container. It ignores
// cancellation of ctx (e.g. a recycled control-plane stream) because stopping
// halfway would leave the host without the container.
func swapContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), swapTimeout)
}

// pullOrUseLocal pulls img, falling back to a local copy if the registry is
// unavailable. After it returns nil a container can be created from img.
func (m *Manager) pullOrUseLocal(ctx context.Context, img string) error {
	pullErr := m.PullImage(ctx, img, nil, func(msg string) { log.Printf("  %s", msg) })
	if pullErr == nil {
		return nil
	}
	if exists, err := m.ImageExists(ctx, img); err != nil || !exists {
		return pullErr
	}
	log.Printf("Warning: could not pull %s (%v), using local copy", img, pullErr)
	return nil
}

// ImageExists reports whether imageRef is available in the local Docker image store.
func (m *Manager) ImageExists(ctx context.Context, imageRef string) (bool, error) {
	_, err := m.cli.ImageInspect(ctx, imageRef)
	if err == nil {
		return true, nil
	}
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	return false, fmt.Errorf("inspecting image %s: %w", imageRef, err)
}

// TagImage creates a new tag for an existing image.
func (m *Manager) TagImage(ctx context.Context, source, target string) error {
	_, err := m.cli.ImageTag(ctx, client.ImageTagOptions{Source: source, Target: target})
	return err
}

// PushImage pushes an image to a registry, logging progress.
// If auth is non-nil, the credentials are sent with the push request.
func (m *Manager) PushImage(ctx context.Context, img string, auth *RegistryAuth, onLog func(string)) error {
	onLog(fmt.Sprintf("Pushing image %s...", img))

	opts := client.ImagePushOptions{
		RegistryAuth: encodeRegistryAuth(auth),
	}
	reader, err := m.cli.ImagePush(ctx, img, opts)
	if err != nil {
		return fmt.Errorf("pushing image %s: %w", img, err)
	}
	defer reader.Close()

	// Drain the push output (JSON stream — same format as pull)
	dec := json.NewDecoder(reader)
	for {
		var msg struct {
			Status   string `json:"status"`
			Progress string `json:"progress"`
			Error    string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("reading push progress: %w", err)
		}
		if msg.Error != "" {
			return fmt.Errorf("push error: %s", msg.Error)
		}
	}

	onLog(fmt.Sprintf("Image %s pushed", img))
	return nil
}

// ImageBuildOpts configures a legacy Docker Engine API image build.
type ImageBuildOpts struct {
	ContextPath string
	Tag         string
	Dockerfile  string
	CacheFrom   []string
	Labels      map[string]string
	BuildArgs   map[string]string
	Target      string
	NoCache     bool
}

// BuildImage builds a Docker image from a context directory.
// cacheFrom optionally specifies images to use as layer cache sources.
func (m *Manager) BuildImage(ctx context.Context, contextPath, tag, dockerfile string, cacheFrom []string, labels map[string]string, onLog func(string)) error {
	return m.BuildImageWithOpts(ctx, ImageBuildOpts{
		ContextPath: contextPath,
		Tag:         tag,
		Dockerfile:  dockerfile,
		CacheFrom:   cacheFrom,
		Labels:      labels,
	}, onLog)
}

// BuildImageWithOpts builds a Docker image via the Docker Engine API with full
// support for build args, target stage, and no-cache options.
func (m *Manager) BuildImageWithOpts(ctx context.Context, opts ImageBuildOpts, onLog func(string)) error {
	onLog(fmt.Sprintf("Building image %s...", opts.Tag))

	// Create a tar archive of the build context
	tar, err := goarchive.TarWithOptions(opts.ContextPath, &goarchive.TarOptions{})
	if err != nil {
		return fmt.Errorf("creating build context tar: %w", err)
	}
	defer tar.Close()

	var buildArgs map[string]*string
	if len(opts.BuildArgs) > 0 {
		buildArgs = make(map[string]*string, len(opts.BuildArgs))
		for k, v := range opts.BuildArgs {
			val := v
			buildArgs[k] = &val
		}
	}

	cacheFrom := opts.CacheFrom
	if opts.NoCache {
		cacheFrom = nil
	}

	resp, err := m.cli.ImageBuild(ctx, tar, client.ImageBuildOptions{
		Tags:       []string{opts.Tag},
		Dockerfile: opts.Dockerfile,
		Remove:     true,
		CacheFrom:  cacheFrom,
		NoCache:    opts.NoCache,
		BuildArgs:  buildArgs,
		Target:     opts.Target,
		Labels:     opts.Labels,
		// Limit build resources to prevent runaway builds from exhausting host
		Memory:   2 * 1024 * 1024 * 1024, // 2 GB
		CPUQuota: 200000,                 // 2 cores (100000 per core)
	})
	if err != nil {
		return fmt.Errorf("building image: %w", err)
	}
	defer resp.Body.Close()

	// Stream build output
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			Stream string `json:"stream"`
			Error  string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("reading build output: %w", err)
		}
		if msg.Error != "" {
			return fmt.Errorf("build error: %s", msg.Error)
		}
		if msg.Stream != "" {
			line := strings.TrimSpace(msg.Stream)
			if line != "" {
				onLog(line)
			}
		}
	}

	onLog(fmt.Sprintf("Image %s built", opts.Tag))
	return nil
}

// defaultLogConfig returns the json-file logging driver configuration with
// size and file-count rotation caps so managed containers cannot fill the host disk.
func defaultLogConfig() container.LogConfig {
	return container.LogConfig{
		Type: "json-file",
		Config: map[string]string{
			"max-size": "10m",
			"max-file": "3",
		},
	}
}

// RunContainer creates and starts a container with the given options.
// Returns the container ID.
func (m *Manager) RunContainer(ctx context.Context, opts RunOpts) (string, error) {
	// Build env slice
	var env []string
	for k, v := range opts.Env {
		env = append(env, k+"="+v)
	}

	// Port for exposed ports
	exposedPorts := network.PortSet{}
	if port, err := network.ParsePort(fmt.Sprintf("%d/tcp", opts.Port)); err == nil {
		exposedPorts[port] = struct{}{}
	}

	// Resource limits
	var resources container.Resources
	if opts.CPULimit > 0 {
		resources.NanoCPUs = int64(opts.CPULimit * 1e9)
	}
	if opts.MemoryLimitMB > 0 {
		resources.Memory = int64(opts.MemoryLimitMB) * 1024 * 1024
	}
	resources.PidsLimit = int64Ptr(512)

	// Docker merges image LABELs into the container's labels. Override every
	// inherited traefik.* / clank.* label so an image cannot inject Traefik
	// routers (hijacking other hostnames) or impersonate Clank containers.
	labels, err := m.neutralizedLabels(ctx, opts.Image, opts.Labels)
	if err != nil {
		return "", err
	}

	config := &container.Config{
		Image:        opts.Image,
		Env:          env,
		Labels:       labels,
		ExposedPorts: exposedPorts,
	}
	if len(opts.Command) > 0 {
		config.Cmd = opts.Command
	}
	if opts.Entrypoint != nil {
		config.Entrypoint = opts.Entrypoint
	}
	if opts.Healthcheck != nil {
		config.Healthcheck = opts.Healthcheck
	}

	// Build volume mounts
	var mounts []mount.Mount
	for _, vol := range opts.Volumes {
		if !IsValidMountPath(vol.MountPath) {
			return "", fmt.Errorf("invalid volume mount path: %s", vol.MountPath)
		}
		if err := validateMountVolume(vol.Name, opts.AllowReservedVolumes); err != nil {
			return "", err
		}
		mounts = append(mounts, mount.Mount{
			Type:     mount.TypeVolume,
			Source:   vol.Name,
			Target:   vol.MountPath,
			ReadOnly: vol.ReadOnly,
		})
	}

	restartPolicy := opts.RestartPolicy
	if restartPolicy == "" {
		restartPolicy = container.RestartPolicyUnlessStopped
	}

	// Security: drop ALL, then add back the Docker-default capabilities minus
	// the truly dangerous ones (NET_RAW, SYS_CHROOT, AUDIT_WRITE, SETPCAP,
	// SETFCAP, MKNOD).  This lets most images (wordpress, postgres, etc.)
	// work while still being significantly more restrictive than defaults.
	hostConfig := &container.HostConfig{
		Resources:     resources,
		RestartPolicy: container.RestartPolicy{Name: restartPolicy},
		LogConfig:     defaultLogConfig(),
		Mounts:        mounts,
		CapDrop:       []string{"ALL"},
		CapAdd: []string{
			"CHOWN",
			"DAC_OVERRIDE",
			"FOWNER",
			"FSETID",
			"KILL",
			"SETGID",
			"SETUID",
			"NET_BIND_SERVICE",
		},
		SecurityOpt: []string{"no-new-privileges"},
	}

	networkConfig := &network.NetworkingConfig{}
	if opts.Network != "" {
		epSettings := &network.EndpointSettings{}
		if opts.NetworkAlias != "" {
			epSettings.Aliases = []string{opts.NetworkAlias}
		}
		networkConfig.EndpointsConfig = map[string]*network.EndpointSettings{
			opts.Network: epSettings,
		}
	}

	resp, err := m.createContainer(ctx, config, hostConfig, networkConfig, opts.Name)
	if err != nil {
		return "", fmt.Errorf("creating container %s: %w", opts.Name, err)
	}

	if err := m.StartContainer(ctx, resp.ID); err != nil {
		// Clean up the created container, even if ctx is what just expired
		cleanupCtx, cancel := swapContext(ctx)
		defer cancel()
		_ = m.forceRemoveContainer(cleanupCtx, resp.ID)
		return "", fmt.Errorf("starting container %s: %w", opts.Name, err)
	}

	return resp.ID, nil
}

// validateMountVolume checks a named volume before it is mounted. Reserved
// agent/platform volumes are refused unless the caller is an agent-owned
// helper that explicitly needs one (e.g. backups mounting clank-backups).
func validateMountVolume(name string, allowReserved bool) error {
	if allowReserved {
		if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\") {
			return fmt.Errorf("invalid volume name %q", name)
		}
		return nil
	}
	return ValidateVolumeName(name)
}

// neutralizedLabels inspects image and returns containerLabels with every
// inherited traefik.* / clank.* image label overridden. It fails closed: an
// image that cannot be inspected cannot be started either.
func (m *Manager) neutralizedLabels(ctx context.Context, image string, containerLabels map[string]string) (map[string]string, error) {
	inspect, err := m.cli.ImageInspect(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("inspecting image %s labels: %w", image, err)
	}
	var imageLabels map[string]string
	if inspect.Config != nil {
		imageLabels = inspect.Config.Labels
	}
	labels, neutralized := NeutralizeImageLabels(imageLabels, containerLabels)
	if len(neutralized) > 0 {
		log.Printf("Neutralized %d traefik/clank label(s) inherited from image %s: %s",
			len(neutralized), image, strings.Join(neutralized, ", "))
	}
	return labels, nil
}

// StopAndRemove stops and removes a container.
func (m *Manager) StopAndRemove(ctx context.Context, containerID string) error {
	timeout := 10
	_, _ = m.cli.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &timeout})
	return m.forceRemoveContainer(ctx, containerID)
}

// StopContainer stops a container.
func (m *Manager) StopContainer(ctx context.Context, containerID string) error {
	timeout := 10
	_, err := m.cli.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &timeout})
	return err
}

// StartContainer starts a stopped container.
func (m *Manager) StartContainer(ctx context.Context, containerID string) error {
	_, err := m.cli.ContainerStart(ctx, containerID, client.ContainerStartOptions{})
	return err
}

// RestartContainer restarts a container.
func (m *Manager) RestartContainer(ctx context.Context, containerID string) error {
	timeout := 10
	_, err := m.cli.ContainerRestart(ctx, containerID, client.ContainerRestartOptions{Timeout: &timeout})
	return err
}

// EnsureNetwork creates a network if it doesn't exist. Docker before v25 lets two
// networks share a name, which breaks every later use of it, so concurrent
// deploys for one project must not both get past the check.
func (m *Manager) EnsureNetwork(ctx context.Context, name string) error {
	m.networkMu.Lock()
	defer m.networkMu.Unlock()

	_, err := m.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err == nil {
		return nil
	}
	if !errdefs.IsNotFound(err) {
		return fmt.Errorf("checking for network %s: %w", name, err)
	}
	_, err = m.cli.NetworkCreate(ctx, name, client.NetworkCreateOptions{Driver: "bridge"})
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("creating network %s: %w", name, err)
	}
	return nil
}

// ConnectToNetwork connects a container to a network with optional aliases.
func (m *Manager) ConnectToNetwork(ctx context.Context, containerID, networkName string, aliases []string) error {
	_, err := m.cli.NetworkConnect(ctx, networkName, client.NetworkConnectOptions{
		Container:      containerID,
		EndpointConfig: &network.EndpointSettings{Aliases: aliases},
	})
	return err
}

// FindContainerByLabel finds the first running container with the given label key=value.
// Returns the container ID and name, or empty strings if not found.
func (m *Manager) FindContainerByLabel(ctx context.Context, key, value string) (string, string, error) {
	containers, err := m.listContainers(ctx, client.ContainerListOptions{
		Filters: make(client.Filters).Add("label", key+"="+value),
	})
	if err != nil {
		return "", "", fmt.Errorf("listing containers by label: %w", err)
	}
	if len(containers) == 0 {
		return "", "", nil
	}
	c := containers[0]
	name := ""
	if len(c.Names) > 0 {
		name = strings.TrimPrefix(c.Names[0], "/")
	}
	return c.ID, name, nil
}

// FindAllContainersByLabel returns all containers (running and stopped) with the given label key=value.
func (m *Manager) FindAllContainersByLabel(ctx context.Context, key, value string) ([]ContainerRef, error) {
	containers, err := m.listContainers(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", key+"="+value),
	})
	if err != nil {
		return nil, fmt.Errorf("listing containers by label %s=%s: %w", key, value, err)
	}
	result := make([]ContainerRef, 0, len(containers))
	for _, c := range containers {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		var volumes []VolumeMount
		for _, mp := range c.Mounts {
			if mp.Type == mount.TypeVolume {
				volumes = append(volumes, VolumeMount{Name: mp.Name, MountPath: mp.Destination, ReadOnly: !mp.RW})
			}
		}
		result = append(result, ContainerRef{
			ID:      c.ID,
			Name:    name,
			State:   string(c.State),
			Labels:  c.Labels,
			Volumes: volumes,
		})
	}
	return result, nil
}

// RunningContainersUsingVolume returns the IDs of running containers that mount
// the named volume.
func (m *Manager) RunningContainersUsingVolume(ctx context.Context, name string) ([]string, error) {
	containers, err := m.listContainers(ctx, client.ContainerListOptions{
		Filters: make(client.Filters).Add("volume", name),
	})
	if err != nil {
		return nil, fmt.Errorf("listing containers using volume %s: %w", name, err)
	}
	ids := make([]string, 0, len(containers))
	for _, c := range containers {
		ids = append(ids, c.ID)
	}
	return ids, nil
}

// VolumeExists reports whether a named Docker volume exists.
func (m *Manager) VolumeExists(ctx context.Context, name string) (bool, error) {
	if _, err := m.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("inspecting volume %s: %w", name, err)
	}
	return true, nil
}

// FindContainerByName finds a container by exact name (including stopped).
// Returns the container ID and name, or empty strings if not found.
func (m *Manager) FindContainerByName(ctx context.Context, name string) (string, string, error) {
	containers, err := m.listContainers(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("name", "^/"+name+"$"),
	})
	if err != nil {
		return "", "", fmt.Errorf("listing containers by name: %w", err)
	}
	if len(containers) == 0 {
		return "", "", nil
	}
	c := containers[0]
	cName := ""
	if len(c.Names) > 0 {
		cName = strings.TrimPrefix(c.Names[0], "/")
	}
	return c.ID, cName, nil
}

// ListManagedContainers lists all containers with the clank.managed=true label.
func (m *Manager) ListManagedContainers(ctx context.Context) ([]ContainerInfo, error) {
	containers, err := m.listContainers(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", "clank.managed=true"),
	})
	if err != nil {
		return nil, fmt.Errorf("listing managed containers: %w", err)
	}

	var result []ContainerInfo
	for _, c := range containers {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		result = append(result, ContainerInfo{
			ContainerID: c.ID[:12],
			Name:        name,
			State:       string(c.State),
			Image:       c.Image,
			Labels:      c.Labels,
		})
	}
	return result, nil
}

// ListContainersByLabel returns all containers (including stopped) with the given label key=value.
func (m *Manager) ListContainersByLabel(ctx context.Context, key, value string) ([]ContainerInfo, error) {
	containers, err := m.listContainers(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", key+"="+value),
	})
	if err != nil {
		return nil, fmt.Errorf("listing containers by label %s=%s: %w", key, value, err)
	}

	var result []ContainerInfo
	for _, c := range containers {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		result = append(result, ContainerInfo{
			ContainerID: c.ID,
			Name:        name,
			State:       string(c.State),
			Image:       c.Image,
			Labels:      c.Labels,
		})
	}
	return result, nil
}

// GetImageDigest returns the sha256 digest of a local image.
func (m *Manager) GetImageDigest(ctx context.Context, imageRef string) (string, error) {
	inspect, err := m.cli.ImageInspect(ctx, imageRef)
	if err != nil {
		return "", fmt.Errorf("inspecting image %s: %w", imageRef, err)
	}
	return inspect.ID, nil
}

// PruneServiceImages removes old build images for a service, keeping the
// LatestImageForSlug returns the most recent image tag for a service slug,
// or empty string if none found. Used as a cache source for builds.
func (m *Manager) LatestImageForSlug(ctx context.Context, slug string) string {
	tagPrefix := fmt.Sprintf("clank-%s:", slug)
	images, err := m.listImages(ctx)
	if err != nil {
		return ""
	}

	var newest string
	var newestTime int64
	for _, img := range images {
		for _, tag := range img.RepoTags {
			if strings.HasPrefix(tag, tagPrefix) && img.Created > newestTime {
				newest = tag
				newestTime = img.Created
			}
		}
	}
	return newest
}

// most recent `keep` images. Best-effort: skips images in use.
// Returns the number of images pruned.
func (m *Manager) PruneServiceImages(ctx context.Context, slug string, keep int) (int, error) {
	tagPrefix := fmt.Sprintf("clank-%s:", slug)
	images, err := m.listImages(ctx)
	if err != nil {
		return 0, fmt.Errorf("listing images: %w", err)
	}

	// Collect matching images with their creation time
	type taggedImage struct {
		tag     string
		created int64
	}
	var matched []taggedImage
	for _, img := range images {
		for _, tag := range img.RepoTags {
			if strings.HasPrefix(tag, tagPrefix) {
				matched = append(matched, taggedImage{tag: tag, created: img.Created})
			}
		}
	}

	if len(matched) <= keep {
		return 0, nil
	}

	// Sort by creation time descending (newest first)
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].created > matched[j].created
	})

	pruned := 0
	for _, img := range matched[keep:] {
		_, err := m.cli.ImageRemove(ctx, img.tag, client.ImageRemoveOptions{})
		if err != nil {
			fmt.Printf("Warning: failed to prune image %s: %v\n", img.tag, err)
			continue
		}
		fmt.Printf("Pruned old image %s\n", img.tag)
		pruned++
	}
	return pruned, nil
}

// RemoveImages removes all images matching a tag prefix (e.g. "clank-myapp:").
// Best-effort: errors are logged but not returned.
func (m *Manager) RemoveImages(ctx context.Context, tagPrefix string) {
	images, err := m.listImages(ctx)
	if err != nil {
		fmt.Printf("Warning: failed to list images for cleanup: %v\n", err)
		return
	}
	for _, img := range images {
		for _, tag := range img.RepoTags {
			if strings.HasPrefix(tag, tagPrefix) {
				_, err := m.cli.ImageRemove(ctx, tag, client.ImageRemoveOptions{})
				if err != nil {
					fmt.Printf("Warning: failed to remove image %s: %v\n", tag, err)
				} else {
					fmt.Printf("Removed build image %s\n", tag)
				}
			}
		}
	}
}

// GetContainerIP returns the IP address of a container on a specific network.
func (m *Manager) GetContainerIP(ctx context.Context, containerID, networkName string) (string, error) {
	inspect, err := m.inspectContainer(ctx, containerID)
	if err != nil {
		return "", fmt.Errorf("inspecting container: %w", err)
	}

	if networkName != "" {
		if ep, ok := inspect.NetworkSettings.Networks[networkName]; ok && ep.IPAddress.IsValid() {
			return ep.IPAddress.String(), nil
		}
	}

	// Fallback: use the default bridge IP
	if ep, ok := inspect.NetworkSettings.Networks[network.NetworkBridge]; ok && ep.IPAddress.IsValid() {
		return ep.IPAddress.String(), nil
	}

	// Try any network
	for _, ep := range inspect.NetworkSettings.Networks {
		if ep.IPAddress.IsValid() {
			return ep.IPAddress.String(), nil
		}
	}

	return "", fmt.Errorf("no IP address found for container %s", containerID)
}

// ContainerLogs returns a multiplexed ReadCloser for streaming container logs.
// If follow is true, the stream blocks for new output. The tail parameter
// controls how many existing lines to return ("0" for none, "all" for all).
// Lines written before since are skipped unless it is zero.
func (m *Manager) ContainerLogs(ctx context.Context, containerID string, follow bool, tail string, since time.Time) (io.ReadCloser, error) {
	opts := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     follow,
		Tail:       tail,
		Timestamps: true,
	}
	if !since.IsZero() {
		opts.Since = fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond())
	}
	return m.cli.ContainerLogs(ctx, containerID, opts)
}

// ContainerOutput returns everything a container has written so far as a
// multiplexed ReadCloser. Unlike ContainerLogs, lines carry no Docker timestamp
// prefix, so the output is safe to parse.
func (m *Manager) ContainerOutput(ctx context.Context, containerID string) (io.ReadCloser, error) {
	return m.cli.ContainerLogs(ctx, containerID, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       "all",
	})
}

// ContainerStatsOneShot returns a single stats snapshot for a container.
// The caller must close the Body on the returned StatsResponseReader.
func (m *Manager) ContainerStatsOneShot(ctx context.Context, containerID string) (client.ContainerStatsResult, error) {
	return m.cli.ContainerStats(ctx, containerID, client.ContainerStatsOptions{})
}

// ContainerExec runs a command inside a running container and returns the
// exit code and combined stdout/stderr output.
func (m *Manager) ContainerExec(ctx context.Context, containerID string, cmd []string) (int, string, error) {
	execConfig := client.ExecCreateOptions{
		Cmd:          cmd,
		AttachStdout: true,
		AttachStderr: true,
	}
	execResp, err := m.cli.ExecCreate(ctx, containerID, execConfig)
	if err != nil {
		return -1, "", fmt.Errorf("creating exec: %w", err)
	}

	hijack, err := m.cli.ExecAttach(ctx, execResp.ID, client.ExecAttachOptions{})
	if err != nil {
		return -1, "", fmt.Errorf("attaching exec: %w", err)
	}
	defer hijack.Close()

	outBuf := &boundedBuffer{limit: defaultExecMaxOutputBytes}
	_, _ = io.Copy(outBuf, hijack.Reader)
	output := outBuf.buf.String()

	inspect, err := m.cli.ExecInspect(ctx, execResp.ID, client.ExecInspectOptions{})
	if err != nil {
		return -1, output, fmt.Errorf("inspecting exec: %w", err)
	}

	return inspect.ExitCode, output, nil
}

type boundedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	total := len(p)
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		if total > 0 {
			b.truncated = true
		}
		return total, nil
	}
	if total > remaining {
		b.buf.Write(p[:remaining])
		b.truncated = true
		return total, nil
	}
	b.buf.Write(p)
	return total, nil
}

const defaultExecMaxOutputBytes = 256 * 1024

// ExecInContainer runs cmd inside a Clank-managed container, returning demultiplexed
// stdout/stderr capped at maxOutputBytes each and the exact process exit code.
func (m *Manager) ExecInContainer(ctx context.Context, containerNameOrID string, cmd []string, maxOutputBytes int) (*ExecResult, error) {
	if containerNameOrID == "" {
		return nil, fmt.Errorf("container name or ID is required")
	}
	if len(cmd) == 0 {
		return nil, fmt.Errorf("exec command cannot be empty")
	}
	if maxOutputBytes <= 0 {
		maxOutputBytes = defaultExecMaxOutputBytes
	}

	inspect, err := m.inspectContainer(ctx, containerNameOrID)
	if err != nil {
		return nil, fmt.Errorf("inspecting container %s: %w", containerNameOrID, err)
	}
	if inspect.Config == nil || inspect.Config.Labels["clank.managed"] != "true" {
		return nil, fmt.Errorf("refusing to exec in unmanaged container %s: missing clank.managed=true label", containerNameOrID)
	}

	execResp, err := m.cli.ExecCreate(ctx, inspect.ID, client.ExecCreateOptions{
		Cmd:          cmd,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return nil, fmt.Errorf("creating exec: %w", err)
	}

	hijack, err := m.cli.ExecAttach(ctx, execResp.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("attaching exec: %w", err)
	}
	defer hijack.Close()

	stdoutBuf := &boundedBuffer{limit: maxOutputBytes}
	stderrBuf := &boundedBuffer{limit: maxOutputBytes}

	copyDone := make(chan error, 1)
	go func() {
		_, copyErr := stdcopy.StdCopy(stdoutBuf, stderrBuf, hijack.Reader)
		copyDone <- copyErr
	}()

	select {
	case <-ctx.Done():
		hijack.Close()
		<-copyDone
		if m.cleanupCancelledExec(ctx, execResp.ID) {
			return nil, fmt.Errorf("exec cancelled (process may still be running inside container): %w", ctx.Err())
		}
		return nil, fmt.Errorf("exec cancelled: %w", ctx.Err())
	case copyErr := <-copyDone:
		if copyErr != nil && copyErr != io.EOF {
			return nil, fmt.Errorf("reading exec output: %w", copyErr)
		}
	}

	execInspect, err := m.cli.ExecInspect(ctx, execResp.ID, client.ExecInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("inspecting exec: %w", err)
	}

	return &ExecResult{
		ExitCode:  execInspect.ExitCode,
		Stdout:    stdoutBuf.buf.String(),
		Stderr:    stderrBuf.buf.String(),
		Truncated: stdoutBuf.truncated || stderrBuf.truncated,
	}, nil
}

// cleanupCancelledExec checks whether a cancelled exec process is still running,
// attempts to signal its PID when permitted, and returns true if the process
// could not be confirmed stopped.
func (m *Manager) cleanupCancelledExec(ctx context.Context, execID string) bool {
	inspectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	info, err := m.cli.ExecInspect(inspectCtx, execID, client.ExecInspectOptions{})
	if err != nil {
		return true
	}
	if !info.Running {
		return false
	}
	if info.PID > 0 && signalExecProcess(info.PID) {
		time.Sleep(200 * time.Millisecond)
		if recheck, recheckErr := m.cli.ExecInspect(inspectCtx, execID, client.ExecInspectOptions{}); recheckErr == nil && !recheck.Running {
			return false
		}
	}
	fmt.Printf("Warning: cancelled exec %s (pid %d) may still be running inside container\n", execID, info.PID)
	return true
}

// ExecAttachPTY attaches an interactive PTY exec session inside a running
// Clank-managed container. Callers must Close() the returned PTYSession.
func (m *Manager) ExecAttachPTY(ctx context.Context, containerName string, command []string, cols, rows int) (*PTYSession, error) {
	if containerName == "" {
		return nil, fmt.Errorf("container name is required")
	}

	inspect, err := m.inspectContainer(ctx, containerName)
	if err != nil {
		return nil, fmt.Errorf("inspecting container %s: %w", containerName, err)
	}
	if inspect.Config == nil || inspect.Config.Labels["clank.managed"] != "true" {
		return nil, fmt.Errorf("refusing to attach PTY to unmanaged container %s: missing clank.managed=true label", containerName)
	}
	if inspect.State == nil || !inspect.State.Running {
		return nil, fmt.Errorf("container %s is not running", containerName)
	}

	if len(command) == 0 {
		command = []string{"/bin/sh"}
	}

	execResp, err := m.cli.ExecCreate(ctx, inspect.ID, client.ExecCreateOptions{
		TTY:          true,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          command,
		Env:          []string{"TERM=xterm-256color"},
	})
	if err != nil {
		return nil, fmt.Errorf("creating PTY exec: %w", err)
	}

	hijack, err := m.cli.ExecAttach(ctx, execResp.ID, client.ExecAttachOptions{
		TTY: true,
	})
	if err != nil {
		return nil, fmt.Errorf("attaching PTY exec: %w", err)
	}

	if cols > 0 && rows > 0 {
		// Non-fatal if initial resize fails (e.g. process already exited).
		_, _ = m.cli.ExecResize(ctx, execResp.ID, client.ExecResizeOptions{
			Height: uint(rows),
			Width:  uint(cols),
		})
	}

	return &PTYSession{
		ExecID: execResp.ID,
		Conn:   hijack.Conn,
		Reader: hijack.Reader,
	}, nil
}

// ExecResizePTY resizes the TTY of an active container exec session.
func (m *Manager) ExecResizePTY(ctx context.Context, execID string, cols, rows int) error {
	if execID == "" {
		return fmt.Errorf("exec ID is required")
	}
	_, err := m.cli.ExecResize(ctx, execID, client.ExecResizeOptions{
		Height: uint(rows),
		Width:  uint(cols),
	})
	return err
}

// ExecInspectExitCode returns the exit code of a container exec instance.
func (m *Manager) ExecInspectExitCode(ctx context.Context, execID string) (int, error) {
	if execID == "" {
		return -1, fmt.Errorf("exec ID is required")
	}
	inspect, err := m.cli.ExecInspect(ctx, execID, client.ExecInspectOptions{})
	if err != nil {
		return -1, fmt.Errorf("inspecting exec %s: %w", execID, err)
	}
	return inspect.ExitCode, nil
}

// WaitContainer blocks until a container stops and returns its exit code.
func (m *Manager) WaitContainer(ctx context.Context, containerID string) (int64, error) {
	wait := m.cli.ContainerWait(ctx, containerID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	return waitContainerChannels(ctx, wait.Result, wait.Error)
}

// CopyFromContainer streams a tar archive of srcPath from the given container.
// The caller is responsible for closing the returned ReadCloser.
func (m *Manager) CopyFromContainer(ctx context.Context, containerID, srcPath string) (io.ReadCloser, error) {
	copied, err := m.cli.CopyFromContainer(ctx, containerID, client.CopyFromContainerOptions{SourcePath: srcPath})
	if err != nil {
		return nil, fmt.Errorf("copying %s from container %s: %w", srcPath, containerID, err)
	}
	return copied.Content, nil
}

// CopyToContainer extracts a tar archive stream into dstPath inside the given container.
func (m *Manager) CopyToContainer(ctx context.Context, containerID, dstPath string, content io.Reader) error {
	_, err := m.cli.CopyToContainer(ctx, containerID, client.CopyToContainerOptions{
		DestinationPath: dstPath,
		Content:         content,
	})
	if err != nil {
		return fmt.Errorf("copying archive to %s in container %s: %w", dstPath, containerID, err)
	}
	return nil
}

func waitContainerChannels(ctx context.Context, statusCh <-chan container.WaitResponse, errCh <-chan error) (int64, error) {
	for statusCh != nil || errCh != nil {
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if err != nil {
				return -1, err
			}
		case status, ok := <-statusCh:
			if !ok {
				statusCh = nil
				continue
			}
			return status.StatusCode, nil
		}
	}
	return -1, fmt.Errorf("container wait channels closed without status")
}

// DetectDockerSocket returns the Docker socket URI for the current platform.
// It checks DOCKER_HOST first, then falls back to platform-specific defaults.
func DetectDockerSocket() string {
	if host := os.Getenv("DOCKER_HOST"); host != "" {
		return host
	}
	switch runtime.GOOS {
	case "windows":
		return "npipe:////./pipe/docker_engine"
	case "darwin":
		if _, err := os.Stat("/var/run/docker.sock"); err == nil {
			return "unix:///var/run/docker.sock"
		}
		if home, err := os.UserHomeDir(); err == nil {
			alt := filepath.Join(home, ".docker", "run", "docker.sock")
			if _, err := os.Stat(alt); err == nil {
				return "unix://" + alt
			}
		}
		return "unix:///var/run/docker.sock"
	default:
		return "unix:///var/run/docker.sock"
	}
}

// IsDockerAvailable checks if the Docker daemon is reachable.
// Returns true and the Docker version string on success,
// or false and an error description on failure.
func IsDockerAvailable() (bool, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}").Output()
	if err != nil {
		return false, fmt.Sprintf("docker not reachable: %v", err)
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		return false, "docker returned empty version"
	}
	return true, version
}

// FindTraefikContainer returns the ID of the running Traefik container,
// looking up clank-traefik by exact container name first and falling back to
// the clank.traefik=true label. Never caches container IDs.
func (m *Manager) FindTraefikContainer(ctx context.Context) string {
	byName, err := m.listContainers(ctx, client.ContainerListOptions{
		Filters: make(client.Filters).Add("name", "^/"+traefikContainerName+"$").Add("status", "running"),
	})
	if err == nil && len(byName) > 0 {
		return byName[0].ID
	}

	byLabel, err := m.listContainers(ctx, client.ContainerListOptions{
		Filters: make(client.Filters).Add("label", "clank.traefik=true").Add("status", "running"),
	})
	if err != nil || len(byLabel) == 0 {
		return ""
	}
	return byLabel[0].ID
}

// NetworkHasOtherContainers reports whether a Docker network currently has any
// running container attached other than excludeContainerID.
func (m *Manager) NetworkHasOtherContainers(ctx context.Context, networkID, excludeContainerID string) (bool, error) {
	inspected, err := m.cli.NetworkInspect(ctx, networkID, client.NetworkInspectOptions{})
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return false, nil
		}
		return false, fmt.Errorf("inspecting network: %w", err)
	}
	for cid := range inspected.Network.Containers {
		if excludeContainerID != "" && cid == excludeContainerID {
			continue
		}
		return true, nil
	}
	return false, nil
}

// ListClankProjectNetworks returns all Docker networks whose name starts with "clank-project-".
func (m *Manager) ListClankProjectNetworks(ctx context.Context) ([]NetworkInfo, error) {
	networks, err := m.cli.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing networks: %w", err)
	}
	var result []NetworkInfo
	for _, n := range networks.Items {
		if strings.HasPrefix(n.Name, "clank-project-") {
			result = append(result, NetworkInfo{ID: n.ID, Name: n.Name})
		}
	}
	return result, nil
}

// RemoveNetworkIfEmpty inspects a network and removes it only if it has
// zero connected containers. Returns true if the network was removed.
func (m *Manager) RemoveNetworkIfEmpty(ctx context.Context, networkID string) (bool, error) {
	inspected, err := m.cli.NetworkInspect(ctx, networkID, client.NetworkInspectOptions{})
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return false, nil
		}
		return false, fmt.Errorf("inspecting network: %w", err)
	}
	if len(inspected.Network.Containers) > 0 {
		return false, nil
	}
	if _, err := m.cli.NetworkRemove(ctx, networkID, client.NetworkRemoveOptions{}); err != nil {
		if strings.Contains(err.Error(), "not found") {
			return false, nil
		}
		return false, fmt.Errorf("removing network %s: %w", inspected.Network.Name, err)
	}
	return true, nil
}

// ConnectToNetworkIfNeeded connects a container to a network, skipping
// if already connected.
func (m *Manager) ConnectToNetworkIfNeeded(ctx context.Context, containerID, networkName string) error {
	inspect, err := m.inspectContainer(ctx, containerID)
	if err != nil {
		return fmt.Errorf("inspecting container: %w", err)
	}
	if _, ok := inspect.NetworkSettings.Networks[networkName]; ok {
		return nil // already connected
	}
	return m.ConnectToNetwork(ctx, containerID, networkName, nil)
}

func int64Ptr(v int64) *int64 {
	return &v
}

// blockedMountPaths are system paths that must never be volume-mounted.
var blockedMountPaths = []string{
	"/var/run", "/proc", "/sys", "/dev", "/etc",
	"/root", "/boot", "/lib", "/sbin", "/bin",
}

// IsValidMountPath checks that a mount path is absolute and not in the blocked set.
func IsValidMountPath(path string) bool {
	if !strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return false
	}
	for _, blocked := range blockedMountPaths {
		if path == blocked || strings.HasPrefix(path, blocked+"/") {
			return false
		}
	}
	return true
}

// safeImgUserRe allows valid POSIX user[:group] or numeric uid[:gid] specs
// without leading dashes or shell metacharacters.
var safeImgUserRe = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]*(:[a-zA-Z0-9_][a-zA-Z0-9._-]*)?$`)

// IsValidImageUser checks whether user is a safe POSIX user/uid[:group/gid] specification.
func IsValidImageUser(user string) bool {
	return user != "" && len(user) <= 128 && safeImgUserRe.MatchString(user)
}

// volumeInitTimeout bounds how long the volume-ownership init container may run.
const volumeInitTimeout = 5 * time.Minute

// volumeInitHostConfig returns the sandboxed host config for the
// volume-ownership init container.
func volumeInitHostConfig(mounts []mount.Mount) *container.HostConfig {
	return &container.HostConfig{
		Mounts:        mounts,
		NetworkMode:   "none",
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
		CapDrop:       []string{"ALL"},
		CapAdd:        []string{"CHOWN", "DAC_OVERRIDE", "FOWNER"},
		SecurityOpt:   []string{"no-new-privileges:true"},
		Resources: container.Resources{
			Memory:    256 * 1024 * 1024,
			NanoCPUs:  1e9,
			PidsLimit: int64Ptr(64),
		},
	}
}

func uniqueInitContainerName() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return fmt.Sprintf("clank-vol-init-%d-%s", os.Getpid(), hex.EncodeToString(b[:]))
	}
	return fmt.Sprintf("clank-vol-init-%d-%d", os.Getpid(), time.Now().UnixNano())
}

// EnsureVolumeOwnership runs an ephemeral init container to chown volume
// mount paths to the image's default user. This prevents permission errors
// when Docker creates volumes as root but the image runs as a non-root user.
// Skips if the image runs as root or has no user set.
func (m *Manager) EnsureVolumeOwnership(ctx context.Context, imageName string, volumes []VolumeMount) error {
	if len(volumes) == 0 {
		return nil
	}

	// Inspect image to find its default user
	inspect, err := m.cli.ImageInspect(ctx, imageName)
	if err != nil {
		fmt.Printf("Warning: could not inspect image %s for volume ownership: %v\n", imageName, err)
		return nil // best-effort — don't block deploy
	}

	imgUser := inspect.Config.User
	if imgUser == "" || imgUser == "root" || imgUser == "0" || imgUser == "0:0" {
		return nil // root user — no chown needed
	}
	if !IsValidImageUser(imgUser) {
		return fmt.Errorf("invalid image user %q for volume ownership", imgUser)
	}

	// Build volume mounts for the init container
	var initMounts []mount.Mount
	var mountPaths []string
	for _, vol := range volumes {
		if !IsValidMountPath(vol.MountPath) {
			return fmt.Errorf("invalid volume mount path %q for volume ownership", vol.MountPath)
		}
		if err := ValidateVolumeName(vol.Name); err != nil {
			return fmt.Errorf("volume ownership: %w", err)
		}
		initMounts = append(initMounts, mount.Mount{
			Type:   mount.TypeVolume,
			Source: vol.Name,
			Target: vol.MountPath,
		})
		mountPaths = append(mountPaths, vol.MountPath)
	}

	cmd := make([]string, 0, 3+len(mountPaths))
	cmd = append(cmd, `user="$1"; shift; chown -R -- "$user" "$@"`, "--", imgUser)
	cmd = append(cmd, mountPaths...)
	initName := uniqueInitContainerName()

	// The init container runs the customer's image as root, so sandbox it at
	// least as tightly as the service itself: no network, only the
	// capabilities chown needs, no privilege escalation, bounded resources and
	// runtime, and never restarted.
	ctx, cancel := context.WithTimeout(ctx, volumeInitTimeout)
	defer cancel()

	resp, err := m.createContainer(ctx, &container.Config{
		Image:           imageName,
		Entrypoint:      []string{"/bin/sh", "-c"},
		Cmd:             cmd,
		User:            "root",
		NetworkDisabled: true,
	}, volumeInitHostConfig(initMounts), nil, initName)
	if err != nil {
		fmt.Printf("Warning: failed to create volume init container: %v\n", err)
		return nil
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		_ = m.forceRemoveContainer(cleanupCtx, resp.ID)
	}()

	if err := m.StartContainer(ctx, resp.ID); err != nil {
		fmt.Printf("Warning: failed to start volume init container: %v\n", err)
		return nil
	}

	// Wait for the init container to finish, honoring ctx cancellation
	wait := m.cli.ContainerWait(ctx, resp.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	exitCode, waitErr := waitContainerChannels(ctx, wait.Result, wait.Error)
	if waitErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Printf("Warning: volume init container error: %v\n", waitErr)
	} else if exitCode != 0 {
		fmt.Printf("Warning: volume init container exited with code %d\n", exitCode)
	}

	fmt.Printf("Volume ownership fixed for user %s on %d mount(s)\n", imgUser, len(volumes))
	return nil
}

// RemoveVolume removes a named Docker volume by name. A volume that does not
// exist counts as removed.
func (m *Manager) RemoveVolume(ctx context.Context, name string) error {
	if _, err := m.cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	return nil
}

// VolumeUsage holds the name and disk consumption of a single Docker volume.
type VolumeUsage struct {
	Name      string
	SizeBytes int64
}

// DiskUsageResult summarises Docker disk consumption by category.
type DiskUsageResult struct {
	ImagesBytes     int64
	BuildCacheBytes int64
	ContainersBytes int64
	Volumes         []VolumeUsage
}

type cleanupArtifact struct {
	ID    string
	Bytes int64
}

type cleanupPlan struct {
	summary           *CleanupSummary
	stoppedContainers []cleanupArtifact
	unusedImages      []cleanupArtifact
}

// DiskUsage calls the Docker /system/df endpoint and returns an aggregate
// breakdown of disk consumed by images, build cache, container writable layers,
// and per-volume sizes.
func (m *Manager) DiskUsage(ctx context.Context) (*DiskUsageResult, error) {
	du, err := m.diskUsage(ctx)
	if err != nil {
		return nil, fmt.Errorf("docker disk usage: %w", err)
	}

	// Use LayersSize for deduplicated total — summing individual image sizes
	// double-counts shared layers and can exceed actual disk usage.
	imagesBytes := du.Images.TotalSize

	var containersBytes int64
	for _, c := range du.Containers.Items {
		containersBytes += c.SizeRw
	}

	var buildCacheBytes int64
	for _, bc := range du.BuildCache.Items {
		buildCacheBytes += bc.Size
	}

	var volumes []VolumeUsage
	for _, v := range du.Volumes.Items {
		size := int64(0)
		if v.UsageData != nil && v.UsageData.Size >= 0 {
			size = v.UsageData.Size
		}
		volumes = append(volumes, VolumeUsage{Name: v.Name, SizeBytes: size})
	}

	return &DiskUsageResult{
		ImagesBytes:     imagesBytes,
		BuildCacheBytes: buildCacheBytes,
		ContainersBytes: containersBytes,
		Volumes:         volumes,
	}, nil
}

// GetDockerRootUsage returns free/used bytes for the filesystem backing
// Docker's storage root (e.g. /var/lib/docker).
func (m *Manager) GetDockerRootUsage(ctx context.Context) (*DockerRootUsage, error) {
	info, err := m.cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return nil, fmt.Errorf("docker info: %w", err)
	}
	dockerRoot := info.Info.DockerRootDir
	if dockerRoot == "" {
		dockerRoot = "/var/lib/docker"
	}

	usage, err := disk.Usage(dockerRoot)
	if err != nil {
		return nil, fmt.Errorf("disk usage for %s: %w", dockerRoot, err)
	}

	return &DockerRootUsage{
		DockerRootDir: dockerRoot,
		TotalBytes:    usage.Total,
		UsedBytes:     usage.Used,
		FreeBytes:     usage.Free,
	}, nil
}

// EstimateImageSize returns a best-effort byte estimate for an upcoming
// image pull/build. Zero means no estimate was available.
func (m *Manager) EstimateImageSize(ctx context.Context, imageRef, serviceSlug string) (int64, error) {
	best := int64(0)

	if imageRef != "" {
		inspect, err := m.cli.ImageInspect(ctx, imageRef)
		if err == nil && inspect.Size > best {
			best = inspect.Size
		}
	}

	if serviceSlug == "" {
		return best, nil
	}

	images, err := m.listImages(ctx)
	if err != nil {
		return best, fmt.Errorf("listing images: %w", err)
	}

	tagPrefix := fmt.Sprintf("clank-%s:", serviceSlug)
	for _, img := range images {
		for _, tag := range img.RepoTags {
			if strings.HasPrefix(tag, tagPrefix) && img.Size > best {
				best = img.Size
			}
		}
	}

	return best, nil
}

func ownershipFromLabels(labels map[string]string, imageArtifact bool) ArtifactOwnership {
	ownership := ArtifactOwnership{
		Managed:           labels["clank.managed"] == "true",
		OwnershipVersion:  labels["clank.ownership_version"],
		ArtifactType:      labels["clank.artifact_type"],
		DeploymentID:      labels["clank.deployment_id"],
		ServiceID:         labels["clank.service_id"],
		ServiceSlug:       labels["clank.service_slug"],
		ProjectID:         labels["clank.project_id"],
		RetentionCanaryID: labels["clank.retention_canary_id"],
	}
	validType := ownership.ArtifactType == "service_container"
	if imageArtifact {
		validType = ownership.ArtifactType == "service_image" ||
			ownership.ArtifactType == "preview_image"
	}
	ownership.ProspectivelyOwned = ownership.Managed &&
		ownership.OwnershipVersion == "1" &&
		validType &&
		ownership.DeploymentID != "" &&
		ownership.ServiceSlug != ""
	return ownership
}

func buildDockerArtifactInventory(du client.DiskUsageResult, maxItems int) *DockerArtifactInventory {
	if maxItems < 0 {
		maxItems = 0
	}
	containersByImage := make(map[string][]string)
	runningImageIDs := make(map[string]struct{})
	containers := make([]ContainerInventoryItem, 0, len(du.Containers.Items))
	for _, item := range du.Containers.Items {
		if item.ID == "" {
			continue
		}
		if item.ImageID != "" {
			containersByImage[item.ImageID] = append(containersByImage[item.ImageID], item.ID)
			if item.State == "running" {
				runningImageIDs[item.ImageID] = struct{}{}
			}
		}
		size := item.SizeRw
		if size < 0 {
			size = 0
		}
		names := append([]string{}, item.Names...)
		sort.Strings(names)
		containers = append(containers, ContainerInventoryItem{
			ID:          item.ID,
			Names:       names,
			State:       string(item.State),
			ImageID:     item.ImageID,
			ImageRef:    item.Image,
			SizeRWBytes: size,
			Ownership:   ownershipFromLabels(item.Labels, false),
		})
	}

	images := make([]ImageInventoryItem, 0, len(du.Images.Items))
	for _, item := range du.Images.Items {
		if item.ID == "" {
			continue
		}
		size := item.Size
		if size < 0 {
			size = 0
		}
		created := item.Created
		if created < 0 {
			created = 0
		}
		tags := append([]string{}, item.RepoTags...)
		digests := append([]string{}, item.RepoDigests...)
		containerIDs := append([]string{}, containersByImage[item.ID]...)
		sort.Strings(tags)
		sort.Strings(digests)
		sort.Strings(containerIDs)
		_, running := runningImageIDs[item.ID]
		images = append(images, ImageInventoryItem{
			ID:                      item.ID,
			RepoTags:                tags,
			RepoDigests:             digests,
			SizeBytes:               size,
			CreatedUnix:             created,
			ContainerIDs:            containerIDs,
			InUseByRunningContainer: running,
			Ownership:               ownershipFromLabels(item.Labels, true),
		})
	}

	sort.Slice(images, func(i, j int) bool { return images[i].ID < images[j].ID })
	sort.Slice(containers, func(i, j int) bool { return containers[i].ID < containers[j].ID })
	inventory := &DockerArtifactInventory{
		Version:        artifactInventoryVersion,
		Complete:       len(images) <= maxItems && len(containers) <= maxItems,
		ImageCount:     len(images),
		ContainerCount: len(containers),
	}
	if len(images) > maxItems {
		images = images[:maxItems]
	}
	if len(containers) > maxItems {
		containers = containers[:maxItems]
	}
	inventory.Images = images
	inventory.Containers = containers
	return inventory
}

func (m *Manager) computeCleanupPlan(ctx context.Context, protectedImageRefs []string) (*cleanupPlan, error) {
	protected := make(map[string]struct{}, len(protectedImageRefs))
	for _, ref := range protectedImageRefs {
		if ref != "" {
			protected[ref] = struct{}{}
		}
	}

	du, err := m.diskUsage(ctx)
	if err != nil {
		return nil, fmt.Errorf("docker disk usage: %w", err)
	}

	runningImageIDs := make(map[string]struct{})
	stoppedContainers := make([]cleanupArtifact, 0)
	stoppedBytes := int64(0)
	for _, c := range du.Containers.Items {
		if c.State == "running" {
			if c.ImageID != "" {
				runningImageIDs[c.ImageID] = struct{}{}
			}
			continue
		}
		if c.ID != "" {
			stoppedContainers = append(stoppedContainers, cleanupArtifact{
				ID:    c.ID,
				Bytes: c.SizeRw,
			})
		}
		if c.SizeRw > 0 {
			stoppedBytes += c.SizeRw
		}
	}

	unusedImages := make([]cleanupArtifact, 0)
	unusedBytes := int64(0)
	danglingCount := 0
	danglingBytes := int64(0)
	for _, img := range du.Images.Items {
		if _, inUse := runningImageIDs[img.ID]; inUse {
			continue
		}

		refs := make([]string, 0, len(img.RepoTags)+len(img.RepoDigests))
		for _, tag := range img.RepoTags {
			if tag != "" && tag != "<none>:<none>" {
				refs = append(refs, tag)
			}
		}
		for _, digest := range img.RepoDigests {
			if digest != "" && digest != "<none>@<none>" {
				refs = append(refs, digest)
			}
		}

		if len(refs) == 0 {
			danglingCount++
			if img.Size > 0 {
				danglingBytes += img.Size
			}
			continue
		}

		skip := false
		for _, ref := range refs {
			if _, ok := protected[ref]; ok {
				skip = true
				break
			}
		}
		if skip {
			continue
		}

		ref := refs[0]
		unusedImages = append(unusedImages, cleanupArtifact{
			ID:    ref,
			Bytes: img.Size,
		})
		if img.Size > 0 {
			unusedBytes += img.Size
		}
	}

	buildCacheCount := 0
	buildCacheBytes := int64(0)
	for _, entry := range du.BuildCache.Items {
		if entry.InUse {
			continue
		}
		buildCacheCount++
		if entry.Size > 0 {
			buildCacheBytes += entry.Size
		}
	}

	return &cleanupPlan{
		summary: &CleanupSummary{
			ProtectedImageRefs: sortedKeys(protected),
			StoppedContainers: CleanupSection{
				Count:            len(stoppedContainers),
				ReclaimableBytes: stoppedBytes,
			},
			UnusedImages: CleanupSection{
				Count:            len(unusedImages),
				ReclaimableBytes: unusedBytes,
			},
			BuildCache: CleanupSection{
				Count:            buildCacheCount + danglingCount,
				ReclaimableBytes: buildCacheBytes + danglingBytes,
			},
			ReclaimableBytes: stoppedBytes + unusedBytes + buildCacheBytes + danglingBytes,
			Inventory:        buildDockerArtifactInventory(du, artifactInventoryMaxItems),
		},
		stoppedContainers: stoppedContainers,
		unusedImages:      unusedImages,
	}, nil
}

// PreviewCleanup returns a dry-run summary of reclaimable Docker artifacts.
func (m *Manager) PreviewCleanup(ctx context.Context, protectedImageRefs []string) (*CleanupSummary, error) {
	plan, err := m.computeCleanupPlan(ctx, protectedImageRefs)
	if err != nil {
		return nil, err
	}
	summary := *plan.summary
	return &summary, nil
}

// PruneBuildCache prunes unused BuildKit cache entries, keeping up to
// keepStorageBytes of cache storage.
func (m *Manager) PruneBuildCache(ctx context.Context, keepStorageBytes int64) (int64, error) {
	if m.cli == nil {
		return 0, fmt.Errorf("docker client not initialized")
	}
	// BuildCachePrune names the limit for the API version it knows so far. Before
	// a first request that is the newest one, and Docker older than v28 would
	// ignore the limit and drop the whole cache.
	if keepStorageBytes > 0 {
		if _, err := m.cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
			return 0, fmt.Errorf("pruning build cache: %w", err)
		}
	}
	pruned, err := m.cli.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		ReservedSpace: keepStorageBytes,
	})
	if err != nil {
		return 0, fmt.Errorf("pruning build cache: %w", err)
	}
	return int64(pruned.Report.SpaceReclaimed), nil
}

// ApplyCleanup performs safe, ownership-aware Docker cleanup: it removes only
// unreferenced Clank-built service images (clank-*) not in protectedImageRefs,
// and prunes unused BuildKit cache. Never removes running/stopped containers,
// non-clank images, or volumes.
func (m *Manager) ApplyCleanup(ctx context.Context, protectedImageRefs []string) (*CleanupSummary, error) {
	if m.cli == nil {
		return nil, fmt.Errorf("docker client not initialized")
	}

	plan, err := m.computeCleanupPlan(ctx, protectedImageRefs)
	if err != nil {
		return nil, err
	}

	var reclaimed int64
	removedImages := 0
	for _, img := range plan.unusedImages {
		if !strings.HasPrefix(img.ID, "clank-") {
			continue
		}
		if _, rmErr := m.cli.ImageRemove(ctx, img.ID, client.ImageRemoveOptions{}); rmErr != nil {
			log.Printf("[cleanup] Skipping image %s: %v", img.ID, rmErr)
			continue
		}
		removedImages++
		if img.Bytes > 0 {
			reclaimed += img.Bytes
		}
	}

	if bcReclaimed, bcErr := m.PruneBuildCache(ctx, 0); bcErr != nil {
		log.Printf("[cleanup] Build cache prune warning: %v", bcErr)
	} else if bcReclaimed > 0 {
		reclaimed += bcReclaimed
	}

	summary := *plan.summary
	summary.Applied = true
	summary.ReclaimedBytesActual = reclaimed
	if removedImages > 0 {
		log.Printf("[cleanup] Removed %d unused clank-* image(s), reclaimed %d bytes total", removedImages, reclaimed)
	}
	return &summary, nil
}

func sortedKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
