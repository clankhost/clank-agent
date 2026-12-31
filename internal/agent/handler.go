package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	clankv1 "github.com/clankhost/clank-agent/gen/clank/v1"
	"github.com/clankhost/clank-agent/internal/backup"
	"github.com/clankhost/clank-agent/internal/build"
	"github.com/clankhost/clank-agent/internal/deploy"
	"github.com/clankhost/clank-agent/internal/docker"
	"github.com/clankhost/clank-agent/internal/endpoint"
	"github.com/clankhost/clank-agent/internal/grpcclient"
	"github.com/clankhost/clank-agent/internal/logs"
	"github.com/clankhost/clank-agent/internal/proxyupdate"
	"github.com/clankhost/clank-agent/internal/pty"
	"github.com/clankhost/clank-agent/internal/selfupdate"
	"github.com/clankhost/clank-agent/internal/sysinfo"
	"google.golang.org/protobuf/proto"
)

// Terminal/milestone deploy statuses — if Send fails for these, queue for retry.
var terminalDeployStatuses = map[string]bool{
	"built":        true,
	"active":       true,
	"failed":       true,
	"build_failed": true,
}

const (
	deployDiskGuardMinFreeBytes int64 = 8 * 1024 * 1024 * 1024
	deployDiskGuardReserveBytes int64 = 4 * 1024 * 1024 * 1024
)

// CommandHandler processes commands received from the control plane.
type CommandHandler struct {
	docker         *docker.Manager
	builder        *build.Builder
	deployer       *deploy.Deployer
	endpointMgr    *endpoint.Manager
	cfg            *Config
	cfgMu          *sync.RWMutex
	cfgDir         string
	currentVersion string
	logCollector   *logs.Collector

	// pendingResults holds deploy progress messages whose Send failed
	// (stream broke mid-deploy). Drained on the next successful connection.
	pendingMu        sync.Mutex
	pendingResults   []*clankv1.AgentMessage
	pendingSpoolPath string

	// serviceOps serializes deploys and removals of the same service slug.
	serviceOps serviceOps

	// deploymentsMu guards deploymentsSeen — deployment IDs that are
	// currently being processed or were recently completed. Prevents
	// duplicate deploy commands (e.g. from reconnect re-dispatch) from
	// creating container name conflicts.
	deploymentsMu   sync.Mutex
	deploymentsSeen map[string]time.Time // deployment_id → expiry

	// buildSem limits concurrent Docker builds to prevent OOM on
	// resource-constrained servers. Default capacity: 2.
	buildSem chan struct{}

	// updateMu guards updateInFlight so concurrent UpdateCommand messages
	// cannot race and corrupt binary replacement.
	updateMu       sync.Mutex
	updateInFlight bool

	// work tracks commands a self-update must not interrupt.
	work workTracker

	proxyUpdater *proxyupdate.Updater

	// restart makes the agent shut down cleanly so that the service manager
	// starts it again. Set by Agent.Run.
	restart func()

	// ptyMgr manages interactive container PTY sessions.
	ptyMgr *pty.Manager
}

// NewCommandHandler creates a handler with all agent capabilities.
func NewCommandHandler(dm *docker.Manager, b *build.Builder, d *deploy.Deployer, cfg *Config, cfgMu *sync.RWMutex, cfgDir string, version string, lc *logs.Collector) *CommandHandler {
	// Initialize endpoint providers
	epMgr := endpoint.NewManager(
		&endpoint.LANProvider{},
		&endpoint.DirectProvider{},
		endpoint.NewCFTunnelProvider(dm),
		&endpoint.TailscaleProvider{},
		&endpoint.BYOProxyProvider{},
	)

	maxBuilds := cfg.MaxConcurrentBuilds
	if maxBuilds <= 0 {
		maxBuilds = 2
	}

	h := &CommandHandler{
		docker:           dm,
		builder:          b,
		deployer:         d,
		endpointMgr:      epMgr,
		cfg:              cfg,
		cfgMu:            cfgMu,
		cfgDir:           cfgDir,
		currentVersion:   version,
		logCollector:     lc,
		buildSem:         make(chan struct{}, maxBuilds),
		ptyMgr:           pty.NewManager(dm, nil),
		proxyUpdater:     proxyupdate.New(dm),
		pendingSpoolPath: filepath.Join(selfupdate.BinDir(), pendingResultsSpoolFile),
	}
	h.loadPendingResults()
	return h
}

// HasActiveBuilds reports whether at least one Docker build slot is currently held.
func (h *CommandHandler) HasActiveBuilds() bool {
	return h != nil && len(h.buildSem) > 0
}

// SetPTYSender configures the callback used to emit PtyOutput messages.
func (h *CommandHandler) SetPTYSender(send func(*clankv1.PtyOutput)) {
	if h.ptyMgr == nil {
		h.ptyMgr = pty.NewManager(h.docker, send)
		return
	}
	h.ptyMgr.SetSender(send)
}

// HandlePtyCommand processes an interactive PTY command (open/input/resize/close).
func (h *CommandHandler) HandlePtyCommand(ctx context.Context, cmd *clankv1.PtyCommand) {
	if h.ptyMgr == nil {
		return
	}
	h.ptyMgr.HandleAsync(ctx, cmd)
}

// CloseAllPTY closes all active interactive PTY sessions.
func (h *CommandHandler) CloseAllPTY() {
	if h.ptyMgr != nil {
		h.ptyMgr.CloseAll()
	}
}

// sanitizeUTF8 replaces invalid UTF-8 sequences with the Unicode replacement
// character. Proto3 string fields must be valid UTF-8; sending invalid bytes
// causes a marshaling error that kills the gRPC stream.
func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// maxStartupLogBytes caps the startup logs attached to a deploy result.
const maxStartupLogBytes = 4096

// truncateUTF8 returns valid UTF-8 of at most maxBytes, never splitting a character.
func truncateUTF8(s string, maxBytes int) string {
	s = sanitizeUTF8(s)
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

// stripUnsendable makes a deploy result marshalable by dropping its optional
// free-form fields. Returns false if msg is not a deploy result.
func stripUnsendable(msg *clankv1.AgentMessage) bool {
	dp := msg.GetDeployProgress()
	if dp == nil {
		return false
	}
	dp.StartupLogs = ""
	dp.DetailsJson = ""
	dp.Introspection = nil
	dp.Message = sanitizeUTF8(dp.Message)
	return true
}

const (
	maxPendingResults       = 64
	pendingResultsSpoolFile = "pending-results.json"
)

// persistPendingResultsLocked atomically writes pendingResults to disk when
// pendingSpoolPath is configured. Caller must hold h.pendingMu.
func (h *CommandHandler) persistPendingResultsLocked() {
	if h.pendingSpoolPath == "" {
		return
	}
	if len(h.pendingResults) == 0 {
		if err := os.Remove(h.pendingSpoolPath); err != nil && !os.IsNotExist(err) {
			log.Printf("Warning: failed to remove empty pending results spool: %v", err)
		}
		return
	}

	encoded := make([][]byte, 0, len(h.pendingResults))
	for _, msg := range h.pendingResults {
		b, err := proto.Marshal(msg)
		if err != nil {
			log.Printf("Warning: failed to marshal pending result for spool: %v", err)
			continue
		}
		encoded = append(encoded, b)
	}
	data, err := json.Marshal(encoded)
	if err != nil {
		log.Printf("Warning: failed to encode pending results spool: %v", err)
		return
	}

	dir := filepath.Dir(h.pendingSpoolPath)
	tmpFile, err := os.CreateTemp(dir, ".pending-results-*.tmp")
	if err != nil {
		log.Printf("Warning: failed to create pending results temp file: %v", err)
		return
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		log.Printf("Warning: failed to write pending results spool: %v", err)
		return
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		log.Printf("Warning: failed to sync pending results spool: %v", err)
		return
	}
	if err := tmpFile.Close(); err != nil {
		log.Printf("Warning: failed to close pending results spool: %v", err)
		return
	}
	if err := os.Rename(tmpPath, h.pendingSpoolPath); err != nil {
		log.Printf("Warning: failed to rename pending results spool: %v", err)
		return
	}
	cleanup = false
}

// loadPendingResults reloads persisted pending results from disk on startup.
func (h *CommandHandler) loadPendingResults() {
	if h.pendingSpoolPath == "" {
		return
	}
	data, err := os.ReadFile(h.pendingSpoolPath)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("Warning: failed to read pending results spool: %v", err)
		}
		return
	}
	var encoded [][]byte
	if err := json.Unmarshal(data, &encoded); err != nil {
		log.Printf("Warning: failed to parse pending results spool: %v", err)
		return
	}
	var loaded []*clankv1.AgentMessage
	for _, raw := range encoded {
		if len(loaded) >= maxPendingResults {
			break
		}
		msg := &clankv1.AgentMessage{}
		if err := proto.Unmarshal(raw, msg); err != nil {
			log.Printf("Warning: skipping corrupt spooled pending result: %v", err)
			continue
		}
		loaded = append(loaded, msg)
	}
	if len(loaded) == 0 {
		return
	}
	h.pendingMu.Lock()
	h.pendingResults = append(loaded, h.pendingResults...)
	if len(h.pendingResults) > maxPendingResults {
		h.pendingResults = h.pendingResults[:maxPendingResults]
	}
	h.pendingMu.Unlock()
	log.Printf("Loaded %d persisted pending result(s) from spool", len(loaded))
}

// queuePendingResult stores a message for retry on the next connection.
func (h *CommandHandler) queuePendingResult(msg *clankv1.AgentMessage) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	// Cap at maxPendingResults to prevent unbounded growth if agent stays disconnected
	if len(h.pendingResults) < maxPendingResults {
		h.pendingResults = append(h.pendingResults, msg)
		h.persistPendingResultsLocked()
		log.Printf("Queued pending result (%d in queue)", len(h.pendingResults))
	}
}

// sendResult sends a command's final result, queueing it for the next
// connection if there is no live stream.
func (h *CommandHandler) sendResult(stream grpcclient.ConnectStream, msg *clankv1.AgentMessage) {
	if err := stream.Send(msg); err != nil {
		log.Printf("Failed to send command result: %v (queuing)", err)
		h.queuePendingResult(msg)
	}
}

// sendCommandResult reports the outcome of a container or maintenance command.
func (h *CommandHandler) sendCommandResult(stream grpcclient.ConnectStream, commandID string, success bool, output string) {
	h.sendResult(stream, &clankv1.AgentMessage{
		Payload: &clankv1.AgentMessage_CommandResult{
			CommandResult: &clankv1.CommandResult{
				CommandId: commandID,
				Success:   success,
				Output:    sanitizeUTF8(output),
			},
		},
	})
}

// sendDeployFailed reports a deploy that ended before it really started.
func (h *CommandHandler) sendDeployFailed(stream grpcclient.ConnectStream, deployID, message string) {
	h.sendResult(stream, &clankv1.AgentMessage{
		Payload: &clankv1.AgentMessage_DeployProgress{
			DeployProgress: &clankv1.DeployProgress{
				DeploymentId: deployID,
				Status:       "failed",
				Message:      sanitizeUTF8(message),
			},
		},
	})
}

// PendingResultCount returns the number of buffered deploy/build results
// waiting to be flushed on the next live control-plane stream.
func (h *CommandHandler) PendingResultCount() int {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	return len(h.pendingResults)
}

// DrainPendingResults sends any queued deploy results on the given stream.
// Called by the agent after establishing a new connection.
func (h *CommandHandler) DrainPendingResults(stream grpcclient.ConnectStream) {
	h.pendingMu.Lock()
	results := h.pendingResults
	h.pendingResults = nil
	h.pendingMu.Unlock()

	if len(results) == 0 {
		return
	}

	log.Printf("Draining %d pending deploy result(s) on new connection", len(results))
	for i, msg := range results {
		err := stream.Send(msg)
		if err != nil && strings.Contains(err.Error(), "invalid UTF-8") && stripUnsendable(msg) {
			// The deploy's outcome matters more than its logs. The marshal error
			// may have ended this stream, in which case msg is re-queued below.
			log.Printf("Pending deploy result has invalid UTF-8, resending without logs: %v", err)
			err = stream.Send(msg)
		}
		if err != nil {
			if strings.Contains(err.Error(), "invalid UTF-8") {
				log.Printf("Dropping poison message with invalid UTF-8 (would never succeed): %v", err)
				continue
			}
			log.Printf("Failed to send pending result on new stream: %v (re-queuing %d remaining)", err, len(results)-i)
			h.pendingMu.Lock()
			combined := make([]*clankv1.AgentMessage, 0, len(results[i:])+len(h.pendingResults))
			combined = append(combined, results[i:]...)
			combined = append(combined, h.pendingResults...)
			if len(combined) > maxPendingResults {
				combined = combined[:maxPendingResults]
			}
			h.pendingResults = combined
			h.persistPendingResultsLocked()
			h.pendingMu.Unlock()
			return
		} else {
			// Log what we sent
			if dp := msg.GetDeployProgress(); dp != nil {
				log.Printf("Sent pending deploy result: deployment=%s status=%s", dp.DeploymentId, dp.Status)
			}
		}
	}

	h.pendingMu.Lock()
	h.persistPendingResultsLocked()
	h.pendingMu.Unlock()
}

// claimDeployment atomically checks whether deployID is already active or
// within its post-completion dedup grace window, and claims it if not.
// Opportunistically prunes expired entries so deploymentsSeen stays bounded.
func (h *CommandHandler) claimDeployment(deployID string) bool {
	h.deploymentsMu.Lock()
	defer h.deploymentsMu.Unlock()

	now := time.Now()
	if h.deploymentsSeen == nil {
		h.deploymentsSeen = make(map[string]time.Time)
	}
	for id, expiry := range h.deploymentsSeen {
		if now.After(expiry) {
			delete(h.deploymentsSeen, id)
		}
	}
	if _, exists := h.deploymentsSeen[deployID]; exists {
		return false
	}
	h.deploymentsSeen[deployID] = now.Add(detachedDeployTimeout)
	return true
}

func (h *CommandHandler) isDeploymentSeen(deployID string) bool {
	h.deploymentsMu.Lock()
	defer h.deploymentsMu.Unlock()
	expiry, ok := h.deploymentsSeen[deployID]
	if !ok {
		return false
	}
	if time.Now().After(expiry) {
		delete(h.deploymentsSeen, deployID)
		return false
	}
	return true
}

func (h *CommandHandler) clearDeploymentSeen(deployID string) {
	// Keep for grace period to catch late duplicates.
	h.deploymentsMu.Lock()
	defer h.deploymentsMu.Unlock()
	if h.deploymentsSeen != nil {
		h.deploymentsSeen[deployID] = time.Now().Add(5 * time.Minute)
	}
}

// evaluateDeployDiskGuard measures the Docker disk and decides whether a deploy
// would fill it. An error means the free space is unknown.
func (h *CommandHandler) evaluateDeployDiskGuard(ctx context.Context, cmd *clankv1.DeployCommand) (map[string]any, error) {
	usage, err := h.docker.GetDockerRootUsage(ctx)
	if err != nil {
		log.Printf(
			"Deploy disk preflight failed server_id=%s deployment_id=%s telemetry_source=agent_live error=%v",
			h.cfg.ServerID,
			cmd.GetDeploymentId(),
			err,
		)
		// Unknown is not low: Docker Desktop keeps its data inside a VM, where
		// the host cannot measure it.
		return nil, fmt.Errorf("server storage telemetry unavailable: %w", err)
	}

	estimatedBytes, err := h.docker.EstimateImageSize(ctx, cmd.GetImageTag(), cmd.GetServiceSlug())
	if err != nil {
		log.Printf("Warning: failed to estimate image size for deployment %s: %v", cmd.GetDeploymentId(), err)
		estimatedBytes = 0
	}

	preview, err := h.docker.PreviewCleanup(ctx, nil)
	if err != nil {
		log.Printf("Warning: failed to preview Docker cleanup for deployment %s: %v", cmd.GetDeploymentId(), err)
		preview = &docker.CleanupSummary{}
	}

	freeBytes := int64(usage.FreeBytes)
	log.Printf(
		"Deploy disk preflight server_id=%s deployment_id=%s telemetry_source=agent_live docker_root_dir=%q available_bytes=%d min_free_bytes=%d reserve_bytes=%d force=%t",
		h.cfg.ServerID,
		cmd.GetDeploymentId(),
		usage.DockerRootDir,
		freeBytes,
		deployDiskGuardMinFreeBytes,
		deployDiskGuardReserveBytes,
		cmd.GetForce(),
	)
	return buildDeployDiskGuardResult(usage, estimatedBytes, preview, cmd.GetForce()), nil
}

func buildDeployDiskGuardResult(
	usage *docker.DockerRootUsage,
	estimatedBytes int64,
	preview *docker.CleanupSummary,
	force bool,
) map[string]any {
	freeBytes := int64(usage.FreeBytes)
	reasons := make([]string, 0, 2)
	if freeBytes < deployDiskGuardMinFreeBytes {
		reasons = append(
			reasons,
			fmt.Sprintf(
				"Docker root free space %d is below minimum %d",
				freeBytes,
				deployDiskGuardMinFreeBytes,
			),
		)
	}
	if estimatedBytes > 0 && (freeBytes-estimatedBytes) < deployDiskGuardReserveBytes {
		reasons = append(
			reasons,
			fmt.Sprintf(
				"Estimated image size would leave less than the required reserve (%d bytes)",
				deployDiskGuardReserveBytes,
			),
		)
	}

	wouldBlock := len(reasons) > 0
	return map[string]any{
		"failure_kind":      "preflight_blocked",
		"check":             "docker_disk_guard",
		"blocked":           wouldBlock && !force,
		"would_block":       wouldBlock,
		"forced":            force,
		"telemetry_source":  "agent_live",
		"docker_root_dir":   usage.DockerRootDir,
		"free_bytes":        freeBytes,
		"total_bytes":       int64(usage.TotalBytes),
		"used_bytes":        int64(usage.UsedBytes),
		"estimated_bytes":   estimatedBytes,
		"min_free_bytes":    deployDiskGuardMinFreeBytes,
		"reserve_bytes":     deployDiskGuardReserveBytes,
		"reclaimable_bytes": preview.ReclaimableBytes,
		"cleanup_preview":   preview,
		"reasons":           reasons,
		"recommended_actions": []string{
			"Run Docker cleanup preview/apply to reclaim space",
			"Delete old unused images or stopped containers",
			"Use --force only if you intentionally want to bypass the disk guard",
		},
	}
}

func summarizeDiskGuard(details map[string]any) string {
	summary := fmt.Sprintf(
		"Deploy blocked by Docker disk guard on %v",
		details["docker_root_dir"],
	)
	if reasons, ok := details["reasons"].([]string); ok && len(reasons) > 0 {
		summary += ": " + strings.Join(reasons, "; ")
		return summary
	}
	if reasonsAny, ok := details["reasons"].([]any); ok && len(reasonsAny) > 0 {
		text := make([]string, 0, len(reasonsAny))
		for _, reason := range reasonsAny {
			if reasonStr, ok := reason.(string); ok && reasonStr != "" {
				text = append(text, reasonStr)
			}
		}
		if len(text) > 0 {
			summary += ": " + strings.Join(text, "; ")
		}
	}
	return summary
}

// HandleDeploy processes a DeployCommand — clone+build or image pull, then deploy.
func (h *CommandHandler) HandleDeploy(ctx context.Context, stream grpcclient.ConnectStream, cmd *clankv1.DeployCommand) {
	deployID := cmd.GetDeploymentId()
	slug := cmd.GetServiceSlug()
	log.Printf("Handling deploy command for deployment %s (service: %s)", deployID, slug)

	workDone, ok := h.work.begin()
	if !ok {
		// Not queued if it can't be sent: after the restart it would refuse a
		// deploy that this server has by then been given again.
		if err := stream.Send(&clankv1.AgentMessage{Payload: &clankv1.AgentMessage_DeployProgress{
			DeployProgress: &clankv1.DeployProgress{
				DeploymentId: deployID,
				Status:       "failed",
				Message:      fmt.Sprintf("Deploy failed: %v", errRestarting),
			},
		}}); err != nil {
			log.Printf("Failed to refuse deploy %s while restarting: %v", deployID, err)
		}
		return
	}
	defer workDone()

	// notStarted ends a deploy whose ctx ended while it was still waiting. A
	// cancelled one stays silent (its service was removed, or the agent is
	// stopping), but running out of time is a result the user must see.
	notStarted := func(err error) {
		if errors.Is(err, context.DeadlineExceeded) && !h.isDeploymentSeen(deployID) {
			h.sendDeployFailed(stream, deployID, "Deploy failed: timed out waiting for other deploys on this server to finish")
		}
	}

	// Register before waiting for a build slot, so a REMOVE also cancels a
	// queued deploy instead of letting it resurrect the service afterwards.
	ctx, finish, err := h.serviceOps.beginDeploy(ctx, slug)
	if err != nil {
		notStarted(err)
		return
	}
	defer finish()

	// Acquire build slot (blocks if at capacity).
	// Dedup check is AFTER semaphore acquisition — if ctx ends while waiting,
	// the goroutine exits without marking the deployment as "seen", allowing
	// it to be dispatched again.
	select {
	case h.buildSem <- struct{}{}:
		defer func() { <-h.buildSem }()
	case <-ctx.Done():
		notStarted(ctx.Err())
		return
	}
	if err := ctx.Err(); err != nil {
		notStarted(err)
		return
	}

	// The time limit starts now, so waiting for a slot does not use it up.
	ctx, cancel := context.WithTimeout(ctx, detachedDeployTimeout)
	defer cancel()

	// Dedup: atomically claim this deployment ID, or skip if already active/recent.
	if !h.claimDeployment(deployID) {
		log.Printf("Skipping duplicate deploy command for deployment %s (already processing/completed)", deployID)
		return
	}
	defer h.clearDeploymentSeen(deployID)

	// buildEffectivePort is set after the build phase if the auto-generated
	// Dockerfile uses a different port than the command specified.
	var buildEffectivePort int32

	// sendProgress sends intermediate progress updates (no introspection attached).
	sendProgress := func(status, message, containerID, containerName, imageTag, gitSHA string) {
		msg := &clankv1.AgentMessage{
			Payload: &clankv1.AgentMessage_DeployProgress{
				DeployProgress: &clankv1.DeployProgress{
					DeploymentId:  deployID,
					Status:        status,
					Message:       sanitizeUTF8(message),
					ContainerId:   containerID,
					ContainerName: containerName,
					ImageTag:      imageTag,
					GitSha:        gitSHA,
					EffectivePort: buildEffectivePort,
				},
			},
		}
		if err := stream.Send(msg); err != nil {
			log.Printf("Failed to send deploy progress: %v", err)
			if terminalDeployStatuses[status] {
				h.queuePendingResult(msg)
			}
		}
	}

	// sendTerminalProgress sends a terminal (active/failed) progress with
	// introspection data and startup logs attached.
	sendTerminalProgress := func(status, message, containerID, containerName, imageTag, gitSHA string, result *deploy.DeployResult, detailsJSON string) {
		dp := &clankv1.DeployProgress{
			DeploymentId:  deployID,
			Status:        status,
			Message:       sanitizeUTF8(message),
			ContainerId:   containerID,
			ContainerName: containerName,
			ImageTag:      imageTag,
			GitSha:        gitSHA,
		}

		if result != nil {
			// Attach startup logs (Phase A)
			if result.StartupLogs != "" {
				dp.StartupLogs = truncateUTF8(result.StartupLogs, maxStartupLogBytes)
			}

			// Attach effective port (Phase D)
			if result.EffectivePort > 0 {
				dp.EffectivePort = int32(result.EffectivePort)
			}

			// Attach image digest (ADR-006)
			if result.ImageDigest != "" {
				dp.ImageDigest = result.ImageDigest
			}

			// Build ContainerIntrospection (Phase B)
			dp.Introspection = buildIntrospectionProto(result)
		}
		if detailsJSON != "" {
			dp.DetailsJson = sanitizeUTF8(detailsJSON)
		}

		msg := &clankv1.AgentMessage{
			Payload: &clankv1.AgentMessage_DeployProgress{
				DeployProgress: dp,
			},
		}
		if err := stream.Send(msg); err != nil {
			log.Printf("Failed to send deploy progress: %v", err)
			if terminalDeployStatuses[status] {
				h.queuePendingResult(msg)
			}
		}
	}

	// buildLog injects a build/deploy log line into the StreamLogs channel
	// so it appears in the UI in real-time.
	buildLog := func(line string) {
		if h.logCollector != nil {
			h.logCollector.Inject(&clankv1.LogEntry{
				DeploymentId: deployID,
				Line:         line,
				TimestampNs:  time.Now().UnixNano(),
				Stream:       "build",
			})
		}
	}

	imageTag := cmd.GetImageTag()
	var gitSHA string

	var activeDetails string // attached to the final "active" result
	diskGuard, err := h.evaluateDeployDiskGuard(ctx, cmd)
	if err != nil {
		buildLog(fmt.Sprintf("WARNING: skipping the Docker disk check: %v", err))
		details, _ := json.Marshal(map[string]any{
			"check": "docker_disk_guard", "telemetry_source": "unavailable", "error": err.Error(),
		})
		activeDetails = string(details)
	}
	if blocked, _ := diskGuard["blocked"].(bool); blocked {
		detailsJSON, _ := json.Marshal(diskGuard)
		sendTerminalProgress(
			"failed",
			summarizeDiskGuard(diskGuard),
			"",
			"",
			imageTag,
			gitSHA,
			nil,
			string(detailsJSON),
		)
		return
	}
	if wouldBlock, _ := diskGuard["would_block"].(bool); wouldBlock && cmd.GetForce() {
		buildLog("WARNING: Docker disk guard would have blocked this deploy, but --force was set so deployment is continuing.")
	}

	// Phase 1: Build (only when repo_url is set and no pre-built image_tag was provided)
	if cmd.GetRepoUrl() != "" && imageTag == "" {
		sendProgress("cloning", fmt.Sprintf("Cloning %s...", cmd.GetRepoUrl()), "", "", "", "")

		result, err := h.builder.BuildFromSource(ctx, build.BuildOpts{
			RepoURL:             cmd.GetRepoUrl(),
			Branch:              cmd.GetBranch(),
			GitToken:            cmd.GetGitToken(),
			DockerfilePath:      cmd.GetDockerfilePath(),
			ServiceSlug:         cmd.GetServiceSlug(),
			DeploymentID:        deployID,
			Port:                int(cmd.GetPort()),
			BuildTimeoutSeconds: int(cmd.GetBuildTimeoutSeconds()),
			GeneratedDockerfile: cmd.GetGeneratedDockerfile(),
			OnProgress: func(status, message string) {
				sendProgress(status, message, "", "", "", "")
			},
			OnLog: buildLog,
		})
		if err != nil {
			sendProgress("build_failed", fmt.Sprintf("Build failed: %v", err), "", "", "", "")
			return
		}

		imageTag = result.ImageTag
		gitSHA = result.GitSHA

		// Propagate effective port and health path from build detection.
		// The auto-generated Dockerfile may use a different port than the
		// command specified (e.g., SPA → nginx on port 80 vs default 8080).
		if result.EffectivePort > 0 && result.EffectivePort != int(cmd.GetPort()) {
			log.Printf("[deploy] Build detected effective port %d (was %d)", result.EffectivePort, cmd.GetPort())
			buildEffectivePort = int32(result.EffectivePort)
		}

		sendProgress("built", "Build complete", "", "", imageTag, gitSHA)
	}

	if imageTag == "" {
		sendProgress("failed", "No image to deploy (no repo_url and no image_tag)", "", "", "", "")
		return
	}

	// Determine the deploy port: prefer build-detected port over command port.
	deployPort := int(cmd.GetPort())
	if buildEffectivePort > 0 {
		deployPort = int(buildEffectivePort)
	}

	// Phase 2: Deploy
	hc := cmd.GetHealthConfig()
	var healthConfig deploy.HealthConfig
	if hc != nil {
		healthConfig = deploy.HealthConfig{
			Path:                hc.GetPath(),
			TimeoutSeconds:      int(hc.GetTimeoutSeconds()),
			Retries:             int(hc.GetRetries()),
			IntervalSeconds:     int(hc.GetIntervalSeconds()),
			StartupGraceSeconds: int(hc.GetStartupGraceSeconds()),
		}
	}

	rc := cmd.GetResourceConfig()
	var cpuLimit float64
	var memoryLimitMB int
	if rc != nil {
		cpuLimit = rc.GetCpuLimit()
		memoryLimitMB = int(rc.GetMemoryLimitMb())
	}

	// Map proto EndpointInfo to deploy.EndpointInfo
	var endpoints []deploy.EndpointInfo
	for _, ep := range cmd.GetActiveEndpoints() {
		endpoints = append(endpoints, deploy.EndpointInfo{
			EndpointID: ep.GetEndpointId(),
			Provider:   ep.GetProvider(),
			Hostname:   ep.GetHostname(),
			PathPrefix: ep.GetPathPrefix(),
			TLSMode:    ep.GetTlsMode(),
		})
	}

	// Collect all host IPs for sslip.io routing labels (LAN + public)
	netInfo := sysinfo.CollectNetworkInfo()
	hostIPs := make([]string, 0, len(netInfo.LANIPs)+1)
	hostIPs = append(hostIPs, netInfo.LANIPs...)
	if netInfo.PublicIP != "" {
		hostIPs = append(hostIPs, netInfo.PublicIP)
	}

	// Map proto volume mounts to deploy opts
	var volumes []docker.VolumeMount
	for _, vm := range cmd.GetVolumeMounts() {
		volumes = append(volumes, docker.VolumeMount{
			Name:      vm.GetName(),
			MountPath: vm.GetMountPath(),
		})
	}

	// Provide registry auth for Clank-hosted images (ADR-006).
	// Prefer command-supplied auth (works for all agents regardless of enrollment timing),
	// fall back to agent config (for agents enrolled with registry creds).
	var registryAuth *docker.RegistryAuth
	if cmd.GetRegistryAuth() != "" {
		registryAuth = docker.DecodeRegistryAuth(cmd.GetRegistryAuth())
	} else if h.cfg.RegistryURL != "" && h.cfg.RegistryUsername != "" &&
		strings.HasPrefix(imageTag, h.cfg.RegistryURL+"/") {
		registryAuth = &docker.RegistryAuth{
			Username: h.cfg.RegistryUsername,
			Password: h.cfg.RegistryPassword,
		}
	}

	deployResult, err := h.deployer.Deploy(ctx, deploy.DeployOpts{
		DeploymentID:     deployID,
		ServiceSlug:      cmd.GetServiceSlug(),
		ImageTag:         imageTag,
		Env:              cmd.GetEnvVars(),
		Port:             deployPort,
		Domains:          cmd.GetDomains(),
		Endpoints:        endpoints,
		HealthCheckPath:  cmd.GetHealthCheckPath(),
		HealthConfig:     healthConfig,
		CPULimit:         cpuLimit,
		MemoryLimitMB:    memoryLimitMB,
		ProjectNetwork:   cmd.GetProjectNetwork(),
		LANIPs:           hostIPs,
		Volumes:          volumes,
		ContainerCommand: cmd.GetContainerCommand(),
		CompanionSlugs:   cmd.GetCompanionSlugs(),
		RegistryAuth:     registryAuth,
		OnLog:            buildLog,
		PreDeployCommand: cmd.GetPreDeployCommand(),
		PreDeployTimeout: time.Duration(cmd.GetPreDeployTimeoutSeconds()) * time.Second,
	}, func(status, message, containerID, containerName string) {
		sendProgress(status, message, containerID, containerName, imageTag, gitSHA)
	})

	if err != nil {
		sendTerminalProgress("failed", fmt.Sprintf("Deploy failed: %v", err), "", "", imageTag, gitSHA, deployResult, "")
	} else {
		// Send a supplementary "active" message with introspection and digest.
		// The deployer already sent "active" via onProgress, but without extras.
		// The API ignores duplicate "active" transitions but stores attached data.
		if deployResult != nil && (deployResult.Inspection != nil || len(deployResult.Ports) > 0 || deployResult.EffectivePort != int(cmd.GetPort()) || deployResult.ImageDigest != "") {
			sendTerminalProgress("active", "Deployment active (introspection attached)", "", "", imageTag, gitSHA, deployResult, activeDetails)
		}
	}
}

// buildIntrospectionProto converts a DeployResult into a proto ContainerIntrospection.
func buildIntrospectionProto(result *deploy.DeployResult) *clankv1.ContainerIntrospection {
	if result == nil {
		return nil
	}

	intro := &clankv1.ContainerIntrospection{}

	// Discovered ports
	for _, p := range result.Ports {
		intro.DiscoveredPorts = append(intro.DiscoveredPorts, &clankv1.DiscoveredPort{
			Port:     int32(p.Port),
			Protocol: p.Protocol,
			Source:   p.Source,
		})
	}

	// Container inspection
	if result.Inspection != nil {
		intro.ContainerIp = result.Inspection.IP
		intro.Networks = result.Inspection.Networks
		intro.ExitCode = int32(result.Inspection.ExitCode)
		intro.OomKilled = result.Inspection.OOMKilled
	}

	// Image metadata
	if result.ImageMeta != nil {
		for _, p := range result.ImageMeta.ExposedPorts {
			intro.ImageExposePorts = append(intro.ImageExposePorts, int32(p))
		}
		intro.ImageCmd = result.ImageMeta.Cmd
		intro.ImageEntrypoint = result.ImageMeta.Entrypoint
		intro.HasImageHealthcheck = result.ImageMeta.Healthcheck != nil
		intro.ImageVolumes = result.ImageMeta.Volumes
	}

	return intro
}

const (
	containerActionExec     = clankv1.ContainerCommand_Action(4)
	containerExecTimeout    = 60 * time.Second
	containerExecMaxOutSize = 256 * 1024
)

// HandleContainerCommand processes a ContainerCommand (stop/start/restart/remove/exec).
func (h *CommandHandler) HandleContainerCommand(ctx context.Context, stream grpcclient.ConnectStream, cmd *clankv1.ContainerCommand) {
	commandID := cmd.GetCommandId()
	containerName := cmd.GetContainerName()
	action := cmd.GetAction()

	log.Printf("Handling container command %s: %s on %s", commandID, action, containerName)

	if action == containerActionExec {
		h.handleContainerExec(ctx, stream, cmd)
		return
	}

	workDone, ok := h.work.begin()
	if !ok {
		h.sendCommandResult(stream, commandID, false, errRestarting.Error())
		return
	}
	defer workDone()

	var execErr error
	switch action {
	case clankv1.ContainerCommand_STOP:
		execErr = h.docker.StopContainer(ctx, containerName)
	case clankv1.ContainerCommand_START:
		execErr = h.docker.StartContainer(ctx, containerName)
	case clankv1.ContainerCommand_RESTART:
		execErr = h.docker.RestartContainer(ctx, containerName)
	case clankv1.ContainerCommand_REMOVE:
		execErr = h.removeService(ctx, cmd)
	default:
		execErr = fmt.Errorf("unknown action: %v", action)
	}

	success := execErr == nil
	output := ""
	if execErr != nil {
		output = execErr.Error()
		log.Printf("Container command %s failed: %v", commandID, execErr)
	} else {
		output = fmt.Sprintf("Container %s %s successful", containerName, action)
		log.Printf("Container command %s completed successfully", commandID)
	}

	h.sendCommandResult(stream, commandID, success, output)
}

func (h *CommandHandler) handleContainerExec(ctx context.Context, stream grpcclient.ConnectStream, cmd *clankv1.ContainerCommand) {
	commandID := cmd.GetCommandId()

	sendResult := func(success bool, output string) {
		h.sendCommandResult(stream, commandID, success, output)
	}

	argv := cmd.GetVolumeNames()
	if len(argv) == 0 {
		log.Printf("Container exec command %s rejected: empty argv", commandID)
		sendResult(false, "exec command requires non-empty argv")
		return
	}

	target := cmd.GetContainerName()
	if target == "" {
		slug := cmd.GetServiceSlug()
		if slug == "" {
			sendResult(false, "exec command requires container_name or service_slug")
			return
		}
		containers, _, err := h.findServiceContainers(ctx, cmd)
		if err != nil {
			log.Printf("Container exec command %s failed finding container for %s: %v", commandID, slug, err)
			sendResult(false, fmt.Sprintf("finding container for service %s: %v", slug, err))
			return
		}
		for _, c := range containers {
			if c.State == "running" {
				target = c.ContainerID
				break
			}
		}
		if target == "" {
			sendResult(false, fmt.Sprintf("no running container found for service %s", slug))
			return
		}
	}

	execCtx, cancel := context.WithTimeout(ctx, containerExecTimeout)
	defer cancel()

	res, err := h.docker.ExecInContainer(execCtx, target, argv, containerExecMaxOutSize)
	if err != nil {
		log.Printf("Container exec command %s failed on %s: %v", commandID, target, err)
		sendResult(false, err.Error())
		return
	}

	payload := struct {
		ExitCode  int    `json:"exit_code"`
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		Truncated bool   `json:"truncated"`
	}{
		ExitCode:  res.ExitCode,
		Stdout:    sanitizeUTF8(res.Stdout),
		Stderr:    sanitizeUTF8(res.Stderr),
		Truncated: res.Truncated,
	}
	outBytes, err := json.Marshal(payload)
	if err != nil {
		log.Printf("Container exec command %s failed marshaling result: %v", commandID, err)
		sendResult(false, fmt.Sprintf("marshaling exec result: %v", err))
		return
	}

	log.Printf("Container exec command %s completed on %s (exit_code=%d, truncated=%v)", commandID, target, res.ExitCode, res.Truncated)
	sendResult(true, string(outBytes))
}

const (
	// removeTimeout bounds a whole REMOVE command.
	removeTimeout = 10 * time.Minute
	// deployCancelTimeout bounds how long REMOVE waits for a cancelled deploy.
	deployCancelTimeout = 90 * time.Second
)

// removeService handles an explicit REMOVE. The control plane only sends it for
// deleted (or migrated-away) services, so it always wins: an in-flight deploy of
// the service is cancelled, and later deploys wait until the removal is done.
func (h *CommandHandler) removeService(ctx context.Context, cmd *clankv1.ContainerCommand) error {
	// A recycled control-plane stream must not leave a removal half done.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
	defer cancel()

	if slug := cmd.GetServiceSlug(); slug != "" {
		// Checked again below. Doing it here first avoids cancelling another
		// project's deploy for a removal that is then refused.
		if _, _, err := h.findServiceContainers(ctx, cmd); err != nil {
			return err
		}
		finish, err := h.serviceOps.beginRemoval(ctx, slug, deployCancelTimeout)
		if err != nil {
			return fmt.Errorf("waiting to remove %s: %w", slug, err)
		}
		defer finish()
	}
	return h.removeServiceContainers(ctx, cmd)
}

// findServiceContainers returns the containers of the service a command names
// by slug, and whether other services on this host use the same slug. Slugs are
// unique only within a project, so if several services match, the command must
// identify its own by deployment ID or container name. Guessing could hit
// another project's service.
func (h *CommandHandler) findServiceContainers(ctx context.Context, cmd *clankv1.ContainerCommand) (own []docker.ContainerInfo, shared bool, err error) {
	slug := cmd.GetServiceSlug()
	all, err := h.docker.ListContainersByLabel(ctx, "clank.service_slug", slug)
	if err != nil {
		return nil, false, fmt.Errorf("listing containers for slug %s: %w", slug, err)
	}
	if len(all) == 0 {
		return nil, false, nil
	}

	// The container named by the command, or else the best-labelled one.
	ref, identified := all[0], false
	for _, c := range all {
		if (cmd.GetDeploymentId() != "" && c.Labels["clank.deployment_id"] == cmd.GetDeploymentId()) ||
			(cmd.GetContainerName() != "" && c.Name == cmd.GetContainerName()) {
			ref, identified = c, true
			break
		}
		if ref.Labels["clank.service_id"] == "" &&
			(c.Labels["clank.service_id"] != "" || ref.Labels["clank.project_network"] == "") {
			ref = c
		}
	}
	refID, refNetwork := ref.Labels["clank.service_id"], ref.Labels["clank.project_network"]
	for _, c := range all {
		belongs := deploy.BelongsToService(c.Labels, refID, refNetwork)
		if refID == "" && refNetwork == "" {
			// An unlabelled container says nothing about labelled ones.
			belongs = c.Labels["clank.service_id"] == "" && c.Labels["clank.project_network"] == ""
		}
		if belongs {
			own = append(own, c)
		}
	}
	shared = len(own) < len(all)
	if shared && !identified {
		return nil, true, fmt.Errorf("several services on this server are named %q and the command does not say which one it means", slug)
	}
	return own, shared, nil
}

// removeServiceContainers stops and removes all containers of a service,
// then cleans up build images.
func (h *CommandHandler) removeServiceContainers(ctx context.Context, cmd *clankv1.ContainerCommand) error {
	slug := cmd.GetServiceSlug()
	if slug == "" {
		// Fallback: just stop+remove the named container
		name := cmd.GetContainerName()
		if name == "" {
			return fmt.Errorf("REMOVE requires service_slug or container_name")
		}
		return h.docker.StopAndRemove(ctx, name)
	}

	containers, shared, err := h.findServiceContainers(ctx, cmd)
	if err != nil {
		return err
	}

	var lastErr error
	for _, c := range containers {
		id := c.ContainerID
		if id == "" {
			id = c.Name
		}
		shortID := c.ContainerID
		if len(shortID) > 12 {
			shortID = shortID[:12]
		}
		log.Printf("Removing container %s (%s) for service slug %s", c.Name, shortID, slug)
		if err := h.docker.StopAndRemove(ctx, id); err != nil {
			log.Printf("Warning: failed to remove container %s: %v", c.Name, err)
			lastErr = err
		}
	}

	// Remove build images (best-effort). Their names contain only the slug, so
	// keep them while another service may need them.
	if !shared {
		h.docker.RemoveImages(ctx, fmt.Sprintf("clank-%s:", slug))
	}

	// Remove Docker volumes if explicitly requested
	for _, volName := range cmd.GetVolumeNames() {
		if volName == "" {
			continue
		}
		log.Printf("Removing volume %s for service slug %s", volName, slug)
		if err := h.docker.RemoveVolume(ctx, volName); err != nil {
			log.Printf("Warning: failed to remove volume %s: %v", volName, err)
			lastErr = fmt.Errorf("volume %s: %w", volName, err)
		}
	}

	// Best-effort: remove the project network if now empty.
	// Uses the traefik.docker.network label already set on deployed containers.
	if len(containers) > 0 {
		if netName, ok := containers[0].Labels["traefik.docker.network"]; ok && netName != "" {
			nets, listErr := h.docker.ListClankProjectNetworks(ctx)
			if listErr == nil {
				for _, n := range nets {
					if n.Name == netName {
						removed, rmErr := h.docker.RemoveNetworkIfEmpty(ctx, n.ID)
						if rmErr != nil {
							log.Printf("Warning: failed to check/prune network %s: %v", netName, rmErr)
						} else if removed {
							log.Printf("Pruned empty project network %s after service removal", netName)
						}
						break
					}
				}
			}
		}
	}

	if lastErr != nil {
		return fmt.Errorf("some resources failed to remove: %w", lastErr)
	}
	if len(containers) == 0 {
		log.Printf("No containers found for slug %s (already cleaned up)", slug)
	}
	return nil
}

// updateDrainTimeout bounds how long an installed update waits for running work.
// updatePendingDrainTimeout bounds how long finishUpdate tries to flush queued
// results before restarting. Variables so tests need not wait.
var (
	updateDrainTimeout        = detachedDeployTimeout
	updatePendingDrainTimeout = 5 * time.Second
	updatePendingDrainPoll    = 200 * time.Millisecond
	updateAckFlushDelay       = 500 * time.Millisecond
)

// HandleUpdate downloads a new agent binary, replaces the current one, waits
// for running work to finish, sends an ACK to the control plane, and shuts the
// agent down so systemd can restart it with the new version. On transient download failures, retries up to 3 times.
func (h *CommandHandler) HandleUpdate(ctx context.Context, stream grpcclient.ConnectStream, cmd *clankv1.UpdateCommand) {
	newVersion := cmd.GetVersion()
	log.Printf("Self-update: %s → %s", h.currentVersion, newVersion)

	h.updateMu.Lock()
	if h.updateInFlight {
		h.updateMu.Unlock()
		log.Printf("[update] Update already in progress, ignoring concurrent command for %s", newVersion)
		h.sendUpdateResult(stream, newVersion, false, fmt.Errorf("update already in progress"))
		return
	}
	h.updateInFlight = true
	h.updateMu.Unlock()
	defer func() {
		h.updateMu.Lock()
		h.updateInFlight = false
		h.updateMu.Unlock()
	}()

	// Already running this version — nothing to do, don't exit.
	if h.currentVersion == newVersion {
		log.Printf("[update] Already running version %s, skipping", newVersion)
		h.sendUpdateResult(stream, newVersion, true, nil)
		return
	}

	// Write state file before attempting update (for crash recovery).
	// Use the binary directory (always writable under systemd sandbox)
	// instead of cfgDir which may be in a read-only home directory.
	binDir := selfupdate.BinDir()
	selfupdate.SaveState(binDir, &selfupdate.UpdateState{
		Status:      "pending",
		FromVersion: h.currentVersion,
		ToVersion:   newVersion,
		Attempts:    0,
	})

	// Retry loop with backoff for transient failures
	backoffs := []time.Duration{10 * time.Second, 30 * time.Second, 60 * time.Second}
	var lastErr error

retry:
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		if attempt > 0 {
			wait := backoffs[attempt-1]
			log.Printf("[update] Retry %d/%d in %s...", attempt, len(backoffs), wait)
			select {
			case <-ctx.Done():
				break retry // report the last download error
			case <-time.After(wait):
			}
		}

		lastErr = selfupdate.BackupAndApplyContext(
			ctx,
			cmd.GetDownloadUrl(),
			cmd.GetSha256(),
			cmd.GetSignature(),
			h.currentVersion,
			newVersion,
		)

		if lastErr == nil {
			break
		}

		log.Printf("[update] Attempt %d failed: %v", attempt+1, lastErr)

		// Only retry on transient (download) errors
		if !selfupdate.IsRetryable(lastErr) {
			break
		}
	}

	if lastErr != nil {
		// Send failure ACK
		log.Printf("Self-update failed: %v", lastErr)
		selfupdate.ClearState(binDir)
		h.sendUpdateResult(stream, newVersion, false, lastErr)
		return
	}
	h.finishUpdate(ctx, stream, newVersion)
}

// finishUpdate restarts the agent into the version that was just installed.
func (h *CommandHandler) finishUpdate(ctx context.Context, stream grpcclient.ConnectStream, newVersion string) {
	// Restarting now would strand running deploys, backups and restores halfway.
	h.work.close()
	log.Printf("[update] Version %s installed, waiting for running work before restarting", newVersion)
	if !h.work.wait(updateDrainTimeout, ctx.Done()) {
		log.Printf("[update] Work still running, cancelling it to restart")
	}

	// Send success ACK
	h.sendUpdateResult(stream, newVersion, true, nil)

	// Attempt to drain any pending results before restarting; anything left
	// over remains safely persisted in the spool file for the new process.
	h.drainPendingBeforeRestart(ctx, stream)

	// Brief sleep to let the ACK flush on the wire
	if updateAckFlushDelay > 0 {
		time.Sleep(updateAckFlushDelay)
	}

	log.Printf("Self-update to %s complete, shutting down for restart...", newVersion)
	h.restart()
}

// drainPendingBeforeRestart attempts to flush pendingResults on stream,
// retrying briefly up to updatePendingDrainTimeout in case the stream is
// mid-reconnect.
func (h *CommandHandler) drainPendingBeforeRestart(ctx context.Context, stream grpcclient.ConnectStream) {
	if stream == nil || h.PendingResultCount() == 0 {
		return
	}
	deadline := time.NewTimer(updatePendingDrainTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(updatePendingDrainPoll)
	defer ticker.Stop()

	for {
		h.DrainPendingResults(stream)
		if h.PendingResultCount() == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			log.Printf("[update] %d pending result(s) still queued after %s; leaving in spool for restart", h.PendingResultCount(), updatePendingDrainTimeout)
			return
		case <-ticker.C:
		}
	}
}

// sendUpdateResult sends an UpdateResult message back to the control plane.
func (h *CommandHandler) sendUpdateResult(stream grpcclient.ConnectStream, toVersion string, success bool, err error) {
	result := &clankv1.UpdateResult{
		FromVersion: h.currentVersion,
		ToVersion:   toVersion,
		Success:     success,
	}
	if err != nil {
		result.ErrorMessage = sanitizeUTF8(err.Error())
		result.FailedPhase = selfupdate.ErrorPhase(err)
	}

	msg := &clankv1.AgentMessage{
		Payload: &clankv1.AgentMessage_UpdateResult{
			UpdateResult: result,
		},
	}
	h.sendResult(stream, msg)
}

// infraContext returns a bounded context for reconfiguring Traefik or
// cloudflared. It outlives the control-plane stream, which is often recycled
// before an image pull finishes.
func infraContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
}

// HandleEndpoint processes an EndpointCommand (ensure/disable/doctor).
func (h *CommandHandler) HandleEndpoint(ctx context.Context, stream grpcclient.ConnectStream, cmd *clankv1.EndpointCommand) {
	cfg := endpoint.ProviderConfig{
		EndpointID:  cmd.GetEndpointId(),
		ServiceSlug: cmd.GetServiceSlug(),
		Hostname:    cmd.GetHostname(),
		PathPrefix:  cmd.GetPathPrefix(),
		Port:        int(cmd.GetPort()),
		TLSMode:     cmd.GetTlsMode(),
		Config:      cmd.GetProviderConfig(),
	}

	providerName := cmd.GetProvider()

	workDone, ok := h.work.begin()
	if !ok {
		h.sendEndpointStatus(stream, cmd, &endpoint.ProviderStatus{Status: "error", Message: errRestarting.Error()})
		return
	}
	defer workDone()

	// For public_direct, ensure Traefik has ACME before proceeding
	if providerName == "public_direct" && cmd.GetAction() == clankv1.EndpointCommand_ENSURE {
		if hasACME, err := h.docker.HasACME(ctx); err != nil {
			log.Printf("Warning: could not check Traefik ACME configuration, leaving it as is: %v", err)
		} else if !hasACME {
			log.Printf("Upgrading Traefik to ACME for public_direct endpoint")
			netInfo := sysinfo.CollectNetworkInfo()
			acmeCtx, cancel := infraContext(ctx)
			if err := h.docker.ReconfigureTraefikACME(acmeCtx, netInfo.TraefikBindIPs()); err != nil {
				log.Printf("Warning: ACME reconfiguration failed: %v", err)
			}
			cancel()
		}
	}

	var result *endpoint.ProviderStatus
	var err error

	switch cmd.GetAction() {
	case clankv1.EndpointCommand_ENSURE:
		result, err = h.endpointMgr.HandleEnsure(ctx, cfg, providerName)
	case clankv1.EndpointCommand_DISABLE:
		result, err = h.endpointMgr.HandleDisable(ctx, cfg, providerName)
	case clankv1.EndpointCommand_DOCTOR:
		result, err = h.endpointMgr.HandleDoctor(ctx, cfg, providerName)
	default:
		log.Printf("Unknown endpoint action: %v", cmd.GetAction())
		return
	}

	if err != nil {
		result = &endpoint.ProviderStatus{
			Status:  "error",
			Message: fmt.Sprintf("Endpoint operation failed: %v", err),
		}
	}

	h.sendEndpointStatus(stream, cmd, result)
}

// sendEndpointStatus reports the outcome of an EndpointCommand.
func (h *CommandHandler) sendEndpointStatus(stream grpcclient.ConnectStream, cmd *clankv1.EndpointCommand, result *endpoint.ProviderStatus) {
	diagnostics := result.Diagnostics
	if diagnostics == nil {
		diagnostics = map[string]string{}
	}

	msg := &clankv1.AgentMessage{
		Payload: &clankv1.AgentMessage_EndpointStatus{
			EndpointStatus: &clankv1.EndpointStatus{
				CommandId:    cmd.GetCommandId(),
				EndpointId:   cmd.GetEndpointId(),
				Status:       result.Status,
				Message:      sanitizeUTF8(result.Message),
				ResolvedUrl:  result.ResolvedURL,
				VerifiedBy:   result.VerifiedBy,
				RouteStatus:  result.RouteStatus,
				PublicStatus: result.PublicStatus,
				Diagnostics:  diagnostics,
			},
		},
	}
	h.sendResult(stream, msg)
}

// HandleMaintenance processes bounded Docker maintenance commands.
func (h *CommandHandler) HandleMaintenance(ctx context.Context, stream grpcclient.ConnectStream, cmd *clankv1.MaintenanceCommand) {
	log.Printf("Handling maintenance command %s: %s", cmd.GetCommandId(), cmd.GetAction())

	workDone, ok := h.work.begin()
	if !ok {
		h.sendCommandResult(stream, cmd.GetCommandId(), false, errRestarting.Error())
		return
	}
	defer workDone()

	var (
		result any
		err    error
	)

	switch cmd.GetAction() {
	case clankv1.MaintenanceCommand_PREVIEW_DOCKER_CLEANUP:
		result, err = h.docker.PreviewCleanup(ctx, cmd.GetProtectedImageRefs())
	case clankv1.MaintenanceCommand_APPLY_DOCKER_CLEANUP:
		result, err = h.docker.ApplyCleanup(ctx, cmd.GetProtectedImageRefs())
	case clankv1.MaintenanceCommand_CREATE_RETENTION_CANARY:
		result, err = h.docker.CreateRetentionCanary(
			ctx,
			cmd.GetRetentionCanaryId(),
			cmd.GetRetentionCanaryImageRef(),
		)
	case clankv1.MaintenanceCommand_UPDATE_PROXY:
		err = h.proxyUpdater.Update(ctx, cmd.GetCommandId())
	default:
		err = fmt.Errorf("unknown maintenance action: %v", cmd.GetAction())
	}

	success := err == nil
	output := ""
	if err != nil {
		output = err.Error()
	} else if result != nil {
		payload, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			success = false
			output = fmt.Sprintf("marshal maintenance result: %v", marshalErr)
		} else {
			output = string(payload)
		}
	}

	h.sendCommandResult(stream, cmd.GetCommandId(), success, output)
}

// HandleTunnelConfig saves tunnel credentials and starts cloudflared.
func (h *CommandHandler) HandleTunnelConfig(ctx context.Context, cfg *clankv1.TunnelConfig) {
	token := cfg.GetTunnelToken()
	tunnelID := cfg.GetTunnelId()
	log.Printf("Configuring tunnel %s", tunnelID)

	// Persist to agent config so cloudflared auto-starts on restart. Credential
	// rotation uses the same lock, preventing either update from clobbering the
	// other's durable state.
	h.cfgMu.Lock()
	updated := *h.cfg
	updated.TunnelToken = token
	updated.TunnelID = tunnelID
	err := SaveConfig(h.cfgDir, &updated)
	if err == nil {
		h.cfg.TunnelToken = token
		h.cfg.TunnelID = tunnelID
	}
	h.cfgMu.Unlock()
	if err != nil {
		log.Printf("Warning: failed to save tunnel config: %v", err)
	}

	// Start or restart cloudflared
	infraCtx, cancel := infraContext(ctx)
	defer cancel()
	if err := h.docker.EnsureCloudflared(infraCtx, token); err != nil {
		log.Printf("Error starting cloudflared: %v", err)
	}
}

// HandleBackup processes a BackupCommand — executes backup and reports result.
func (h *CommandHandler) HandleBackup(ctx context.Context, stream grpcclient.ConnectStream, cmd *clankv1.BackupCommand) {
	log.Printf("Handling backup command %s for service %s (type: %s)",
		cmd.GetCommandId(), cmd.GetServiceSlug(), cmd.GetBackupType())

	var result *clankv1.BackupResult
	if workDone, ok := h.work.begin(); ok {
		defer workDone()
		opCtx := ctx
		var finishOp func()
		var opErr error
		if slug := cmd.GetServiceSlug(); slug != "" && !cmd.GetDeleteOnly() {
			opCtx, finishOp, opErr = h.serviceOps.beginBackup(ctx, slug)
		}
		if opErr != nil {
			result = &clankv1.BackupResult{
				CommandId:    cmd.GetCommandId(),
				BackupId:     cmd.GetBackupId(),
				ErrorMessage: fmt.Sprintf("waiting for service %s operations: %v", cmd.GetServiceSlug(), opErr),
			}
		} else {
			if finishOp != nil {
				defer finishOp()
			}
			result = backup.NewExecutor(h.docker).Execute(opCtx, cmd)
		}
	} else {
		result = &clankv1.BackupResult{
			CommandId: cmd.GetCommandId(), BackupId: cmd.GetBackupId(), ErrorMessage: errRestarting.Error(),
		}
	}

	// Sanitize error message for proto marshaling safety
	if result.ErrorMessage != "" {
		result.ErrorMessage = sanitizeUTF8(result.ErrorMessage)
	}

	if result.Success {
		log.Printf("Backup %s completed: %d bytes, %d files",
			cmd.GetBackupId(), result.SizeBytes, len(result.Files))
	} else {
		log.Printf("Backup %s failed: %s", cmd.GetBackupId(), result.ErrorMessage)
	}

	msg := &clankv1.AgentMessage{
		Payload: &clankv1.AgentMessage_BackupResult{
			BackupResult: result,
		},
	}
	h.sendResult(stream, msg)
}

// HandlePushImage tags a local image and pushes it to the Clank registry.
func (h *CommandHandler) HandlePushImage(ctx context.Context, stream grpcclient.ConnectStream, cmd *clankv1.PushImageCommand) {
	log.Printf("Push image: deployment=%s source=%s target=%s",
		cmd.DeploymentId, cmd.SourceImage, cmd.TargetImage)

	sendResult := func(success bool, errMsg, digest string) {
		msg := &clankv1.AgentMessage{
			Payload: &clankv1.AgentMessage_PushImageResult{
				PushImageResult: &clankv1.PushImageResult{
					DeploymentId: cmd.DeploymentId,
					Success:      success,
					ErrorMessage: sanitizeUTF8(errMsg),
					ImageDigest:  digest,
				},
			},
		}
		h.sendResult(stream, msg)
	}

	workDone, ok := h.work.begin()
	if !ok {
		sendResult(false, errRestarting.Error(), "")
		return
	}
	defer workDone()

	// Resolve registry auth — prefer command-supplied, fallback to config.
	var auth *docker.RegistryAuth
	if cmd.RegistryAuth != "" {
		decoded := docker.DecodeRegistryAuth(cmd.RegistryAuth)
		if decoded != nil {
			auth = decoded
		}
	}
	if auth == nil && h.cfg.RegistryUsername != "" {
		auth = &docker.RegistryAuth{
			Username: h.cfg.RegistryUsername,
			Password: h.cfg.RegistryPassword,
		}
	}

	onLog := func(msg string) { log.Printf("[push] %s", msg) }

	// Tag local image with registry target
	if err := h.docker.TagImage(ctx, cmd.SourceImage, cmd.TargetImage); err != nil {
		sendResult(false, fmt.Sprintf("tag failed: %v", err), "")
		return
	}

	// Push to registry
	if err := h.docker.PushImage(ctx, cmd.TargetImage, auth, onLog); err != nil {
		sendResult(false, fmt.Sprintf("push failed: %v", err), "")
		return
	}

	// Get digest of pushed image
	digest, err := h.docker.GetImageDigest(ctx, cmd.TargetImage)
	if err != nil {
		log.Printf("Warning: push succeeded but digest lookup failed: %v", err)
		digest = ""
	}

	sendResult(true, "", digest)
}
