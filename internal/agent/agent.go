package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/clankhost/clank-agent/internal/build"
	"github.com/clankhost/clank-agent/internal/certs"
	"github.com/clankhost/clank-agent/internal/deploy"
	"github.com/clankhost/clank-agent/internal/docker"
	"github.com/clankhost/clank-agent/internal/grpcclient"
	"github.com/clankhost/clank-agent/internal/logs"
	"github.com/clankhost/clank-agent/internal/metrics"
	"github.com/clankhost/clank-agent/internal/selfupdate"
	"github.com/clankhost/clank-agent/internal/sysinfo"
	clankv1 "github.com/clankhost/clank-agent/gen/clank/v1"
	"google.golang.org/grpc"
)

const (
	heartbeatInterval     = 30 * time.Second
	reconnectBaseWait     = 2 * time.Second
	reconnectMaxWait      = 60 * time.Second
	detachedDeployTimeout = 30 * time.Minute
)

const streamReconnectWait = 5 * time.Second

// Agent manages the lifecycle of the gRPC connection and heartbeat loop.
type Agent struct {
	rootCtx      context.Context
	cfg          *Config
	cfgMu        *sync.RWMutex
	credentialMu sync.Mutex
	cfgDir       string
	agentVersion string
	certStore    *certs.Store
	dockerMgr    *docker.Manager
	builder      *build.Builder
	deployer     *deploy.Deployer
	handler      *CommandHandler
	logCollector *logs.Collector
	metCollector *metrics.Collector
	streams      streamRouter
}

// New creates a new Agent from the given config.
func New(cfg *Config, agentVersion string, cfgDir string) (*Agent, error) {
	store := certs.NewStore(cfg.CertDir)
	// Cert files are required for mTLS mode; tunnel mode uses JWT instead
	if cfg.AuthMode != "token" && !store.Exists() {
		return nil, fmt.Errorf("certificates not found in %s — run 'clank-agent enroll' first", cfg.CertDir)
	}

	// Initialize Docker manager
	dockerMgr, err := docker.NewManager()
	if err != nil {
		return nil, fmt.Errorf("initializing docker: %w", err)
	}

	b := build.NewBuilder(dockerMgr)
	d := deploy.NewDeployer(dockerMgr)
	lc := logs.NewCollector(dockerMgr)
	mc := metrics.NewCollector(dockerMgr, cfg.ServerID)
	cfgMu := &sync.RWMutex{}
	h := NewCommandHandler(dockerMgr, b, d, cfg, cfgMu, cfgDir, agentVersion, lc)

	a := &Agent{
		cfg:          cfg,
		cfgMu:        cfgMu,
		cfgDir:       cfgDir,
		agentVersion: agentVersion,
		certStore:    store,
		dockerMgr:    dockerMgr,
		builder:      b,
		deployer:     d,
		handler:      h,
		logCollector: lc,
		metCollector: mc,
	}
	h.SetPTYSender(func(out *clankv1.PtyOutput) {
		if err := a.streams.send(&clankv1.AgentMessage{
			Payload: &clankv1.AgentMessage_PtyOutput{PtyOutput: out},
		}); err != nil {
			log.Printf("[pty] Failed to send PTY output for session %s: %v", out.GetSessionId(), err)
		}
	})
	return a, nil
}

// Run connects to the control plane and runs the heartbeat loop.
// It reconnects on errors with exponential backoff.
// Returns when ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	a.rootCtx = ctx
	defer a.handler.CloseAllPTY()

	// Post-update self-check: verify the new binary can connect.
	// If this fails repeatedly, roll back to the previous binary.
	a.checkPendingUpdate(ctx)

	// Ensure Traefik is running on this host (bind to LAN IP to avoid Tailscale port conflicts)
	netInfo := sysinfo.CollectNetworkInfo()
	if err := a.dockerMgr.EnsureTraefik(ctx, netInfo.TraefikBindIP()); err != nil {
		log.Printf("Warning: could not ensure Traefik is running: %v", err)
	}

	// Reconnect Traefik to project networks of running containers
	// (lost on Traefik restart)
	a.reconnectTraefikToProjectNetworks(ctx)

	// Start cloudflared if tunnel config was persisted from a previous run
	if a.cfg.TunnelToken != "" {
		if err := a.dockerMgr.EnsureCloudflared(ctx, a.cfg.TunnelToken); err != nil {
			log.Printf("Warning: could not start cloudflared: %v", err)
		}
	}

	// Start log and metrics collectors (survive reconnections)
	go a.logCollector.Run(ctx)
	go a.metCollector.Run(ctx)

	// Start periodic network pruning to prevent address pool exhaustion
	go a.runNetworkPruner(ctx)

	wait := reconnectBaseWait
	quiet := false // first connection always logs

	for {
		if err := a.recoverCredentials(ctx, false); err != nil {
			log.Printf("[credentials] Automatic recovery pending: %v", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
			if wait < reconnectMaxWait {
				wait *= 2
			}
			continue
		}
		connStart := time.Now()
		err := a.connectAndStream(ctx, quiet)
		if ctx.Err() != nil {
			// Graceful shutdown
			return nil
		}

		if errors.Is(err, grpcclient.ErrCredentialRotated) {
			wait = reconnectBaseWait
			quiet = true
			continue
		}
		if err != nil && isAuthenticationFailure(err) {
			if recoverErr := a.recoverCredentials(ctx, true); recoverErr == nil {
				wait = reconnectBaseWait
				quiet = false
				continue
			} else {
				log.Printf("[credentials] Authenticated channel unavailable and recovery failed: %v", recoverErr)
			}
		}

		connDuration := time.Since(connStart)
		healthyConn := connDuration >= heartbeatInterval
		expectedDisconnect := err != nil && isExpectedDisconnect(err)

		// Silent reconnect: expected CF tunnel cycling after a healthy connection.
		// All other cases get full logging and backoff.
		silentReconnect := expectedDisconnect && healthyConn

		// Reset backoff if the connection was healthy (lasted at least one
		// heartbeat cycle). Only escalate for rapid failures.
		if healthyConn {
			wait = reconnectBaseWait
		}

		if !silentReconnect {
			// Log the error (real failure or rapid expected disconnect)
			if err != nil {
				log.Printf("Connection lost: %v", err)
			}

			// Apply jittered backoff
			jittered := time.Duration(rand.Int63n(int64(wait)))
			log.Printf("Reconnecting in %s...", jittered)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(jittered):
			}

			// Escalate backoff only for unhealthy connections
			if !healthyConn {
				wait = wait * 2
				if wait > reconnectMaxWait {
					wait = reconnectMaxWait
				}
			}
		}

		// Suppress connect logs on next iteration for silent reconnects
		quiet = silentReconnect
	}
}

// isExpectedDisconnect returns true for errors caused by Cloudflare Tunnel
// cycling connections. CF terminates long-lived gRPC streams in two ways:
//   - HTTP 524 "A Timeout Occurred" (CF's connection timeout)
//   - RST_STREAM with INTERNAL_ERROR (HTTP/2 stream reset)
//
// Both are normal for tunneled connections and don't indicate a real problem.
func isExpectedDisconnect(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "524") ||
		strings.Contains(msg, "RST_STREAM")
}

func isAuthenticationFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unauthenticated") || strings.Contains(msg, "permissiondenied") || strings.Contains(msg, "permission denied")
}

// connectAndStream establishes the bidi stream and runs the heartbeat loop.
// When quiet is true, suppresses connection/heartbeat logs (used for expected
// Cloudflare Tunnel reconnects that shouldn't alarm users).
func (a *Agent) connectAndStream(ctx context.Context, quiet bool) error {
	var conn *grpc.ClientConn
	var err error

	cfg := a.credentialSnapshot()
	if cfg.AuthMode == "token" {
		// Tunnel mode: standard TLS + JWT bearer token
		conn, err = grpcclient.DialTunnelWithAuth(cfg.GRPCEndpoint, cfg.AuthToken)
	} else {
		// Direct mode: mTLS with client certificate
		tlsCreds, credErr := a.certStore.TransportCredentials()
		if credErr != nil {
			return fmt.Errorf("loading TLS credentials: %w", credErr)
		}
		conn, err = grpcclient.Dial(cfg.GRPCEndpoint, tlsCreds)
	}
	if err != nil {
		return fmt.Errorf("dialing %s: %w", cfg.GRPCEndpoint, err)
	}
	defer conn.Close()

	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()

	raw, err := grpcclient.OpenConnectStream(streamCtx, conn)
	if err != nil {
		return fmt.Errorf("opening stream: %w", err)
	}
	// Heartbeats and draining stay on this connection's own stream so a
	// failed heartbeat still ends it; command handlers get a routed stream
	// whose sends follow the live connection across reconnects.
	stream := a.streams.attach(raw)
	// Do NOT close PTY sessions on stream recycle (e.g. Cloudflare ~2m RST_STREAM);
	// streamRouter transparently re-attaches them to the next live stream, and
	// Run() closes all PTY sessions on actual agent shutdown.
	defer a.streams.detach(stream)

	if !quiet {
		log.Println("Connected to control plane")
	}

	// Drain any deploy results queued from a previous broken connection.
	// This ensures the API learns about deploys that completed while
	// the stream was down (e.g., Cloudflare RST_STREAM mid-deploy).
	a.handler.DrainPendingResults(stream)

	// Buffer capacity 2 ensures both sendHeartbeats and ReceiveCommands can
	// deliver their terminal error without leaking a goroutine on disconnect.
	errCh := make(chan error, 2)
	go func() {
		errCh <- a.sendHeartbeats(streamCtx, stream, quiet)
	}()

	// Receive loop — listen for commands from control plane
	handlers := a.commandHandlers()
	go func() {
		errCh <- grpcclient.ReceiveCommands(streamCtx, a.streams.routed(stream), handlers)
	}()

	// Start log and metrics streamers (per-connection, cancelled on disconnect)
	go a.runLogStreamer(streamCtx, conn)
	go a.runMetricStreamer(streamCtx, conn)

	// Wait for either goroutine to finish or context cancellation
	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return err
	}
}

// detachedCommandContext returns a bounded context derived from the agent's
// root lifecycle context rather than the per-connection gRPC stream context.
// This ensures in-flight Docker builds, deploys, pushes, and backups survive
// gRPC stream disconnects/reconnects and are only cancelled on agent shutdown
// or when detachedDeployTimeout elapses.
func (a *Agent) detachedCommandContext() (context.Context, context.CancelFunc) {
	base := a.rootCtx
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(base, detachedDeployTimeout)
}

func (a *Agent) commandHandlers() grpcclient.CommandHandlers {
	return grpcclient.CommandHandlers{
		OnDeploy: func(_ context.Context, stream grpcclient.ConnectStream, cmd *clankv1.DeployCommand) {
			deployCtx, cancel := a.detachedCommandContext()
			defer cancel()
			a.handler.HandleDeploy(deployCtx, stream, cmd)
		},
		OnContainerCommand: a.handler.HandleContainerCommand,
		OnTunnelConfig:     a.handler.HandleTunnelConfig,
		OnUpdate:           a.handler.HandleUpdate,
		OnEndpoint:         a.handler.HandleEndpoint,
		OnBackup: func(_ context.Context, stream grpcclient.ConnectStream, cmd *clankv1.BackupCommand) {
			backupCtx, cancel := a.detachedCommandContext()
			defer cancel()
			a.handler.HandleBackup(backupCtx, stream, cmd)
		},
		OnPushImage: func(_ context.Context, stream grpcclient.ConnectStream, cmd *clankv1.PushImageCommand) {
			pushCtx, cancel := a.detachedCommandContext()
			defer cancel()
			a.handler.HandlePushImage(pushCtx, stream, cmd)
		},
		OnMaintenance:        a.handler.HandleMaintenance,
		OnCredentialRotation: a.handleCredentialRotation,
		OnPtyCommand: func(ctx context.Context, _ grpcclient.ConnectStream, cmd *clankv1.PtyCommand) {
			a.handler.HandlePtyCommand(ctx, cmd)
		},
	}
}

// runLogStreamer sends log entries to the control plane, reconnecting the
// stream on failure. The underlying log collector channel survives reconnects.
func (a *Agent) runLogStreamer(ctx context.Context, conn *grpc.ClientConn) {
	for {
		err := grpcclient.StreamLogs(ctx, conn, a.logCollector.Entries())
		if ctx.Err() != nil {
			return
		}
		jitter := streamReconnectWait + time.Duration(rand.Int63n(int64(3*time.Second)))
		log.Printf("[logs] Stream disconnected: %v, reconnecting in %s...", err, jitter)
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter):
		}
	}
}

// runMetricStreamer sends metric batches to the control plane, reconnecting
// the stream on failure.
func (a *Agent) runMetricStreamer(ctx context.Context, conn *grpc.ClientConn) {
	for {
		err := grpcclient.StreamMetrics(ctx, conn, a.metCollector.Batches())
		if ctx.Err() != nil {
			return
		}
		jitter := streamReconnectWait + time.Duration(rand.Int63n(int64(3*time.Second)))
		log.Printf("[metrics] Stream disconnected: %v, reconnecting in %s...", err, jitter)
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter):
		}
	}
}

func (a *Agent) sendHeartbeats(ctx context.Context, stream grpcclient.ConnectStream, quiet bool) error {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	// Send initial heartbeat immediately
	info, containers := a.collectInfo()
	if err := grpcclient.SendHeartbeat(stream, info, containers); err != nil {
		return fmt.Errorf("sending heartbeat: %w", err)
	}
	if !quiet {
		log.Println("Sent initial heartbeat")
	}
	if err := a.maybeRequestCredentialRenewal(stream); err != nil {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			info, containers := a.collectInfo()
			if err := grpcclient.SendHeartbeat(stream, info, containers); err != nil {
				return fmt.Errorf("sending heartbeat: %w", err)
			}
			log.Println("Heartbeat sent")
			if err := a.maybeRequestCredentialRenewal(stream); err != nil {
				return err
			}

			// Drain any pending results from deploys that completed while
			// the previous stream was down. This handles the race where a
			// deploy finishes after DrainPendingResults already ran at
			// connection start — without this, results sit in the queue
			// until the next reconnect.
			a.handler.DrainPendingResults(stream)
		}
	}
}

// checkPendingUpdate handles post-update verification after a binary replacement.
// If an update-state.json file exists with status "pending", the agent verifies
// connectivity to the control plane. After 3 failed attempts, it rolls back
// to the previous binary and exits (systemd restarts with the old version).
func (a *Agent) checkPendingUpdate(ctx context.Context) {
	// State and backups live next to the binary (always writable under
	// systemd sandbox), not in cfgDir which may be read-only.
	binDir := selfupdate.BinDir()
	state := selfupdate.LoadState(binDir)
	if state == nil || state.Status != "pending" {
		return
	}

	state.Attempts++
	log.Printf("[update] Post-update check (attempt %d/3): verifying connectivity...", state.Attempts)

	if state.Attempts > 3 {
		log.Printf("[update] Too many failed startup attempts — rolling back")
		if err := selfupdate.Rollback(); err != nil {
			log.Printf("[update] Rollback failed: %v", err)
		}
		selfupdate.ClearState(binDir)
		log.Printf("[update] Exiting for systemd restart with previous binary")
		os.Exit(1)
	}

	// Save incremented attempt count before connectivity test
	selfupdate.SaveState(binDir, state)

	// Verify we can reach the control plane
	if a.verifyConnectivity(ctx) {
		log.Printf("[update] Connectivity verified — update from %s to %s confirmed", state.FromVersion, state.ToVersion)
		selfupdate.ClearState(binDir)
		selfupdate.CleanupBackup()
	} else {
		log.Printf("[update] Connectivity check failed (attempt %d/3)", state.Attempts)
		// Don't rollback yet — let next restart increment attempts
	}
}

// verifyConnectivity attempts to dial the gRPC endpoint and open a stream
// within a 30-second timeout. Returns true if successful.
func (a *Agent) verifyConnectivity(ctx context.Context) bool {
	verifyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var conn *grpc.ClientConn
	var err error

	cfg := a.credentialSnapshot()
	if cfg.AuthMode == "token" {
		conn, err = grpcclient.DialTunnelWithAuth(cfg.GRPCEndpoint, cfg.AuthToken)
	} else {
		tlsCreds, credErr := a.certStore.TransportCredentials()
		if credErr != nil {
			log.Printf("[update] Failed to load TLS credentials: %v", credErr)
			return false
		}
		conn, err = grpcclient.Dial(cfg.GRPCEndpoint, tlsCreds)
	}
	if err != nil {
		log.Printf("[update] Failed to dial control plane: %v", err)
		return false
	}
	defer conn.Close()

	stream, err := grpcclient.OpenConnectStream(verifyCtx, conn)
	if err != nil {
		log.Printf("[update] Failed to open stream: %v", err)
		return false
	}

	// Send a single heartbeat to confirm the stream works
	info, containers := a.collectInfo()
	if err := grpcclient.SendHeartbeat(stream, info, containers); err != nil {
		log.Printf("[update] Failed to send heartbeat: %v", err)
		return false
	}

	return true
}

func (a *Agent) collectInfo() (*sysinfo.Info, []sysinfo.ContainerStatus) {
	info := sysinfo.Collect()
	info.AgentVersion = a.agentVersion

	// Collect managed container statuses for heartbeat
	var statuses []sysinfo.ContainerStatus
	managed, err := a.dockerMgr.ListManagedContainers(context.Background())
	if err == nil {
		for _, c := range managed {
			statuses = append(statuses, sysinfo.ContainerStatus{
				ContainerID: c.ContainerID,
				Name:        c.Name,
				State:       c.State,
				Image:       c.Image,
			})
		}
	}

	return info, statuses
}

const networkPruneInterval = 30 * time.Minute

// runNetworkPruner periodically removes empty clank-project-* networks
// to prevent Docker address pool exhaustion.
func (a *Agent) runNetworkPruner(ctx context.Context) {
	// Let deploys settle after agent restart before first prune
	select {
	case <-ctx.Done():
		return
	case <-time.After(2 * time.Minute):
	}
	a.pruneOrphanedNetworks(ctx)

	ticker := time.NewTicker(networkPruneInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.pruneOrphanedNetworks(ctx)
		}
	}
}

// pruneOrphanedNetworks removes clank-project-* networks that have no
// connected containers. Never touches non-clank networks or clank-services.
func (a *Agent) pruneOrphanedNetworks(ctx context.Context) {
	networks, err := a.dockerMgr.ListClankProjectNetworks(ctx)
	if err != nil {
		log.Printf("[network-prune] Failed to list networks: %v", err)
		return
	}

	pruned := 0
	for _, net := range networks {
		removed, err := a.dockerMgr.RemoveNetworkIfEmpty(ctx, net.ID)
		if err != nil {
			log.Printf("[network-prune] Error pruning %s: %v", net.Name, err)
			continue
		}
		if removed {
			log.Printf("[network-prune] Removed empty network %s", net.Name)
			pruned++
		}
	}

	if pruned > 0 {
		log.Printf("[network-prune] Pruned %d empty network(s)", pruned)
	}
}

// reconnectTraefikToProjectNetworks inspects all managed containers and all
// clank-project-* networks with running containers, ensuring Traefik is
// connected to each active project network. This recovers from Traefik restarts
// which lose dynamic network connections.
func (a *Agent) reconnectTraefikToProjectNetworks(ctx context.Context) {
	traefikID := a.dockerMgr.FindTraefikContainer(ctx)
	if traefikID == "" {
		return
	}

	seen := map[string]bool{}
	connect := func(netName string) {
		if netName == "" || seen[netName] {
			return
		}
		seen[netName] = true
		if err := a.dockerMgr.ConnectToNetworkIfNeeded(ctx, traefikID, netName); err != nil {
			log.Printf("Warning: could not reconnect Traefik to %s: %v", netName, err)
		} else {
			log.Printf("Traefik reconnected to project network %s", netName)
		}
	}

	managed, err := a.dockerMgr.ListManagedContainers(ctx)
	if err != nil {
		log.Printf("Warning: could not list containers for Traefik reconnection: %v", err)
	} else {
		for _, c := range managed {
			connect(c.Labels["traefik.docker.network"])
			connect(c.Labels["clank.project_network"])
		}
	}

	networks, err := a.dockerMgr.ListClankProjectNetworks(ctx)
	if err != nil {
		log.Printf("Warning: could not list project networks for Traefik reconnection: %v", err)
		return
	}
	for _, n := range networks {
		if seen[n.Name] {
			continue
		}
		hasContainers, err := a.dockerMgr.NetworkHasOtherContainers(ctx, n.ID, traefikID)
		if err != nil {
			log.Printf("Warning: could not inspect network %s for Traefik reconnection: %v", n.Name, err)
			continue
		}
		if hasContainers {
			connect(n.Name)
		}
	}
}
