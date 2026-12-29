package deploy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
	"github.com/clankhost/clank-agent/internal/sysinfo"
	"github.com/moby/moby/api/types/container"
)

// imageHandler defines auto-injection behavior for a known Docker image.
type imageHandler struct {
	name            string
	prefixes        []string
	inject          func(env map[string]string, resolvedURL, pathPrefix string)
	startupRetries  int     // closed-port retries (0 = use default)
	startupInterval int     // seconds between retries (0 = use default)
	minCPU          float64 // minimum CPU cores (0 = no override)
	minMemoryMB     int     // minimum memory in MB (0 = no override)
}

var imageHandlers = []imageHandler{
	{
		name:     "wordpress",
		prefixes: []string{"wordpress:", "library/wordpress:", "docker.io/library/wordpress:"},
		inject:   injectWordPressEnvVars,
	},
	{
		name:            "openclaw",
		prefixes:        []string{"alpine/openclaw:", "openclaw/openclaw:", "ghcr.io/openclaw/openclaw:", "coollabsio/openclaw:"},
		inject:          injectOpenClawEnvVars,
		startupRetries:  12,
		startupInterval: 15, // ~180s total — gateway needs 90-180s depending on CPU
		minCPU:          2.0,
		minMemoryMB:     4096,
	},
}

// matchesImageHandler returns the first handler whose prefix matches imageTag, or nil.
func matchesImageHandler(imageTag string) *imageHandler {
	tag := strings.ToLower(imageTag)
	for i := range imageHandlers {
		if strings.Contains(tag, "/clank/templates/"+imageHandlers[i].name+":") {
			return &imageHandlers[i]
		}
		for _, prefix := range imageHandlers[i].prefixes {
			if strings.HasPrefix(tag, prefix) {
				return &imageHandlers[i]
			}
		}
	}
	return nil
}

// generateHexToken returns a random hex string of numBytes*2 characters.
func generateHexToken(numBytes int) string {
	b := make([]byte, numBytes)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// dbHealthcheck defines a Docker HEALTHCHECK to inject for known database images.
type dbHealthcheck struct {
	prefixes    []string
	test        []string
	interval    time.Duration
	timeout     time.Duration
	retries     int
	startPeriod time.Duration
}

var dbHealthchecks = []dbHealthcheck{
	{
		prefixes:    []string{"postgres:", "library/postgres:", "docker.io/library/postgres:", "pgvector/pgvector:", "docker.io/pgvector/pgvector:"},
		test:        []string{"CMD-SHELL", "pg_isready -U ${POSTGRES_USER:-postgres}"},
		interval:    3 * time.Second,
		timeout:     3 * time.Second,
		retries:     10,
		startPeriod: 5 * time.Second,
	},
	{
		prefixes:    []string{"mysql:", "library/mysql:", "docker.io/library/mysql:", "mariadb:", "library/mariadb:", "docker.io/library/mariadb:"},
		test:        []string{"CMD-SHELL", "mysqladmin ping -h localhost --silent"},
		interval:    3 * time.Second,
		timeout:     3 * time.Second,
		retries:     10,
		startPeriod: 10 * time.Second,
	},
	{
		prefixes:    []string{"redis:", "library/redis:", "docker.io/library/redis:"},
		test:        []string{"CMD-SHELL", "redis-cli ping | grep -q PONG"},
		interval:    2 * time.Second,
		timeout:     2 * time.Second,
		retries:     5,
		startPeriod: 3 * time.Second,
	},
	{
		prefixes:    []string{"mongo:", "library/mongo:", "docker.io/library/mongo:"},
		test:        []string{"CMD-SHELL", "mongosh --eval 'db.runCommand(\"ping\").ok' --quiet || mongo --eval 'db.runCommand(\"ping\").ok' --quiet"},
		interval:    3 * time.Second,
		timeout:     3 * time.Second,
		retries:     10,
		startPeriod: 10 * time.Second,
	},
}

// matchDBHealthcheck returns the healthcheck config for a known database image, or nil.
func matchDBHealthcheck(imageTag string) *dbHealthcheck {
	tag := strings.ToLower(imageTag)
	// Templates are pulled from Clank's mirror: <registry>/clank/templates/<image>.
	if _, name, ok := strings.Cut(tag, "/clank/templates/"); ok {
		tag = name
	}
	for i := range dbHealthchecks {
		for _, prefix := range dbHealthchecks[i].prefixes {
			if strings.HasPrefix(tag, prefix) {
				return &dbHealthchecks[i]
			}
		}
	}
	return nil
}

const servicesNetwork = "clank-services"

// Default port assigned by the platform when user doesn't specify one.
const platformDefaultPort = 8080

// ProgressFunc is a callback for reporting deploy progress.
type ProgressFunc func(status, message, containerID, containerName string)

// DockerClient defines the Docker operations required by Deployer.
type DockerClient interface {
	EnsureNetwork(ctx context.Context, name string) error
	FindContainerByLabel(ctx context.Context, key, value string) (string, string, error)
	FindAllContainersByLabel(ctx context.Context, key, value string) ([]docker.ContainerRef, error)
	FindContainerByName(ctx context.Context, name string) (string, string, error)
	FindTraefikContainer(ctx context.Context) string
	HasACME(ctx context.Context) (bool, error)
	ReconfigureTraefikACME(ctx context.Context, bindIPs []string) error
	ConnectToNetworkIfNeeded(ctx context.Context, containerID, networkName string) error
	PullImage(ctx context.Context, img string, auth *docker.RegistryAuth, onLog func(string)) error
	InspectImage(ctx context.Context, imageRef string) (*docker.ImageMeta, error)
	GetImageDigest(ctx context.Context, imageRef string) (string, error)
	EnsureVolumeOwnership(ctx context.Context, imageRef string, volumes []docker.VolumeMount) error
	RunContainer(ctx context.Context, opts docker.RunOpts) (string, error)
	InspectContainer(ctx context.Context, containerID string) (*docker.ContainerInspection, error)
	GetContainerIP(ctx context.Context, containerID, networkName string) (string, error)
	GetHealthStatus(ctx context.Context, containerID string) string
	GetStartupLogs(ctx context.Context, containerID string, tailLines int) (string, error)
	StopAndRemove(ctx context.Context, containerID string) error
	VolumeExists(ctx context.Context, name string) (bool, error)
	WaitContainer(ctx context.Context, containerID string) (int64, error)
	FollowOutput(ctx context.Context, containerID string, onLine func(string)) error
}

type serviceImagePruner interface {
	PruneServiceImages(ctx context.Context, slug string, keep int) (int, error)
}

var (
	_ DockerClient       = (*docker.Manager)(nil)
	_ serviceImagePruner = (*docker.Manager)(nil)
)

const (
	defaultKeepServiceImages = 3
	imagePruneTimeout        = 30 * time.Second
)

// pruneOldServiceImages removes old locally-built clank-<slug>:* images after
// a successful cutover, keeping the most recent defaultKeepServiceImages tags.
func (d *Deployer) pruneOldServiceImages(ctx context.Context, slug string) {
	if slug == "" {
		return
	}
	pruner, ok := d.docker.(serviceImagePruner)
	if !ok {
		return
	}
	pruneCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), imagePruneTimeout)
	defer cancel()
	if _, err := pruner.PruneServiceImages(pruneCtx, slug, defaultKeepServiceImages); err != nil {
		log.Printf("Warning: failed to prune old images for %s: %v", slug, err)
	}
}

// Deployer handles container deployment on the agent host.
type Deployer struct {
	docker DockerClient

	// Traefik-ready cutover probe configuration (zero values use production defaults).
	traefikEndpoint     string
	traefikReadyTimeout time.Duration
	traefikPollInterval time.Duration
	traefikHTTPClient   *http.Client

	// Optional test overrides for startup/cutover waits (zero = 2s default, negative = skip).
	crashCheckDelay time.Duration
	// startupProbeInterval is how often a starting app is checked (default 1s).
	startupProbeInterval time.Duration
	cutoverDelay    time.Duration
}

const (
	defaultTraefikEndpoint     = "http://127.0.0.1:80"
	defaultTraefikReadyTimeout = 10 * time.Second
	defaultTraefikPollInterval = 500 * time.Millisecond
)

// NewDeployer creates a Deployer with the given Docker manager.
func NewDeployer(dm *docker.Manager) *Deployer {
	var dc DockerClient
	if dm != nil {
		dc = dm
	}
	return &Deployer{docker: dc}
}

// EndpointInfo mirrors the proto EndpointInfo for deploy-time label generation.
type EndpointInfo struct {
	EndpointID string
	Provider   string
	Hostname   string
	PathPrefix string
	TLSMode    string
}

// DeployOpts configures a deployment.
type DeployOpts struct {
	DeploymentID     string
	ServiceSlug      string
	ImageTag         string
	Env              map[string]string
	Port             int
	Domains          []string
	Endpoints        []EndpointInfo
	HealthCheckPath  string
	HealthConfig     HealthConfig
	CPULimit         float64
	MemoryLimitMB    int
	ProjectNetwork   string
	LANIPs           []string             // Agent LAN IPs for sslip.io routing
	Volumes          []docker.VolumeMount // Persistent volume mounts
	ContainerCommand []string             // Docker CMD override from the API
	CompanionSlugs   []string             // Companion service slugs to wait for before starting
	RegistryAuth     *docker.RegistryAuth // Auth for registry pulls (ADR-006)
	// Private marks a service that must not be reachable through the agent's
	// Traefik unless a domain or endpoint is configured. The control plane can
	// also set it with the __CLANK_PRIVATE control env var.
	Private bool
	OnLog   func(string) // Optional: streams deploy log lines to UI

	// PreDeployCommand runs once, before any running container is touched.
	// Its failure ends the deploy. Empty means none.
	PreDeployCommand string
	PreDeployTimeout time.Duration
}

// HealthConfig mirrors the proto HealthCheckConfig.
type HealthConfig struct {
	Path                string
	TimeoutSeconds      int
	Retries             int
	IntervalSeconds     int
	StartupGraceSeconds int
}

// DeployResult holds introspection data collected during deployment.
// Always returned (even partial on failure) so the caller can report
// startup logs, port info, etc. back to the control plane.
type DeployResult struct {
	ImageMeta     *docker.ImageMeta
	Inspection    *docker.ContainerInspection
	StartupLogs   string
	Ports         []docker.DiscoveredPort
	EffectivePort int
	IsHTTP        bool   // whether the primary port speaks HTTP
	ImageDigest   string // sha256 digest of the deployed image
}

var safeDomainRe = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.\-]*[a-zA-Z0-9])?$`)

// waitForCompanions blocks until all companion containers are running and healthy.
// Polls every 3s, times out after 120s. Returns nil if all companions are ready.
// When projectNetwork is non-empty, only matches companions on the same project
// network (falling back to legacy containers that lack clank.project_network).
func (d *Deployer) waitForCompanions(ctx context.Context, slugs []string, projectNetwork string, onProgress ProgressFunc, onLog func(string)) error {
	if len(slugs) == 0 {
		return nil
	}

	const pollInterval = 3 * time.Second
	const timeout = 120 * time.Second
	deadline := time.Now().Add(timeout)

	onProgress("deploying", fmt.Sprintf("Waiting for %d companion service(s) to start...", len(slugs)), "", "")
	if onLog != nil {
		onLog(fmt.Sprintf("Waiting for companion services: %v", slugs))
	}

	for {
		allReady := true
		for _, slug := range slugs {
			var id string
			if projectNetwork != "" {
				candidates, err := d.docker.FindAllContainersByLabel(ctx, "clank.service_slug", slug)
				if err == nil {
					var legacyID string
					for _, c := range candidates {
						if c.State != "running" {
							continue
						}
						candNet := c.Labels["clank.project_network"]
						if candNet == projectNetwork {
							id = c.ID
							break
						}
						if candNet == "" && legacyID == "" {
							legacyID = c.ID
						}
					}
					if id == "" {
						id = legacyID
					}
				}
			} else {
				foundID, _, err := d.docker.FindContainerByLabel(ctx, "clank.service_slug", slug)
				if err == nil {
					id = foundID
				}
			}

			if id == "" {
				allReady = false
				continue
			}

			// Container is running — check Docker HEALTHCHECK if present
			health := d.docker.GetHealthStatus(ctx, id)
			if health == "starting" || health == "unhealthy" {
				allReady = false
				continue
			}
			// health == "" (no healthcheck) or "healthy" → ready
		}

		if allReady {
			msg := fmt.Sprintf("All %d companion service(s) are ready", len(slugs))
			onProgress("deploying", msg, "", "")
			if onLog != nil {
				onLog(msg)
			}
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("companion services %v did not become ready within %s", slugs, timeout)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// traefikNamespace returns a deterministic, project-scoped prefix for container
// names and Traefik router/service/middleware names so services with the same
// slug in different projects never collide on the same agent host.
func traefikNamespace(projectNetwork, serviceSlug, serviceID string) string {
	if strings.HasPrefix(projectNetwork, "clank-project-") {
		projSlug := strings.TrimPrefix(projectNetwork, "clank-project-")
		if projSlug != "" {
			return fmt.Sprintf("clank-%s-%s", projSlug, serviceSlug)
		}
	}
	if serviceID != "" {
		return fmt.Sprintf("clank-%s-%s", serviceSlug, shortID(serviceID, 8))
	}
	return "clank-" + serviceSlug
}

func needsTraefikACME(endpoints []EndpointInfo) bool {
	for _, ep := range endpoints {
		if ep.Provider == "public_direct" || ep.TLSMode == "lets_encrypt_http01" {
			return true
		}
	}
	return false
}

// EnsureTraefikACME ensures clank-traefik is running with Let's Encrypt ACME
// flags and /acme mount, reconfiguring it if missing.
func (d *Deployer) EnsureTraefikACME(ctx context.Context) error {
	if d.docker == nil {
		return nil
	}
	hasACME, err := d.docker.HasACME(ctx)
	if err != nil {
		return fmt.Errorf("checking traefik ACME configuration: %w", err)
	}
	if hasACME {
		return nil
	}
	log.Printf("Traefik is missing ACME configuration — reconfiguring...")
	bindIPs := sysinfo.CollectNetworkInfo().TraefikBindIPs()
	if err := d.docker.ReconfigureTraefikACME(ctx, bindIPs); err != nil {
		return fmt.Errorf("reconfiguring traefik for ACME: %w", err)
	}
	return nil
}

// ensureTraefikOnProjectNetwork looks up the current clank-traefik container
// fresh and attaches it to projectNetwork if needed.
func (d *Deployer) ensureTraefikOnProjectNetwork(ctx context.Context, projectNetwork string) {
	if projectNetwork == "" || d.docker == nil {
		return
	}
	traefikID := d.docker.FindTraefikContainer(ctx)
	if traefikID == "" {
		log.Printf("Warning: clank-traefik not found — cannot connect to project network %s", projectNetwork)
		return
	}
	if err := d.docker.ConnectToNetworkIfNeeded(ctx, traefikID, projectNetwork); err != nil {
		log.Printf("Warning: failed to connect Traefik to network %s: %v", projectNetwork, err)
	} else {
		log.Printf("Traefik connected to project network %s", projectNetwork)
	}
}

// prepareTraefikForRouting reconciles Traefik ACME (when TLS endpoints require
// it) and attaches the fresh clank-traefik container to the project network
// before route-readiness probes run.
func (d *Deployer) prepareTraefikForRouting(ctx context.Context, opts DeployOpts) {
	if needsTraefikACME(opts.Endpoints) {
		if err := d.EnsureTraefikACME(ctx); err != nil {
			log.Printf("Warning: failed to ensure Traefik ACME: %v", err)
		}
	}
	d.ensureTraefikOnProjectNetwork(ctx, opts.ProjectNetwork)
}

// shouldBlueGreen returns true when a deploy can safely run both old and new
// containers in parallel (explicit health check path, no shared volumes).
func shouldBlueGreen(opts DeployOpts) bool {
	return opts.HealthConfig.Path != "" && len(opts.Volumes) == 0
}

const (
	minReplicas = 1
	maxReplicas = 10
)

// extractControlEnvAndSanitize parses internal __CLANK_* control keys
// (__CLANK_REPLICAS default 1 clamped to 1..10, and __CLANK_SERVICE_ID)
// and returns a fresh environment map with all internal __CLANK_* keys
// stripped so they never leak into runtime containers.
func extractControlEnvAndSanitize(rawEnv map[string]string) (int, string, map[string]string) {
	replicas := minReplicas
	serviceID := ""
	if rawEnv != nil {
		if raw, ok := rawEnv["__CLANK_REPLICAS"]; ok {
			if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
				if n < minReplicas {
					n = minReplicas
				} else if n > maxReplicas {
					n = maxReplicas
				}
				replicas = n
			}
		}
		if raw, ok := rawEnv["__CLANK_SERVICE_ID"]; ok {
			serviceID = strings.TrimSpace(raw)
		}
	}

	cleanEnv := make(map[string]string, len(rawEnv))
	for k, v := range rawEnv {
		if strings.HasPrefix(strings.ToUpper(k), "__CLANK_") {
			continue
		}
		cleanEnv[k] = v
	}
	return replicas, serviceID, cleanEnv
}

const (
	rollbackTimeout = 30 * time.Second // removing one new container
	sweepTimeout    = 2 * time.Minute  // removing all old containers
)

// removeNewContainer removes a container that was started by a deploy which did
// not succeed. It works even if ctx is what ended the deploy: otherwise the
// unverified container would keep sharing traffic with the current version.
func (d *Deployer) removeNewContainer(ctx context.Context, id, name string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	log.Printf("Rolling back new container %s (%s)", name, shortID(id, 12))
	if err := d.docker.StopAndRemove(ctx, id); err != nil {
		log.Printf("Warning: failed to remove new container %s: %v", name, err)
	}
}

// autoVolumeName picks the Docker volume for a path the image declares as
// VOLUME. New names are scoped to the project; older agents used only the
// service slug, so a volume under that name is kept if it holds this service's
// data. existing are all containers with the service's slug, in any project.
func (d *Deployer) autoVolumeName(ctx context.Context, existing []docker.ContainerRef, ns, serviceID string, opts DeployOpts, volPath string) (string, error) {
	suffix := "-vol-" + strings.ReplaceAll(strings.TrimPrefix(volPath, "/"), "/", "-")
	scoped := ns + suffix
	legacy := "clank-" + opts.ServiceSlug + suffix
	if scoped == legacy {
		return scoped, nil
	}

	// What the service's own containers mount is authoritative.
	legacyTaken := false
	for _, c := range existing {
		own := containerBelongsToService(c, serviceID, opts.ProjectNetwork)
		for _, v := range c.Volumes {
			if own && v.MountPath == volPath && (v.Name == scoped || v.Name == legacy) {
				return v.Name, nil
			}
			if !own && v.Name == legacy {
				legacyTaken = true
			}
		}
	}
	if legacyTaken {
		return scoped, nil
	}

	// No container left to ask, e.g. after a failed recreate. Prefer the scoped
	// volume, but never silently start empty next to unclaimed legacy data.
	for _, name := range []string{scoped, legacy} {
		exists, err := d.docker.VolumeExists(ctx, name)
		if err != nil {
			return "", err
		}
		if exists {
			return name, nil
		}
	}
	return scoped, nil
}

// BelongsToService reports whether a container with these labels belongs to the
// given service. See containerBelongsToService.
func BelongsToService(labels map[string]string, serviceID, projectNetwork string) bool {
	return containerBelongsToService(docker.ContainerRef{Labels: labels}, serviceID, projectNetwork)
}

// containerBelongsToService reports whether a candidate container (already
// matched by clank.service_slug) belongs to the deploying service/project and
// is safe to sweep. Containers belonging to a different clank.service_id (or
// legacy containers on a different clank.project_network) are skipped so two
// projects sharing a service slug on the same agent host never kill each other.
func containerBelongsToService(c docker.ContainerRef, serviceID, projectNetwork string) bool {
	if serviceID != "" {
		if candServiceID := c.Labels["clank.service_id"]; candServiceID != "" {
			return candServiceID == serviceID
		}
		// Legacy pre-v0.6.83 container without clank.service_id:
		// guard by project_network if present, otherwise sweep for seamless upgrade.
		if candNet := c.Labels["clank.project_network"]; candNet != "" && candNet != projectNetwork {
			return false
		}
		return true
	}
	if projectNetwork != "" {
		if candNet := c.Labels["clank.project_network"]; candNet != "" && candNet != projectNetwork {
			return false
		}
	}
	return true
}

// sweepStaleContainers stops and removes all containers belonging to this
// service (matching clank.service_slug=<serviceSlug> and scoped by serviceID /
// projectNetwork) except keepContainerID (when non-empty).
// Returns the number of stale containers removed.
func (d *Deployer) sweepStaleContainers(ctx context.Context, serviceSlug, serviceID, projectNetwork, keepContainerID string) int {
	var keepIDs map[string]struct{}
	if keepContainerID != "" {
		keepIDs = map[string]struct{}{keepContainerID: {}}
	}
	return d.sweepStaleContainersExcept(ctx, serviceSlug, serviceID, projectNetwork, keepIDs)
}

// sweepStaleContainersExcept stops and removes all containers belonging to this
// service (matching clank.service_slug=<serviceSlug> and scoped by serviceID /
// projectNetwork) whose ID is not in keepIDs. It runs to completion even if ctx
// ends: the new version is already verified, and stopping halfway would leave
// both versions serving.
// Returns the number of stale containers removed.
func (d *Deployer) sweepStaleContainersExcept(ctx context.Context, serviceSlug, serviceID, projectNetwork string, keepIDs map[string]struct{}) int {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepTimeout)
	defer cancel()
	containers, err := d.docker.FindAllContainersByLabel(ctx, "clank.service_slug", serviceSlug)
	if err != nil {
		log.Printf("Warning: could not list containers for stale cleanup (%s): %v", serviceSlug, err)
		return 0
	}

	removed := 0
	for _, c := range containers {
		if _, keep := keepIDs[c.ID]; keep {
			continue
		}
		if !containerBelongsToService(c, serviceID, projectNetwork) {
			log.Printf("Skipping container %s (%s) during sweep for %s: belongs to another service/project (service_id=%q, project_network=%q)",
				c.Name, shortID(c.ID, 12), serviceSlug, c.Labels["clank.service_id"], c.Labels["clank.project_network"])
			continue
		}
		log.Printf("Stopping stale container %s (%s) for service %s", c.Name, shortID(c.ID, 12), serviceSlug)
		if stopErr := d.docker.StopAndRemove(ctx, c.ID); stopErr != nil {
			log.Printf("Warning: failed to remove stale container %s (%s): %v", c.Name, shortID(c.ID, 12), stopErr)
			continue
		}
		removed++
	}
	log.Printf("Cleaned up %d stale container(s) for service %s", removed, serviceSlug)
	return removed
}

// Deploy starts a container with Traefik labels and runs health checks.
// Returns a DeployResult (always non-nil, even on error) and an error.
func (d *Deployer) Deploy(ctx context.Context, opts DeployOpts, onProgress ProgressFunc) (*DeployResult, error) {
	result := &DeployResult{EffectivePort: opts.Port}
	onProgress("deploying", "Starting deployment...", "", "")

	// Extract internal control env vars (__CLANK_REPLICAS, __CLANK_SERVICE_ID,
	// __CLANK_PRIVATE) and strip all __CLANK_* keys so they never leak into
	// runtime containers.
	private := opts.Private || controlEnvBool(opts.Env, "__CLANK_PRIVATE")
	replicas, serviceID, cleanEnv := extractControlEnvAndSanitize(opts.Env)
	opts.Env = cleanEnv

	// Validate control-plane inputs that end up in probe URLs, Traefik rules
	// and volume mounts before anything is pulled, created or mounted.
	healthPath, err := normalizeHealthCheckPath(opts.HealthConfig.Path)
	if err != nil {
		return result, fmt.Errorf("invalid health check path: %w", err)
	}
	opts.HealthConfig.Path = healthPath
	opts.Endpoints = sanitizeEndpoints(opts.Endpoints, opts.OnLog)
	for _, v := range opts.Volumes {
		if err := docker.ValidateVolumeName(v.Name); err != nil {
			return result, err
		}
	}

	// Determine which network to start the container on.
	primaryNetwork := opts.ProjectNetwork
	if primaryNetwork == "" {
		primaryNetwork = servicesNetwork
	}

	if err := d.docker.EnsureNetwork(ctx, primaryNetwork); err != nil {
		return result, fmt.Errorf("ensuring network: %w", err)
	}

	// Find all existing containers for this service (running and stopped),
	// scoped by clank.service_id / clank.project_network so another project's
	// container with the same slug is never touched.
	// Blue-green: keep old containers running until new passes health checks.
	// Multi-replica deploys always keep old containers running until all new replicas are healthy.
	// Recreate: stop & remove ALL old containers right before starting the new one
	// (databases, volumes, no health path).
	allSlugContainers, err := d.docker.FindAllContainersByLabel(ctx, "clank.service_slug", opts.ServiceSlug)
	if err != nil {
		log.Printf("Warning: could not search for old containers: %v", err)
	}
	var oldContainers []docker.ContainerRef
	for _, c := range allSlugContainers {
		if containerBelongsToService(c, serviceID, opts.ProjectNetwork) {
			oldContainers = append(oldContainers, c)
		}
	}

	// Pull image if not locally built
	if opts.ImageTag != "" && !strings.HasPrefix(opts.ImageTag, "clank-") {
		if opts.OnLog != nil {
			opts.OnLog(fmt.Sprintf("Pulling image %s...", opts.ImageTag))
		}
		if err := d.docker.PullImage(ctx, opts.ImageTag, opts.RegistryAuth, func(msg string) {
			log.Printf("  [pull] %s", msg)
			if opts.OnLog != nil {
				opts.OnLog(msg)
			}
		}); err != nil {
			return result, fmt.Errorf("pulling image: %w", err)
		}
		if opts.OnLog != nil {
			opts.OnLog("Image pulled successfully")
		}
	}

	// === Phase A: Image introspection (best-effort) ===
	imageMeta, err := d.docker.InspectImage(ctx, opts.ImageTag)
	if err != nil {
		if len(oldContainers) > 0 && replicas == 1 && !shouldBlueGreen(opts) {
			// The image may not exist locally; don't trade a running service for it.
			return result, fmt.Errorf("inspecting image %s (current version left running): %w", opts.ImageTag, err)
		}
		log.Printf("Warning: image introspection failed: %v", err)
	} else {
		result.ImageMeta = imageMeta
		log.Printf("Image introspection: EXPOSE=%v CMD=%v", imageMeta.ExposedPorts, imageMeta.Cmd)
	}

	// === Phase D: Port auto-fill ===
	// If the user kept the platform default (8080) and the image EXPOSEs exactly one
	// different port, auto-fill to the image port.
	effectivePort := opts.Port
	if effectivePort == platformDefaultPort && imageMeta != nil && len(imageMeta.ExposedPorts) == 1 {
		exposed := imageMeta.ExposedPorts[0]
		if exposed != platformDefaultPort {
			log.Printf("Auto-filled port from image EXPOSE: %d (was default %d)", exposed, platformDefaultPort)
			effectivePort = exposed
		}
	}
	result.EffectivePort = effectivePort

	// Project-scoped namespace for container names, auto-detected volumes and
	// Traefik routers/services/middlewares.
	ns := traefikNamespace(opts.ProjectNetwork, opts.ServiceSlug, serviceID)

	// === Volume auto-detection from image VOLUME directives ===
	// If the image declares VOLUME paths that aren't already covered by
	// explicit volume config from the API, create deterministically-named
	// volumes so data persists across redeploys.
	if imageMeta != nil && len(imageMeta.Volumes) > 0 {
		configuredPaths := make(map[string]bool, len(opts.Volumes))
		for _, v := range opts.Volumes {
			configuredPaths[v.MountPath] = true
		}
		for _, volPath := range imageMeta.Volumes {
			if configuredPaths[volPath] {
				continue
			}
			if !docker.IsValidMountPath(volPath) {
				log.Printf("Skipping auto-detected volume at blocked path: %s", volPath)
				continue
			}
			volName, err := d.autoVolumeName(ctx, allSlugContainers, ns, serviceID, opts, volPath)
			if err != nil {
				return result, fmt.Errorf("choosing volume for %s: %w", volPath, err)
			}
			opts.Volumes = append(opts.Volumes, docker.VolumeMount{
				Name:      volName,
				MountPath: volPath,
			})
			log.Printf("Auto-detected volume: %s -> %s", volName, volPath)
		}
	}

	// Containers must never share a volume, neither replicas with each other nor
	// a new version with the old one. Only now are all volumes known.
	if replicas > 1 && len(opts.Volumes) > 0 {
		return result, fmt.Errorf("cannot run %d replicas: the service stores data in a volume at %s, which replicas would corrupt by sharing — set replicas to 1",
			replicas, opts.Volumes[0].MountPath)
	}
	useBlueGreen := (replicas > 1 || shouldBlueGreen(opts)) && len(oldContainers) > 0

	// Recreate deploys leave the old containers alone until everything that can
	// fail (pull, inspect, companions, volume prep) is done; see below.
	recreate := len(oldContainers) > 0 && !useBlueGreen
	if useBlueGreen {
		log.Printf("Blue-green deploy: %d existing container(s) stay up until new passes health checks", len(oldContainers))
		onProgress("deploying", "Starting new container (current version remains active)", "", "")
	}

	// Generate Traefik labels using the effective port.
	// isHTTP defaults to true (assume HTTP until probing proves otherwise).
	isHTTP := true
	labels := generateTraefikLabelsWithNamespace(ns, opts.DeploymentID, opts.ServiceSlug, opts.Domains, effectivePort, opts.Endpoints, opts.LANIPs, isHTTP, opts.HealthConfig.Path)
	if private && !hasRoutableHost(opts.Domains, opts.Endpoints) {
		// No domain or endpoint: don't publish the default sslip.io/localhost
		// routes for a private service.
		log.Printf("Service %s is private with no domain or endpoint — Traefik routing disabled", opts.ServiceSlug)
		disableTraefikRouting(labels)
	}

	// Tell Traefik which network to use for reaching this container and tag
	// service/project ownership labels for project-scoped container sweeps.
	if opts.ProjectNetwork != "" {
		if labels["traefik.enable"] == "true" {
			labels["traefik.docker.network"] = opts.ProjectNetwork
		}
		labels["clank.project_network"] = opts.ProjectNetwork
	}
	if serviceID != "" {
		labels["clank.service_id"] = serviceID
	}

	// The image's own traefik.*/clank.* LABELs are overridden at container
	// creation (docker.Manager.RunContainer); tell the user when that happens.
	if imageMeta != nil {
		if inherited := docker.InheritedReservedLabels(imageMeta.Labels, labels); len(inherited) > 0 {
			msg := fmt.Sprintf("Ignoring %d traefik/clank label(s) set by the image (%s); routing is controlled by Clank only", len(inherited), strings.Join(inherited, ", "))
			log.Print(msg)
			if opts.OnLog != nil {
				opts.OnLog(msg)
			}
		}
	}

	// Container name
	containerName := fmt.Sprintf("%s-%s", ns, shortID(opts.DeploymentID, 8))

	// Auto-inject endpoint-aware env vars (base path, image-specific config).
	// Runs BEFORE CMD extraction so image handlers can provide default CMDs.
	if opts.Env == nil {
		opts.Env = make(map[string]string)
	}
	injectEndpointEnvVars(opts.Env, opts.ImageTag, opts.Endpoints)

	// Image handlers can specify minimum resource requirements. Upgrade
	// opts when the handler needs more than the API-supplied defaults.
	cpuLimit := opts.CPULimit
	memoryLimitMB := opts.MemoryLimitMB
	if handler := matchesImageHandler(opts.ImageTag); handler != nil {
		if handler.minCPU > 0 && handler.minCPU > cpuLimit {
			log.Printf("Upgrading CPU limit from %.1f to %.1f for %s handler", cpuLimit, handler.minCPU, handler.name)
			cpuLimit = handler.minCPU
		}
		if handler.minMemoryMB > 0 && handler.minMemoryMB > memoryLimitMB {
			log.Printf("Upgrading memory limit from %dMB to %dMB for %s handler", memoryLimitMB, handler.minMemoryMB, handler.name)
			memoryLimitMB = handler.minMemoryMB
		}
	}

	// Container command override: proto-level takes precedence, then env var fallback.
	var cmdOverride []string
	var entrypointOverride []string
	if len(opts.ContainerCommand) > 0 {
		cmdOverride = opts.ContainerCommand
		entrypointOverride = []string{""} // Clear image ENTRYPOINT so CMD runs standalone
		log.Printf("Using proto command override: %v", cmdOverride)
	} else if cmdStr, ok := opts.Env["CLANK_CONTAINER_CMD"]; ok && cmdStr != "" {
		// Legacy: CLANK_CONTAINER_CMD env var (used by image handlers)
		cmdOverride = []string{"sh", "-c", cmdStr}
		entrypointOverride = []string{""} // Docker convention: clear image ENTRYPOINT
		delete(opts.Env, "CLANK_CONTAINER_CMD")
		log.Printf("Using CMD override from env: %v", cmdOverride)
	}

	// Inject Docker HEALTHCHECK for known database images.
	// Only inject if the image doesn't already define a HEALTHCHECK.
	var injectedHealthcheck *container.HealthConfig
	if dbHC := matchDBHealthcheck(opts.ImageTag); dbHC != nil {
		if imageMeta == nil || imageMeta.Healthcheck == nil {
			injectedHealthcheck = &container.HealthConfig{
				Test:        dbHC.test,
				Interval:    dbHC.interval,
				Timeout:     dbHC.timeout,
				Retries:     dbHC.retries,
				StartPeriod: dbHC.startPeriod,
			}
			log.Printf("Injecting Docker HEALTHCHECK for %s: %v", opts.ImageTag, dbHC.test)
		}
	}

	// Wait for companion services to be running+healthy before starting.
	// This ensures databases/caches are ready when the primary app starts.
	if len(opts.CompanionSlugs) > 0 {
		if err := d.waitForCompanions(ctx, opts.CompanionSlugs, opts.ProjectNetwork, onProgress, opts.OnLog); err != nil {
			return result, fmt.Errorf("waiting for companions: %w", err)
		}
	}

	// Fix volume ownership for non-root images before starting the container
	if len(opts.Volumes) > 0 {
		log.Printf("Ensuring volume ownership for %d mount(s)", len(opts.Volumes))
		if err := d.docker.EnsureVolumeOwnership(ctx, opts.ImageTag, opts.Volumes); err != nil {
			log.Printf("Warning: volume ownership fix failed: %v", err)
		}
	}

	if opts.PreDeployCommand != "" && !alreadyDeployed(oldContainers, containerName) {
		// No clank.managed or clank.service_slug: it must not be reported,
		// routed to or swept as a container of the service.
		preLabels := map[string]string{"clank.pre_deploy": opts.DeploymentID}
		for _, key := range []string{"clank.service_id", "clank.project_network"} {
			if v := labels[key]; v != "" {
				preLabels[key] = v
			}
		}
		name := fmt.Sprintf("%s-predeploy-%s", ns, shortID(opts.DeploymentID, 8))
		if err := d.runPreDeploy(ctx, opts, name, docker.RunOpts{
			Image:         opts.ImageTag,
			Env:           opts.Env,
			Port:          effectivePort,
			Labels:        preLabels,
			Network:       primaryNetwork,
			CPULimit:      cpuLimit,
			MemoryLimitMB: memoryLimitMB,
			Volumes:       opts.Volumes,
		}); err != nil {
			return result, err
		}
	}

	// Multi-replica deploy path (replicas > 1): start N containers, health-check
	// every replica (rolling back all new replicas on any failure), sweep stale
	// containers outside the new replica ID set, then wait for Traefik.
	if replicas > 1 {
		return d.deployMultiReplica(
			ctx,
			opts,
			ns,
			serviceID,
			result,
			primaryNetwork,
			effectivePort,
			labels,
			cpuLimit,
			memoryLimitMB,
			cmdOverride,
			entrypointOverride,
			injectedHealthcheck,
			imageMeta,
			replicas,
			useBlueGreen,
			onProgress,
		)
	}

	if recreate {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		removed := 0
		for _, old := range oldContainers {
			log.Printf("Stopping old container %s (%s) [recreate]", old.Name, shortID(old.ID, 12))
			if err := d.docker.StopAndRemove(ctx, old.ID); err != nil {
				log.Printf("Warning: failed to remove old container %s: %v", old.Name, err)
			} else {
				removed++
			}
		}
		log.Printf("Cleaned up %d stale container(s) for service %s before recreate", removed, opts.ServiceSlug)
	}

	// If a container with this exact name is already running, this is a retry of
	// the same deployment after its progress was lost (agent restart, broken
	// stream). Reuse the container, but verify it like a new one: the earlier
	// attempt may have ended before its health checks and sweep. Recreate
	// deploys have just removed it.
	var containerID string
	if existingID, _, findErr := d.docker.FindContainerByName(ctx, containerName); !recreate && findErr == nil && existingID != "" {
		if ci, inspErr := d.docker.InspectContainer(ctx, existingID); inspErr == nil && ci != nil && ci.State == "running" {
			log.Printf("Container %s already running (id: %s), resuming its deployment", containerName, shortID(existingID, 12))
			containerID = existingID
		}
	}

	// Start container on the project network (isolated) with slug alias for DNS
	err = nil
	if containerID == "" {
		containerID, err = d.docker.RunContainer(ctx, docker.RunOpts{
			Image:         opts.ImageTag,
			Name:          containerName,
			Env:           opts.Env,
			Port:          effectivePort,
			Labels:        labels,
			Network:       primaryNetwork,
			NetworkAlias:  opts.ServiceSlug,
			CPULimit:      cpuLimit,
			MemoryLimitMB: memoryLimitMB,
			Command:       cmdOverride,
			Entrypoint:    entrypointOverride,
			Volumes:       opts.Volumes,
			Healthcheck:   injectedHealthcheck,
		})
	}
	if err != nil {
		// Container name conflict — adopt the existing container if it's from a prior attempt
		// for the same deployment (duplicate dispatch from reconnect).
		if strings.Contains(err.Error(), "is already in use") {
			existingID, _, findErr := d.docker.FindContainerByName(ctx, containerName)
			if findErr == nil && existingID != "" {
				log.Printf("Container %s already exists (id: %s), adopting it", containerName, existingID[:12])
				containerID = existingID
				err = nil
			}
		}
		if err != nil {
			return result, fmt.Errorf("starting container: %w", err)
		}
	}

	// Until the new container is verified, every return below must remove it.
	// After a recreate it is the only version left, so there only a definite
	// failure removes it, not an expired or cancelled ctx.
	settled := false
	discard := func() {
		if !settled {
			settled = true
			d.removeNewContainer(ctx, containerID, containerName)
		}
	}
	defer func() {
		if !recreate {
			discard()
		}
	}()
	// promote keeps the new container, removes every other one, and prunes
	// excess local build images for this service.
	promote := func() int {
		settled = true
		cleaned := d.sweepStaleContainers(ctx, opts.ServiceSlug, serviceID, opts.ProjectNetwork, containerID)
		d.pruneOldServiceImages(ctx, opts.ServiceSlug)
		return cleaned
	}

	if opts.ProjectNetwork != "" {
		log.Printf("Container %s started on isolated project network %s (%s)", containerName, primaryNetwork, containerID[:12])
	} else {
		log.Printf("Container %s started on shared network %s (no project network set) (%s)", containerName, primaryNetwork, containerID[:12])
	}

	// Extract image digest for tracking (ADR-006)
	if digest, err := d.docker.GetImageDigest(ctx, opts.ImageTag); err == nil {
		result.ImageDigest = digest
		log.Printf("Image digest: %s", digest)
	} else {
		log.Printf("Warning: failed to get image digest: %v", err)
	}

	// Connect Traefik to the project network so it can route to this container
	d.ensureTraefikOnProjectNetwork(ctx, opts.ProjectNetwork)

	// === Phase A: Crash detection ===
	// Wait 2s then check if the container immediately exited.
	crashDelay := d.crashCheckDelay
	if crashDelay == 0 {
		crashDelay = 2 * time.Second
	}
	if crashDelay > 0 {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(crashDelay):
		}
	}

	ci, err := d.docker.InspectContainer(ctx, containerID)
	if err != nil {
		log.Printf("Warning: container inspection failed: %v", err)
	} else {
		result.Inspection = ci
		if ci.State == "exited" || ci.State == "dead" {
			// Container crashed immediately — capture logs before removing
			log.Printf("Container crashed immediately (state=%s exit=%d oom=%v)", ci.State, ci.ExitCode, ci.OOMKilled)
			logs, logErr := d.docker.GetStartupLogs(ctx, containerID, 100)
			if logErr != nil {
				log.Printf("Warning: failed to capture startup logs: %v", logErr)
			} else {
				result.StartupLogs = logs
			}
			discard()
			msg := fmt.Sprintf("Container crashed on startup (exit code %d)", ci.ExitCode)
			if ci.OOMKilled {
				msg = "Container killed: out of memory (OOMKilled)"
			}
			return result, fmt.Errorf("%s", msg)
		}
	}

	onProgress("health_checking", "Container started, running health checks...", containerID[:12], containerName)
	if opts.OnLog != nil {
		opts.OnLog(fmt.Sprintf("Container %s started, running health checks...", containerName))
	}

	// Get container IP for health checks and probing.
	// Retry a few times — Docker may briefly report no IP if the container exits
	// quickly or the network attachment hasn't propagated yet.
	var ip string
	for ipAttempt := 0; ipAttempt < 3; ipAttempt++ {
		ip, err = d.docker.GetContainerIP(ctx, containerID, primaryNetwork)
		if err == nil {
			break
		}
		// Check if container has exited/crashed.
		ci2, inspErr := d.docker.InspectContainer(ctx, containerID)
		if inspErr == nil && (ci2.State == "exited" || ci2.State == "dead") {
			result.Inspection = ci2
			log.Printf("Container exited after startup (state=%s exit=%d oom=%v)", ci2.State, ci2.ExitCode, ci2.OOMKilled)
			logs, logErr := d.docker.GetStartupLogs(ctx, containerID, 100)
			if logErr == nil {
				result.StartupLogs = logs
			}
			discard()
			msg := fmt.Sprintf("Container crashed on startup (exit code %d)", ci2.ExitCode)
			if ci2.OOMKilled {
				msg = "Container killed: out of memory (OOMKilled)"
			}
			return result, fmt.Errorf("%s", msg)
		}
		state := "unknown"
		if inspErr == nil {
			state = ci2.State
		}
		log.Printf("IP lookup attempt %d failed (container state=%s): %v", ipAttempt+1, state, err)
		time.Sleep(time.Second)
	}
	if err != nil {
		// Collect startup logs for diagnostics even when the error is not a clean exit
		logs, logErr := d.docker.GetStartupLogs(ctx, containerID, 100)
		if logErr == nil {
			result.StartupLogs = logs
		}
		return result, fmt.Errorf("getting container IP: %w", err)
	}
	if ci != nil {
		ci.IP = ip // update with network-specific IP
	}

	// === Phase B: Port probing ===
	// Collect ports to probe: configured port + image EXPOSE ports (deduplicated)
	probePorts := []int{effectivePort}
	if imageMeta != nil {
		for _, p := range imageMeta.ExposedPorts {
			if p != effectivePort {
				probePorts = append(probePorts, p)
			}
		}
	}

	probeResults := docker.ProbeAllPorts(ctx, ip, probePorts)
	result.Ports = probeResults

	// Determine if the primary port speaks HTTP
	primaryProtocol := "closed"
	for _, pr := range probeResults {
		if pr.Port == effectivePort {
			primaryProtocol = pr.Protocol
			break
		}
	}
	isHTTP = primaryProtocol == "http"
	result.IsHTTP = isHTTP

	log.Printf("Port probing results: primary=%d protocol=%s total_probed=%d", effectivePort, primaryProtocol, len(probeResults))

	// If primary port is TCP-only (not HTTP), regenerate labels without Traefik routing
	if !isHTTP && primaryProtocol == "tcp" {
		log.Printf("Primary port is TCP-only — disabling Traefik HTTP routing for this service")
		newLabels := generateTraefikLabelsWithNamespace(ns, opts.DeploymentID, opts.ServiceSlug, opts.Domains, effectivePort, opts.Endpoints, opts.LANIPs, false, opts.HealthConfig.Path)
		if opts.ProjectNetwork != "" {
			newLabels["traefik.docker.network"] = opts.ProjectNetwork
		}
		// We can't relabel a running container, but we can log the intent.
		// The labels were already set at container creation. For TCP services
		// the health check below will pass via TCP, and the Traefik router
		// will simply never get requests on those routes (harmless).
		// Future: stop + recreate with correct labels if needed.
		_ = newLabels
	}

	// === Phase B: Smart health checks ===
	hc := opts.HealthConfig

	// If health check path is explicitly set, run health checks
	if hc.Path != "" {
		result, passedAttempt, err := d.runHTTPHealthChecks(ctx, result, containerID, containerName, ip, effectivePort, hc, opts.OnLog)
		if err != nil {
			// Health check failed. In blue-green mode, old containers are still
			// serving traffic.
			if ctx.Err() == nil {
				discard()
			}
			if useBlueGreen {
				log.Printf("Blue-green deploy failed: existing container(s) for %s continue serving", opts.ServiceSlug)
			}
			return result, err
		}

		// Health check passed — sweep ALL stale containers for this service
		// BEFORE waiting for Traefik route readiness so Traefik never observes
		// two containers defining the same router name with conflicting Host rules.
		if useBlueGreen {
			cutoverDelay := d.cutoverDelay
			if cutoverDelay == 0 {
				cutoverDelay = 2 * time.Second
			}
			if cutoverDelay > 0 {
				// Brief delay before sweeping old container
				select {
				case <-ctx.Done():
					return result, ctx.Err()
				case <-time.After(cutoverDelay):
				}
			}
		}
		if cleaned := promote(); cleaned > 0 {
			onProgress("deploying", "Traffic switched to new version", "", "")
		}

		// Reconcile Traefik ACME + network attachment and wait for route readiness.
		d.prepareTraefikForRouting(ctx, opts)
		d.waitForTraefikReady(ctx, opts, hc.Path, opts.OnLog)

		onProgress("active", fmt.Sprintf("Health check passed (attempt %d)", passedAttempt), shortID(containerID, 12), containerName)
		return result, nil
	}

	// No explicit path — use smart detection
	if isHTTP {
		// Auto-probe common health paths
		autoPath := autoDetectHealthPath(ip, effectivePort)
		if autoPath != "" {
			log.Printf("Auto-detected health path: %s", autoPath)
			hc.Path = autoPath
			result, passedAttempt, err := d.runHTTPHealthChecks(ctx, result, containerID, containerName, ip, effectivePort, hc, opts.OnLog)
			if err != nil {
				if ctx.Err() == nil {
					discard()
				}
				return result, err
			}
			promote()
			d.prepareTraefikForRouting(ctx, opts)
			d.waitForTraefikReady(ctx, opts, autoPath, opts.OnLog)
			onProgress("active", fmt.Sprintf("Health check passed (attempt %d)", passedAttempt), shortID(containerID, 12), containerName)
			return result, nil
		}
		// HTTP but no health path found — sweep any stale containers, wait briefly for Traefik then mark active
		promote()
		d.prepareTraefikForRouting(ctx, opts)
		d.waitForTraefikReady(ctx, opts, "/", opts.OnLog)
		log.Println("HTTP port responding, no health path found — marking active")
		onProgress("active", "Deployment active (HTTP port responding)", shortID(containerID, 12), containerName)
		return result, nil
	}

	if primaryProtocol == "tcp" {
		if injectedHealthcheck != nil {
			// TCP port open, but we injected a HEALTHCHECK — wait for Docker to confirm healthy
			log.Printf("TCP port %d responding, waiting for Docker HEALTHCHECK...", effectivePort)
			if opts.OnLog != nil {
				opts.OnLog("TCP port responding. Waiting for database health check...")
			}
			if err := d.waitForDockerHealthy(ctx, containerID, 60*time.Second, opts.OnLog); err != nil {
				logs, _ := d.docker.GetStartupLogs(ctx, containerID, 100)
				result.StartupLogs = logs
				return result, fmt.Errorf("database health check failed: %w", err)
			}
			promote()
			log.Println("Docker HEALTHCHECK passed — marking active")
			onProgress("active", "Deployment active (database health check passed)", shortID(containerID, 12), containerName)
			return result, nil
		}
		// No HEALTHCHECK — TCP connect = healthy (existing behavior)
		promote()
		log.Println("TCP-only service — connection successful, marking active")
		onProgress("active", "Deployment active (TCP port responding)", shortID(containerID, 12), containerName)
		return result, nil
	}

	// Port is closed — wait and retry (slow startup)
	if primaryProtocol == "closed" {
		log.Printf("Primary port %d is closed, waiting for startup...", effectivePort)
		retries := 6
		interval := 10

		// Use health config retries/interval if higher than defaults.
		// These fields also govern HTTP health checks, but for the port-open
		// case they let users increase the startup timeout.
		if hc.Retries > retries {
			retries = hc.Retries
		}
		if hc.IntervalSeconds > interval {
			interval = hc.IntervalSeconds
		}

		// Image handlers override for known-slow images.
		if handler := matchesImageHandler(opts.ImageTag); handler != nil {
			if handler.startupRetries > 0 {
				retries = handler.startupRetries
			}
			if handler.startupInterval > 0 {
				interval = handler.startupInterval
			}
		}

		// StartupGraceSeconds extends how long the port may stay closed. Probe
		// throughout, so an app that is ready early does not wait for the rest.
		attemptEvery := time.Duration(interval) * time.Second
		budget := time.Duration(max(hc.StartupGraceSeconds, 0))*time.Second + time.Duration(retries)*attemptEvery
		probeEvery := min(d.startupProbeEvery(), attemptEvery)
		waitStart := time.Now()
		lastReport := waitStart

		log.Printf("Port probe config: up to %s, every %s", budget, probeEvery)
		for time.Since(waitStart) < budget {
			select {
			case <-ctx.Done():
				return result, ctx.Err()
			case <-time.After(probeEvery):
			}

			// Check container liveness — fail fast if container crashed
			ci2, inspErr := d.docker.InspectContainer(ctx, containerID)
			if inspErr == nil && (ci2.State == "exited" || ci2.State == "dead") {
				result.Inspection = ci2
				cLogs, logErr := d.docker.GetStartupLogs(ctx, containerID, 100)
				if logErr == nil {
					result.StartupLogs = cLogs
				}
				log.Printf("Container exited during startup wait (state=%s exit=%d oom=%v)", ci2.State, ci2.ExitCode, ci2.OOMKilled)
				discard()
				msg := fmt.Sprintf("Container exited during startup (exit code %d)", ci2.ExitCode)
				if ci2.OOMKilled {
					msg = "Container killed: out of memory (OOMKilled)"
				}
				return result, fmt.Errorf("%s", msg)
			}

			proto := docker.ProbePort(ctx, ip, effectivePort)
			if proto == "http" || (proto == "tcp" && injectedHealthcheck == nil) {
				if !d.portStaysOpen(ctx, ip, effectivePort) {
					continue // the checks above decide whether the app crashed
				}
				waited := time.Since(waitStart).Round(time.Second)
				log.Printf("Port %d now responding (%s) after %s", effectivePort, proto, waited)
				promote()
				if proto == "http" {
					probePath := hc.Path
					if probePath == "" {
						probePath = "/"
					}
					d.prepareTraefikForRouting(ctx, opts)
					d.waitForTraefikReady(ctx, opts, probePath, opts.OnLog)
				}
				onProgress("active", fmt.Sprintf("Deployment active (%s port responding after %s)", proto, waited), shortID(containerID, 12), containerName)
				return result, nil
			}
			if proto == "tcp" && injectedHealthcheck != nil {
				// TCP port open but we have an injected HEALTHCHECK — wait for Docker healthy
				log.Printf("Port %d responding (TCP), waiting for Docker HEALTHCHECK...", effectivePort)
				if err := d.waitForDockerHealthy(ctx, containerID, 60*time.Second, opts.OnLog); err != nil {
					logs, _ := d.docker.GetStartupLogs(ctx, containerID, 100)
					result.StartupLogs = logs
					return result, fmt.Errorf("database health check failed: %w", err)
				}
				promote()
				onProgress("active", "Deployment active (database health check passed)", shortID(containerID, 12), containerName)
				return result, nil
			}
			if time.Since(lastReport) < attemptEvery {
				continue
			}
			lastReport = time.Now()
			msg := fmt.Sprintf("Port %d still closed, container running (waited %s of up to %s)", effectivePort, time.Since(waitStart).Round(time.Second), budget)
			log.Print(msg)
			if opts.OnLog != nil {
				opts.OnLog(msg)
			}
		}

		// Still closed — re-probe common ports to detect if app started on a different port
		commonPorts := []int{effectivePort, 80, 443, 3000, 4000, 5000, 5173, 8000, 8080, 8443, 9000}
		if imageMeta != nil {
			commonPorts = append(commonPorts, imageMeta.ExposedPorts...)
		}
		finalProbe := docker.ProbeAllPorts(ctx, ip, commonPorts)
		result.Ports = finalProbe

		var openPorts []string
		for _, p := range finalProbe {
			if p.Protocol != "closed" && p.Port != effectivePort {
				openPorts = append(openPorts, fmt.Sprintf("%d (%s)", p.Port, p.Protocol))
			}
		}

		// Capture logs and fail
		logs, logErr := d.docker.GetStartupLogs(ctx, containerID, 100)
		if logErr == nil {
			result.StartupLogs = logs
		}
		log.Printf("Stopping failed container %s — port never opened", containerName)
		discard()

		errMsg := fmt.Sprintf("port %d never opened after %s", effectivePort, budget)
		if len(openPorts) > 0 {
			errMsg += fmt.Sprintf(". Detected open ports: %s — update your port setting?", strings.Join(openPorts, ", "))
		}
		return result, fmt.Errorf("%s", errMsg)
	}

	// Fallback: skip health checks
	promote()
	log.Println("Health check skipped (no path configured, port status unknown)")
	onProgress("active", "Deployment active (health check skipped)", shortID(containerID, 12), containerName)
	return result, nil
}

type startedReplica struct {
	id   string
	name string
	ip   string
}

// deployMultiReplica starts `replicas` containers for a stateless service,
// verifies health on every new replica, sweeps stale containers whose IDs are
// not in the new replica set, and then waits for Traefik to settle.
// If any replica fails to start or fails health checks, all newly started
// replicas are stopped and removed while pre-existing containers remain untouched.
func (d *Deployer) deployMultiReplica(
	ctx context.Context,
	opts DeployOpts,
	ns string,
	serviceID string,
	result *DeployResult,
	primaryNetwork string,
	effectivePort int,
	labels map[string]string,
	cpuLimit float64,
	memoryLimitMB int,
	cmdOverride []string,
	entrypointOverride []string,
	injectedHealthcheck *container.HealthConfig,
	imageMeta *docker.ImageMeta,
	replicas int,
	useBlueGreen bool,
	onProgress ProgressFunc,
) (*DeployResult, error) {
	started := make([]startedReplica, 0, replicas)

	// Until all replicas are verified, every return must remove them.
	verified := false
	defer func() {
		if verified {
			return
		}
		var wg sync.WaitGroup
		for _, rep := range started {
			wg.Go(func() { d.removeNewContainer(ctx, rep.id, rep.name) })
		}
		wg.Wait()
	}()

	shortDeploy := shortID(opts.DeploymentID, 8)
	for i := 0; i < replicas; i++ {
		replicaName := fmt.Sprintf("%s-%s-r%d", ns, shortDeploy, i)
		replicaLabels := make(map[string]string, len(labels)+1)
		for k, v := range labels {
			replicaLabels[k] = v
		}
		replicaLabels["clank.replica_index"] = strconv.Itoa(i)

		containerID, err := d.docker.RunContainer(ctx, docker.RunOpts{
			Image:         opts.ImageTag,
			Name:          replicaName,
			Env:           opts.Env,
			Port:          effectivePort,
			Labels:        replicaLabels,
			Network:       primaryNetwork,
			NetworkAlias:  opts.ServiceSlug,
			CPULimit:      cpuLimit,
			MemoryLimitMB: memoryLimitMB,
			Command:       cmdOverride,
			Entrypoint:    entrypointOverride,
			Volumes:       opts.Volumes,
			Healthcheck:   injectedHealthcheck,
		})
		if err != nil {
			if strings.Contains(err.Error(), "is already in use") {
				existingID, _, findErr := d.docker.FindContainerByName(ctx, replicaName)
				if findErr == nil && existingID != "" {
					log.Printf("Replica container %s already exists (id: %s), adopting it", replicaName, shortID(existingID, 12))
					containerID = existingID
					err = nil
				}
			}
			if err != nil {
				return result, fmt.Errorf("starting replica %d/%d (%s): %w", i+1, replicas, replicaName, err)
			}
		}

		started = append(started, startedReplica{id: containerID, name: replicaName})
		log.Printf("Replica %d/%d (%s) started on network %s (%s)", i+1, replicas, replicaName, primaryNetwork, shortID(containerID, 12))
		onProgress("deploying", fmt.Sprintf("Started replica %d/%d (%s)", i+1, replicas, replicaName), shortID(containerID, 12), replicaName)
		if opts.OnLog != nil {
			opts.OnLog(fmt.Sprintf("Started replica %d/%d (%s)", i+1, replicas, replicaName))
		}
	}

	// Extract image digest for tracking (ADR-006)
	if digest, err := d.docker.GetImageDigest(ctx, opts.ImageTag); err == nil {
		result.ImageDigest = digest
	} else {
		log.Printf("Warning: failed to get image digest: %v", err)
	}

	// Connect Traefik to the project network so it can route to all replicas
	d.ensureTraefikOnProjectNetwork(ctx, opts.ProjectNetwork)

	// Crash detection wait
	crashDelay := d.crashCheckDelay
	if crashDelay == 0 {
		crashDelay = 2 * time.Second
	}
	if crashDelay > 0 {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(crashDelay):
		}
	}

	// Inspect every replica for immediate crashes
	for idx, rep := range started {
		ci, inspErr := d.docker.InspectContainer(ctx, rep.id)
		if inspErr != nil {
			log.Printf("Warning: container inspection failed for %s: %v", rep.name, inspErr)
			continue
		}
		if idx == 0 {
			result.Inspection = ci
		}
		if ci.State == "exited" || ci.State == "dead" {
			result.Inspection = ci
			if logs, logErr := d.docker.GetStartupLogs(ctx, rep.id, 100); logErr == nil {
				result.StartupLogs = logs
			}
			msg := fmt.Sprintf("Replica %s crashed on startup (exit code %d)", rep.name, ci.ExitCode)
			if ci.OOMKilled {
				msg = fmt.Sprintf("Replica %s killed: out of memory (OOMKilled)", rep.name)
			}
			return result, fmt.Errorf("%s", msg)
		}
	}

	onProgress("health_checking", fmt.Sprintf("All %d replicas started, running health checks...", replicas), shortID(started[0].id, 12), started[0].name)
	if opts.OnLog != nil {
		opts.OnLog(fmt.Sprintf("All %d replicas started, running health checks...", replicas))
	}

	// Resolve IP for every replica
	for idx := range started {
		rep := &started[idx]
		var ip string
		var ipErr error
		for ipAttempt := 0; ipAttempt < 3; ipAttempt++ {
			ip, ipErr = d.docker.GetContainerIP(ctx, rep.id, primaryNetwork)
			if ipErr == nil {
				break
			}
			ci2, inspErr := d.docker.InspectContainer(ctx, rep.id)
			if inspErr == nil && (ci2.State == "exited" || ci2.State == "dead") {
				result.Inspection = ci2
				if logs, logErr := d.docker.GetStartupLogs(ctx, rep.id, 100); logErr == nil {
					result.StartupLogs = logs
				}
				msg := fmt.Sprintf("Replica %s crashed on startup (exit code %d)", rep.name, ci2.ExitCode)
				if ci2.OOMKilled {
					msg = fmt.Sprintf("Replica %s killed: out of memory (OOMKilled)", rep.name)
				}
				return result, fmt.Errorf("%s", msg)
			}
			time.Sleep(time.Second)
		}
		if ipErr != nil {
			if logs, logErr := d.docker.GetStartupLogs(ctx, rep.id, 100); logErr == nil {
				result.StartupLogs = logs
			}
			return result, fmt.Errorf("getting IP for replica %s: %w", rep.name, ipErr)
		}
		rep.ip = ip
	}
	if result.Inspection != nil {
		result.Inspection.IP = started[0].ip
	}

	// Probe ports on replica 0 for introspection
	probePorts := []int{effectivePort}
	if imageMeta != nil {
		for _, p := range imageMeta.ExposedPorts {
			if p != effectivePort {
				probePorts = append(probePorts, p)
			}
		}
	}
	probeResults := docker.ProbeAllPorts(ctx, started[0].ip, probePorts)
	result.Ports = probeResults

	primaryProtocol := "closed"
	for _, pr := range probeResults {
		if pr.Port == effectivePort {
			primaryProtocol = pr.Protocol
			break
		}
	}
	isHTTP := primaryProtocol == "http"
	result.IsHTTP = isHTTP

	// Run health checks on EVERY replica
	hc := opts.HealthConfig
	healthPath := hc.Path
	if healthPath == "" && isHTTP {
		healthPath = autoDetectHealthPath(started[0].ip, effectivePort)
	}

	if healthPath != "" {
		hcCheck := hc
		hcCheck.Path = healthPath
		for idx, rep := range started {
			if _, err := d.checkReplicaHTTPHealth(ctx, result, rep.id, rep.name, rep.ip, effectivePort, hcCheck, opts.OnLog); err != nil {
				if useBlueGreen {
					log.Printf("Multi-replica deploy failed on replica %d/%d (%s): existing container(s) for %s continue serving", idx+1, replicas, rep.name, opts.ServiceSlug)
				}
				return result, fmt.Errorf("replica %d/%d (%s): %w", idx+1, replicas, rep.name, err)
			}
		}
	} else if primaryProtocol == "closed" {
		retries := 6
		interval := 10
		if hc.Retries > retries {
			retries = hc.Retries
		}
		if hc.IntervalSeconds > interval {
			interval = hc.IntervalSeconds
		}
		for idx, rep := range started {
			opened := false
			for attempt := 1; attempt <= retries; attempt++ {
				select {
				case <-ctx.Done():
					return result, ctx.Err()
				case <-time.After(time.Duration(interval) * time.Second):
				}
				ci2, inspErr := d.docker.InspectContainer(ctx, rep.id)
				if inspErr == nil && (ci2.State == "exited" || ci2.State == "dead") {
					result.Inspection = ci2
					if logs, logErr := d.docker.GetStartupLogs(ctx, rep.id, 100); logErr == nil {
						result.StartupLogs = logs
					}
					return result, fmt.Errorf("replica %d/%d (%s) exited during startup (exit code %d)", idx+1, replicas, rep.name, ci2.ExitCode)
				}
				proto := docker.ProbePort(ctx, rep.ip, effectivePort)
				if (proto == "http" || proto == "tcp") && d.portStaysOpen(ctx, rep.ip, effectivePort) {
					opened = true
					break
				}
			}
			if err := ctx.Err(); err != nil {
				return result, err
			}
			if !opened {
				if logs, logErr := d.docker.GetStartupLogs(ctx, rep.id, 100); logErr == nil {
					result.StartupLogs = logs
				}
				return result, fmt.Errorf("replica %d/%d (%s): port %d never opened after %d attempts", idx+1, replicas, rep.name, effectivePort, retries)
			}
		}
	}

	if useBlueGreen {
		cutoverDelay := d.cutoverDelay
		if cutoverDelay == 0 {
			cutoverDelay = 2 * time.Second
		}
		if cutoverDelay > 0 {
			select {
			case <-ctx.Done():
				return result, ctx.Err()
			case <-time.After(cutoverDelay):
			}
		}
	}

	verified = true

	// Sweep all stale containers for this service slug outside the new replica ID set
	// BEFORE waiting for Traefik route readiness so old routers don't conflict.
	keepIDs := make(map[string]struct{}, len(started))
	for _, rep := range started {
		keepIDs[rep.id] = struct{}{}
	}
	if cleaned := d.sweepStaleContainersExcept(ctx, opts.ServiceSlug, serviceID, opts.ProjectNetwork, keepIDs); cleaned > 0 {
		onProgress("deploying", "Traffic switched to new version", "", "")
	}
	d.pruneOldServiceImages(ctx, opts.ServiceSlug)

	// Reconcile Traefik ACME + network attachment and wait for route readiness.
	traefikProbePath := healthPath
	if traefikProbePath == "" {
		traefikProbePath = "/"
	}
	d.prepareTraefikForRouting(ctx, opts)
	d.waitForTraefikReady(ctx, opts, traefikProbePath, opts.OnLog)

	onProgress("active", fmt.Sprintf("All %d replicas healthy", replicas), shortID(started[0].id, 12), started[0].name)
	return result, nil
}

// checkReplicaHTTPHealth runs HTTP health checks against a single replica without
// removing containers on failure (caller handles rolling back all replicas).
func (d *Deployer) checkReplicaHTTPHealth(
	ctx context.Context,
	result *DeployResult,
	containerID, containerName, ip string,
	port int,
	hc HealthConfig,
	onLog func(string),
) (int, error) {
	if hc.Retries <= 0 {
		hc.Retries = 3
	}
	if hc.IntervalSeconds <= 0 {
		hc.IntervalSeconds = 10
	}
	if hc.TimeoutSeconds <= 0 {
		hc.TimeoutSeconds = 5
	}

	healthURL, err := buildHealthURL(ip, port, hc.Path)
	if err != nil {
		return 0, err
	}
	if ready, err := d.waitStartupGrace(ctx, healthURL, hc); err != nil {
		return 0, err
	} else if ready {
		log.Printf("Health check passed for %s during startup", containerName)
		if onLog != nil {
			onLog(fmt.Sprintf("Health check passed for %s", containerName))
		}
		return 1, nil
	}
	for attempt := 1; attempt <= hc.Retries; attempt++ {
		if onLog != nil {
			onLog(fmt.Sprintf("Health check %s (%s) attempt %d/%d...", hc.Path, containerName, attempt, hc.Retries))
		}
		if checkHTTPHealth(ctx, healthURL, time.Duration(hc.TimeoutSeconds)*time.Second) {
			log.Printf("Health check passed for %s on attempt %d", containerName, attempt)
			if onLog != nil {
				onLog(fmt.Sprintf("Health check passed for %s (attempt %d)", containerName, attempt))
			}
			return attempt, nil
		}
		log.Printf("Health check failed for %s (attempt %d/%d)", containerName, attempt, hc.Retries)
		if attempt < hc.Retries {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(time.Duration(hc.IntervalSeconds) * time.Second):
			}
		}
	}

	if logs, logErr := d.docker.GetStartupLogs(ctx, containerID, 100); logErr == nil {
		result.StartupLogs = logs
	}
	return 0, fmt.Errorf("health checks failed after %d attempts", hc.Retries)
}

// waitForDockerHealthy polls Docker's health status until the container reports "healthy".
func (d *Deployer) waitForDockerHealthy(ctx context.Context, containerID string, timeout time.Duration, onLog func(string)) error {
	deadline := time.Now().Add(timeout)
	attempt := 0
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		attempt++

		ci, err := d.docker.InspectContainer(ctx, containerID)
		if err == nil && (ci.State == "exited" || ci.State == "dead") {
			return fmt.Errorf("container exited (exit code %d)", ci.ExitCode)
		}

		health := d.docker.GetHealthStatus(ctx, containerID)
		if health == "healthy" {
			return nil
		}
		if health == "unhealthy" {
			return fmt.Errorf("Docker HEALTHCHECK reports unhealthy")
		}
		if onLog != nil && attempt%3 == 0 {
			onLog(fmt.Sprintf("Waiting for database health check (attempt %d, status: %s)...", attempt, health))
		}
	}
	return fmt.Errorf("timed out waiting for Docker HEALTHCHECK to pass after %v", timeout)
}

// startupPasses is how many health checks in a row must pass before the startup
// grace period ends early. One pass is not enough: an app can answer once and
// then crash.
const startupPasses = 3

func (d *Deployer) startupProbeEvery() time.Duration {
	if d.startupProbeInterval > 0 {
		return d.startupProbeInterval
	}
	return time.Second
}

// portStaysOpen reports whether a port that just opened still answers on the
// next checks. An app can open its port and crash a moment later, and going live
// on the first answer would replace a working version with it.
func (d *Deployer) portStaysOpen(ctx context.Context, ip string, port int) bool {
	for range startupPasses - 1 {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d.startupProbeEvery()):
		}
		if proto := docker.ProbePort(ctx, ip, port); proto != "http" && proto != "tcp" {
			return false
		}
	}
	return true
}

// waitStartupGrace waits up to hc.StartupGraceSeconds for the app to become
// healthy. Failures during the grace period do not count against the retries;
// it returns false when the time is up and the normal checks should decide.
func (d *Deployer) waitStartupGrace(ctx context.Context, healthURL string, hc HealthConfig) (bool, error) {
	if hc.StartupGraceSeconds <= 0 {
		return false, nil
	}
	log.Printf("Waiting up to %ds for startup...", hc.StartupGraceSeconds)
	deadline := time.Now().Add(time.Duration(hc.StartupGraceSeconds) * time.Second)
	timeout := time.Duration(hc.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	passes := 0
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, ctx.Err()
		}
		if checkHTTPHealth(ctx, healthURL, min(timeout, remaining)) {
			passes++
		} else {
			passes = 0
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if passes >= startupPasses {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(min(d.startupProbeEvery(), max(time.Until(deadline), 0))):
		}
	}
}

// runHTTPHealthChecks performs traditional HTTP health checks. The caller removes
// the container on failure.
// Returns the DeployResult, the 1-based attempt number that succeeded, and any error.
func (d *Deployer) runHTTPHealthChecks(
	ctx context.Context,
	result *DeployResult,
	containerID, containerName, ip string,
	port int,
	hc HealthConfig,
	onLog func(string),
) (*DeployResult, int, error) {
	if hc.Retries <= 0 {
		hc.Retries = 3
	}
	if hc.IntervalSeconds <= 0 {
		hc.IntervalSeconds = 10
	}
	if hc.TimeoutSeconds <= 0 {
		hc.TimeoutSeconds = 5
	}

	healthURL, err := buildHealthURL(ip, port, hc.Path)
	if err != nil {
		return result, 0, err
	}
	if ready, err := d.waitStartupGrace(ctx, healthURL, hc); err != nil {
		return result, 0, err
	} else if ready {
		log.Print("Health check passed during startup")
		if onLog != nil {
			onLog(fmt.Sprintf("Health check %s passed", hc.Path))
		}
		return result, 1, nil
	}

	for attempt := 1; attempt <= hc.Retries; attempt++ {
		if onLog != nil {
			onLog(fmt.Sprintf("Health check %s attempt %d/%d...", hc.Path, attempt, hc.Retries))
		}
		healthy := checkHTTPHealth(ctx, healthURL, time.Duration(hc.TimeoutSeconds)*time.Second)
		if healthy {
			log.Printf("Health check passed on attempt %d", attempt)
			if onLog != nil {
				onLog(fmt.Sprintf("Health check passed (attempt %d)", attempt))
			}
			return result, attempt, nil
		}

		log.Printf("Health check failed (attempt %d/%d)", attempt, hc.Retries)
		if onLog != nil {
			onLog(fmt.Sprintf("Health check failed (attempt %d/%d)", attempt, hc.Retries))
		}
		if attempt < hc.Retries {
			select {
			case <-ctx.Done():
				return result, 0, ctx.Err()
			case <-time.After(time.Duration(hc.IntervalSeconds) * time.Second):
			}
		}
	}

	// Capture startup logs before the caller removes the container
	logs, logErr := d.docker.GetStartupLogs(ctx, containerID, 100)
	if logErr != nil {
		log.Printf("Warning: failed to capture startup logs: %v", logErr)
	} else {
		result.StartupLogs = logs
	}

	return result, 0, fmt.Errorf("health checks failed after %d attempts", hc.Retries)
}

// selectTraefikProbeTarget chooses the primary hostname and request path to
// probe through local Traefik (:80). Returns ("", "") if no public hostname or
// domain is configured.
func selectTraefikProbeTarget(opts DeployOpts, healthPath string) (string, string) {
	if healthPath == "" {
		healthPath = "/"
	} else if !strings.HasPrefix(healthPath, "/") {
		healthPath = "/" + healthPath
	}

	// Prefer endpoints whose :80 router proxies directly to the backend container
	// (so a 200-399 proves end-to-end Traefik → container routing).
	var fallbackHost string
	for _, ep := range opts.Endpoints {
		h := strings.TrimSpace(ep.Hostname)
		if h == "" || !safeDomainRe.MatchString(h) || len(h) > 253 {
			continue
		}
		switch ep.Provider {
		case "public_tunnel_cloudflare", "lan_only", "byo_proxy":
			return h, healthPath
		case "private_tailscale_https":
			path := healthPath
			if ep.PathPrefix != "" {
				if !validTailscalePathPrefix(ep.PathPrefix) {
					continue
				}
				path = strings.TrimSuffix(ep.PathPrefix, "/") + healthPath
			}
			return h, path
		default:
			if fallbackHost == "" {
				fallbackHost = h
			}
		}
	}
	if fallbackHost != "" {
		return fallbackHost, healthPath
	}

	for _, dom := range opts.Domains {
		h := strings.TrimSpace(dom)
		if h != "" && safeDomainRe.MatchString(h) && len(h) <= 253 {
			return h, healthPath
		}
	}

	return "", ""
}

// waitForTraefikReady probes the local Traefik HTTP endpoint with the service's
// primary Host header so Traefik finishes picking up Docker labels before we
// stop the old container or report "active". Always falls back gracefully if no
// hostname is configured, Traefik isn't listening on port 80, or the bounded
// timeout elapses.
func (d *Deployer) waitForTraefikReady(ctx context.Context, opts DeployOpts, healthPath string, onLog func(string)) {
	host, path := selectTraefikProbeTarget(opts, healthPath)
	if host == "" {
		return
	}

	endpoint := d.traefikEndpoint
	if endpoint == "" {
		endpoint = defaultTraefikEndpoint
	}
	timeout := d.traefikReadyTimeout
	if timeout <= 0 {
		timeout = defaultTraefikReadyTimeout
	}
	pollInterval := d.traefikPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultTraefikPollInterval
	}
	client := d.traefikHTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: 2 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	probeURL := strings.TrimRight(endpoint, "/") + path
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	log.Printf("Waiting for Traefik route readiness: %s (Host: %s, timeout: %s)", probeURL, host, timeout)
	if onLog != nil {
		onLog(fmt.Sprintf("Waiting for Traefik route to settle for %s%s...", host, path))
	}

	consecutiveDialErrors := 0
	lastStatus := 0
	var lastErr error

	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, nil)
		if err != nil {
			log.Printf("Traefik probe request creation failed: %v — skipping", err)
			return
		}
		req.Host = host

		resp, err := client.Do(req)
		if err == nil {
			consecutiveDialErrors = 0
			lastStatus = resp.StatusCode
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				log.Printf("Traefik route ready for %s%s (HTTP %d, attempt %d)", host, path, resp.StatusCode, attempt)
				if onLog != nil {
					onLog(fmt.Sprintf("Traefik route ready for %s%s (HTTP %d)", host, path, resp.StatusCode))
				}
				return
			}
		} else {
			lastErr = err
			// If Traefik isn't listening on port 80 (connection refused / dial error),
			// don't burn the entire timeout waiting.
			if isNetworkDialError(err) {
				consecutiveDialErrors++
				if consecutiveDialErrors >= 2 {
					log.Printf("Traefik not reachable at %s (%v) — skipping Traefik cutover wait", endpoint, err)
					return
				}
			}
		}

		select {
		case <-probeCtx.Done():
			if ctx.Err() != nil {
				return
			}
			log.Printf("Traefik route probe timed out after %s for %s%s (last_status=%d last_err=%v) — proceeding", timeout, host, path, lastStatus, lastErr)
			if onLog != nil {
				onLog(fmt.Sprintf("Traefik route probe timed out after %s — proceeding with deployment", timeout))
			}
			return
		case <-time.After(pollInterval):
		}
	}
}

func isNetworkDialError(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	return false
}

// autoDetectHealthPath tries common health check paths and returns the first
// one that returns 200-399, or empty string if none work.
func autoDetectHealthPath(ip string, port int) string {
	paths := []string{"/health", "/healthz", "/"}
	client := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for _, path := range paths {
		url, err := buildHealthURL(ip, port, path)
		if err != nil {
			continue
		}
		resp, err := client.Get(url)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			return path
		}
	}
	return ""
}

func checkHTTPHealth(ctx context.Context, url string, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	client := &http.Client{
		Timeout: timeout,
		// Don't follow redirects — a 302 proves the server is running.
		// Following redirects can fail when the target is HTTPS but the
		// container only speaks HTTP (TLS handshake → 400 Bad Request).
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 400
}

func generateTraefikLabels(deploymentID, serviceSlug string, domains []string, port int, endpoints []EndpointInfo, lanIPs []string, isHTTP bool, healthCheckPath ...string) map[string]string {
	return generateTraefikLabelsWithNamespace("clank-"+serviceSlug, deploymentID, serviceSlug, domains, port, endpoints, lanIPs, isHTTP, healthCheckPath...)
}

func generateTraefikLabelsWithNamespace(ns, deploymentID, serviceSlug string, domains []string, port int, endpoints []EndpointInfo, lanIPs []string, isHTTP bool, healthCheckPath ...string) map[string]string {
	if ns == "" {
		ns = "clank-" + serviceSlug
	}
	labels := map[string]string{
		"clank.managed":           "true",
		"clank.ownership_version": "1",
		"clank.artifact_type":     "service_container",
		"clank.service_slug":      serviceSlug,
		"clank.deployment_id":     deploymentID,
	}

	if !isHTTP {
		// TCP-only service — no Traefik HTTP routing, just management labels
		labels["traefik.enable"] = "false"
		return labels
	}

	labels["traefik.enable"] = "true"

	// Shared service port
	svcName := ns
	labels[fmt.Sprintf("traefik.http.services.%s.loadbalancer.server.port", svcName)] = fmt.Sprintf("%d", port)

	// Traefik-level health check: prevents routing to unready containers
	// during blue-green deploys (Traefik only routes after its own probe passes).
	hcPath := ""
	if len(healthCheckPath) > 0 {
		hcPath = healthCheckPath[0]
	}
	if hcPath != "" {
		labels[fmt.Sprintf("traefik.http.services.%s.loadbalancer.healthcheck.path", svcName)] = hcPath
		labels[fmt.Sprintf("traefik.http.services.%s.loadbalancer.healthcheck.interval", svcName)] = "5s"
		labels[fmt.Sprintf("traefik.http.services.%s.loadbalancer.healthcheck.timeout", svcName)] = "3s"
		labels[fmt.Sprintf("traefik.http.services.%s.loadbalancer.healthcheck.followredirects", svcName)] = "false"
	}

	// Always generate sslip.io / localhost labels for basic accessibility
	generateLegacyLabelsWithNamespace(labels, ns, serviceSlug, domains, lanIPs)

	// Resolve empty Tailscale hostnames locally at deploy time.
	for i := range endpoints {
		if endpoints[i].Provider == "private_tailscale_https" && endpoints[i].Hostname == "" {
			if host, err := resolveTailscaleHostname(); err == nil {
				endpoints[i].Hostname = host
				log.Printf("Resolved Tailscale hostname for endpoint %s at deploy time: %s", endpoints[i].EndpointID, host)
			} else {
				log.Printf("Could not resolve Tailscale hostname for endpoint %s: %v", endpoints[i].EndpointID, err)
			}
		}
	}

	// Also generate per-endpoint labels (HTTPS with custom domains)
	if len(endpoints) > 0 {
		generateEndpointLabelsWithNamespace(labels, ns, port, endpoints)
	}

	return labels
}

func generateLegacyLabels(labels map[string]string, serviceSlug string, domains []string, lanIPs []string) map[string]string {
	return generateLegacyLabelsWithNamespace(labels, "clank-"+serviceSlug, serviceSlug, domains, lanIPs)
}

func generateLegacyLabelsWithNamespace(labels map[string]string, ns, serviceSlug string, domains []string, lanIPs []string) map[string]string {
	routerName := ns
	if routerName == "" {
		routerName = "clank-" + serviceSlug
	}

	var safeDomains []string
	for _, d := range domains {
		if safeDomainRe.MatchString(d) && len(d) <= 253 {
			safeDomains = append(safeDomains, d)
		} else {
			log.Printf("Rejected unsafe domain for Traefik: %q", d)
		}
	}
	if len(safeDomains) == 0 {
		safeDomains = []string{serviceSlug + ".localhost"}
	}

	// Add sslip.io entries for each LAN IP so services are reachable from the network.
	for _, ip := range lanIPs {
		sslipHost := fmt.Sprintf("%s.%s.sslip.io", serviceSlug, ip)
		safeDomains = append(safeDomains, sslipHost)
	}

	var rules []string
	for _, d := range safeDomains {
		rules = append(rules, fmt.Sprintf("Host(`%s`)", d))
	}
	hostRules := strings.Join(rules, " || ")

	labels[fmt.Sprintf("traefik.http.routers.%s.rule", routerName)] = hostRules
	labels[fmt.Sprintf("traefik.http.routers.%s.entrypoints", routerName)] = "web"

	// HTTPS → HTTP redirect for legacy/sslip.io domains.
	// If Traefik is also serving port 443 (for endpoints with TLS), browsers
	// may auto-upgrade these HTTP-only hostnames to HTTPS and get a 404.
	// This low-priority HTTPS router catches those requests and redirects
	// them back to HTTP. Endpoint-specific HTTPS routers (Let's Encrypt,
	// Tailscale) have higher priority and take precedence.
	httpsRouter := routerName + "-https-redir"
	mwName := routerName + "-to-http"
	labels[fmt.Sprintf("traefik.http.routers.%s.rule", httpsRouter)] = hostRules
	labels[fmt.Sprintf("traefik.http.routers.%s.entrypoints", httpsRouter)] = "websecure"
	labels[fmt.Sprintf("traefik.http.routers.%s.tls", httpsRouter)] = "true"
	labels[fmt.Sprintf("traefik.http.routers.%s.middlewares", httpsRouter)] = mwName
	labels[fmt.Sprintf("traefik.http.routers.%s.priority", httpsRouter)] = "1"
	labels[fmt.Sprintf("traefik.http.middlewares.%s.redirectscheme.scheme", mwName)] = "http"
	labels[fmt.Sprintf("traefik.http.middlewares.%s.redirectscheme.permanent", mwName)] = "false"

	return labels
}

func generateEndpointLabels(labels map[string]string, serviceSlug string, port int, endpoints []EndpointInfo) {
	generateEndpointLabelsWithNamespace(labels, "clank-"+serviceSlug, port, endpoints)
}

func generateEndpointLabelsWithNamespace(labels map[string]string, ns string, port int, endpoints []EndpointInfo) {
	svcName := ns

	for i, ep := range endpoints {
		hostname := ep.Hostname
		if hostname == "" {
			continue
		}
		if !safeDomainRe.MatchString(hostname) || len(hostname) > 253 {
			log.Printf("Rejected unsafe hostname for endpoint %s: %q", ep.EndpointID, hostname)
			continue
		}

		routerBase := fmt.Sprintf("%s-ep%d", ns, i)

		switch ep.Provider {
		case "public_direct":
			secureRouter := routerBase + "-secure"
			labels[fmt.Sprintf("traefik.http.routers.%s.rule", secureRouter)] = fmt.Sprintf("Host(`%s`)", hostname)
			labels[fmt.Sprintf("traefik.http.routers.%s.entrypoints", secureRouter)] = "websecure"
			labels[fmt.Sprintf("traefik.http.routers.%s.tls.certresolver", secureRouter)] = "letsencrypt"
			labels[fmt.Sprintf("traefik.http.routers.%s.service", secureRouter)] = svcName

			httpRouter := routerBase + "-http"
			labels[fmt.Sprintf("traefik.http.routers.%s.rule", httpRouter)] = fmt.Sprintf("Host(`%s`)", hostname)
			labels[fmt.Sprintf("traefik.http.routers.%s.entrypoints", httpRouter)] = "web"
			labels[fmt.Sprintf("traefik.http.routers.%s.middlewares", httpRouter)] = routerBase + "-redirect"
			labels[fmt.Sprintf("traefik.http.middlewares.%s-redirect.redirectscheme.scheme", routerBase)] = "https"

		case "public_tunnel_cloudflare":
			labels[fmt.Sprintf("traefik.http.routers.%s.rule", routerBase)] = fmt.Sprintf("Host(`%s`)", hostname)
			labels[fmt.Sprintf("traefik.http.routers.%s.entrypoints", routerBase)] = "web"
			labels[fmt.Sprintf("traefik.http.routers.%s.service", routerBase)] = svcName

		case "private_tailscale_https":
			if ep.PathPrefix != "" && !validTailscalePathPrefix(ep.PathPrefix) {
				log.Printf("Rejected unsafe path prefix for endpoint %s: %q", ep.EndpointID, ep.PathPrefix)
				continue
			}
			rule := fmt.Sprintf("Host(`%s`)", hostname)
			if ep.PathPrefix != "" {
				rule = fmt.Sprintf("Host(`%s`) && PathPrefix(`%s`)", hostname, ep.PathPrefix)
			}
			labels[fmt.Sprintf("traefik.http.routers.%s.rule", routerBase)] = rule
			labels[fmt.Sprintf("traefik.http.routers.%s.entrypoints", routerBase)] = "web"
			labels[fmt.Sprintf("traefik.http.routers.%s.service", routerBase)] = svcName
			if ep.PathPrefix != "" {
				labels[fmt.Sprintf("traefik.http.routers.%s.middlewares", routerBase)] = routerBase + "-strip"
				labels[fmt.Sprintf("traefik.http.middlewares.%s-strip.stripprefix.prefixes", routerBase)] = ep.PathPrefix
			}

		case "lan_only", "byo_proxy":
			labels[fmt.Sprintf("traefik.http.routers.%s.rule", routerBase)] = fmt.Sprintf("Host(`%s`)", hostname)
			labels[fmt.Sprintf("traefik.http.routers.%s.entrypoints", routerBase)] = "web"
			labels[fmt.Sprintf("traefik.http.routers.%s.service", routerBase)] = svcName
		}
	}
}

// injectEndpointEnvVars examines the image tag and active endpoints, then
// auto-injects env vars (CLANK_BASE_PATH, CLANK_BASE_URL, image-specific config)
// into the env map. User-set values are never overwritten.
func injectEndpointEnvVars(env map[string]string, imageTag string, endpoints []EndpointInfo) {
	var resolvedURL, pathPrefix string

	// Resolve endpoint URL if endpoints exist.
	if len(endpoints) > 0 {
		// Find the best endpoint: prefer one with a PathPrefix, otherwise first with a hostname.
		var best *EndpointInfo
		for i := range endpoints {
			if endpoints[i].Hostname == "" {
				continue
			}
			if best == nil {
				best = &endpoints[i]
			}
			if endpoints[i].PathPrefix != "" {
				best = &endpoints[i]
				break
			}
		}
		if best != nil {
			resolvedURL = resolveEndpointURL(*best)
			pathPrefix = best.PathPrefix

			if pathPrefix != "" {
				if _, ok := env["CLANK_BASE_PATH"]; !ok {
					env["CLANK_BASE_PATH"] = pathPrefix
					log.Printf("Auto-injected CLANK_BASE_PATH=%s", pathPrefix)
				}
			}
			if resolvedURL != "" {
				if _, ok := env["CLANK_BASE_URL"]; !ok {
					env["CLANK_BASE_URL"] = resolvedURL
					log.Printf("Auto-injected CLANK_BASE_URL=%s", resolvedURL)
				}
			}
		}
	}

	if resolvedURL != "" {
		for key, value := range env {
			env[key] = strings.ReplaceAll(value, "{{CLANK_PUBLIC_URL}}", resolvedURL)
		}
	}

	// App-specific env var injection via image handler registry.
	// Runs regardless of endpoints — some images (e.g. OpenClaw) need
	// env vars and CMD overrides even without an endpoint configured.
	if handler := matchesImageHandler(imageTag); handler != nil {
		handler.inject(env, resolvedURL, pathPrefix)
		log.Printf("Applied %s image handler for %s", handler.name, imageTag)
	}
}

// resolveEndpointURL derives a full URL (scheme + host + path) from endpoint metadata.
func resolveEndpointURL(ep EndpointInfo) string {
	if ep.Hostname == "" {
		return ""
	}

	scheme := "http://"
	switch ep.TLSMode {
	case "lets_encrypt_http01", "cloudflare_edge", "tailscale_https":
		scheme = "https://"
	}

	return scheme + ep.Hostname + ep.PathPrefix
}

// injectWordPressEnvVars sets WORDPRESS_CONFIG_EXTRA for WordPress images.
func injectWordPressEnvVars(env map[string]string, resolvedURL, pathPrefix string) {
	if _, ok := env["WORDPRESS_CONFIG_EXTRA"]; ok {
		return
	}
	wpConfig := buildWordPressConfig(resolvedURL, pathPrefix)
	if wpConfig != "" {
		env["WORDPRESS_CONFIG_EXTRA"] = wpConfig
	}
}

// injectOpenClawEnvVars sets env vars required for OpenClaw gateway startup.
// Without OPENCLAW_GATEWAY_TOKEN the gateway never opens its HTTP listener.
// Without --bind lan the gateway binds to loopback only (unreachable from
// outside the container in Docker bridge networking).
//
// The gateway uses token authentication and an explicit origin allowlist.
// Both http:// and https:// origins are allowed so the UI works while a
// certificate is being provisioned, without trusting arbitrary Host headers.
func injectOpenClawEnvVars(env map[string]string, resolvedURL, pathPrefix string) {
	if _, ok := env["OPENCLAW_GATEWAY_TOKEN"]; !ok {
		env["OPENCLAW_GATEWAY_TOKEN"] = generateHexToken(16)
	}
	if _, ok := env["NODE_OPTIONS"]; !ok {
		env["NODE_OPTIONS"] = "--max-old-space-size=3584"
	}
	if _, ok := env["CLANK_CONTAINER_CMD"]; !ok {
		// Build a proper nested JSON config file instead of using dotted
		// "config set" keys — dotted keys may not be parsed as nested config
		// by OpenClaw, causing allowedOrigins and other settings to silently
		// fail.
		origins := []string{}
		if resolvedURL != "" {
			hostname := resolvedURL
			for _, prefix := range []string{"https://", "http://"} {
				hostname = strings.TrimPrefix(hostname, prefix)
			}
			if idx := strings.Index(hostname, "/"); idx > 0 {
				hostname = hostname[:idx]
			}
			// Strip any port for domain validation, or validate host[:port] safely
			hostOnly := hostname
			if colonIdx := strings.LastIndex(hostname, ":"); colonIdx > 0 {
				hostOnly = hostname[:colonIdx]
			}
			if safeDomainRe.MatchString(hostOnly) && !strings.ContainsAny(hostname, "'\"\\\r\n\x00") {
				origins = append(origins, fmt.Sprintf("https://%s", hostname), fmt.Sprintf("http://%s", hostname))
			} else {
				log.Printf("Rejected unsafe OpenClaw origin hostname: %q", hostname)
			}
		}

		type openClawAuth struct {
			Mode string `json:"mode"`
		}
		type openClawControlUI struct {
			AllowedOrigins []string `json:"allowedOrigins"`
		}
		type openClawGateway struct {
			Mode           string            `json:"mode"`
			Bind           string            `json:"bind"`
			TrustedProxies []string          `json:"trustedProxies"`
			Auth           openClawAuth      `json:"auth"`
			ControlUI      openClawControlUI `json:"controlUi"`
		}
		type openClawConfig struct {
			Gateway openClawGateway `json:"gateway"`
		}

		cfgBytes, err := json.Marshal(openClawConfig{
			Gateway: openClawGateway{
				Mode:           "local",
				Bind:           "lan",
				TrustedProxies: []string{"172.16.0.0/12", "192.168.0.0/16", "10.0.0.0/8"},
				Auth:           openClawAuth{Mode: "token"},
				ControlUI:      openClawControlUI{AllowedOrigins: origins},
			},
		})
		if err != nil {
			log.Printf("Failed to marshal OpenClaw config: %v", err)
			return
		}

		// Escape any single quotes for POSIX single-quoted shell literal safety.
		escapedJSON := escapePOSIXSingleQuotes(string(cfgBytes))
		writeConfig := fmt.Sprintf(`mkdir -p ~/.openclaw && printf '%%s' '%s' > ~/.openclaw/openclaw.json`, escapedJSON)

		env["CLANK_CONTAINER_CMD"] = writeConfig + " && exec node dist/index.js gateway --allow-unconfigured --auth token"
	}
}

// escapePOSIXSingleQuotes safely escapes single quotes for embedding inside '...' in POSIX sh.
func escapePOSIXSingleQuotes(s string) string {
	return strings.ReplaceAll(s, "'", `'\''`)
}

// escapePHPSingleQuoted safely escapes backslashes and single quotes for PHP single-quoted strings.
func escapePHPSingleQuoted(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return s
}

func shortID(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n]
}

// buildWordPressConfig generates the PHP snippet for WORDPRESS_CONFIG_EXTRA.
// If pathPrefix is set, it includes $_SERVER fixups for path-prefix routing.
// Otherwise it just sets WP_HOME/WP_SITEURL to the resolved URL.
func buildWordPressConfig(resolvedURL, pathPrefix string) string {
	if resolvedURL == "" {
		return ""
	}
	if strings.ContainsAny(resolvedURL, "\r\n\x00") || strings.ContainsAny(pathPrefix, "\r\n\x00") {
		log.Printf("Rejected unsafe control characters in WordPress config inputs")
		return ""
	}
	if !strings.HasPrefix(resolvedURL, "http://") && !strings.HasPrefix(resolvedURL, "https://") {
		log.Printf("Rejected unsafe WordPress URL scheme: %q", resolvedURL)
		return ""
	}

	if pathPrefix != "" {
		// Split URL into host-part and path-part for the PHP variables.
		hostURL := strings.TrimSuffix(resolvedURL, pathPrefix)
		config := fmt.Sprintf(
			"$clank_prefix = '%s';\n"+
				"$clank_host = '%s';\n"+
				"define('WP_HOME', $clank_host . $clank_prefix);\n"+
				"define('WP_SITEURL', $clank_host . $clank_prefix);\n"+
				"if (strpos($_SERVER['REQUEST_URI'], $clank_prefix) !== 0) {\n"+
				"    $_SERVER['REQUEST_URI'] = $clank_prefix . $_SERVER['REQUEST_URI'];\n"+
				"}\n"+
				"if (isset($_SERVER['SCRIPT_NAME']) && strpos($_SERVER['SCRIPT_NAME'], $clank_prefix) !== 0) {\n"+
				"    $_SERVER['SCRIPT_NAME'] = $clank_prefix . $_SERVER['SCRIPT_NAME'];\n"+
				"}\n"+
				"if (isset($_SERVER['PHP_SELF']) && strpos($_SERVER['PHP_SELF'], $clank_prefix) !== 0) {\n"+
				"    $_SERVER['PHP_SELF'] = $clank_prefix . $_SERVER['PHP_SELF'];\n"+
				"}",
			escapePHPSingleQuoted(pathPrefix), escapePHPSingleQuoted(hostURL),
		)
		if strings.HasPrefix(resolvedURL, "https://") {
			config += "\n$_SERVER['HTTPS'] = 'on';"
		}
		return config
	}

	// No path prefix — just set canonical URL.
	safeURL := escapePHPSingleQuoted(resolvedURL)
	config := fmt.Sprintf(
		"define('WP_HOME', '%s');\ndefine('WP_SITEURL', '%s');",
		safeURL, safeURL,
	)
	// When behind a TLS-terminating proxy, tell WordPress the connection is
	// secure. WordPress checks X-Forwarded-Proto by default but this is a
	// belt-and-suspenders measure for proxy configs that don't forward it.
	if strings.HasPrefix(resolvedURL, "https://") {
		config += "\n$_SERVER['HTTPS'] = 'on';"
	}
	return config
}

// resolveTailscaleHostname discovers the machine's tailnet DNS name.
func resolveTailscaleHostname() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return "", fmt.Errorf("tailscale not available: %w", err)
	}
	var status struct {
		Self struct {
			DNSName string `json:"DNSName"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(out, &status); err != nil {
		return "", fmt.Errorf("parsing tailscale status: %w", err)
	}
	hostname := strings.TrimSuffix(status.Self.DNSName, ".")
	if hostname == "" {
		return "", fmt.Errorf("tailscale DNSName is empty")
	}
	return hostname, nil
}
