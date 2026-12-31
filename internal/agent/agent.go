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

	clankv1 "github.com/clankhost/clank-agent/gen/clank/v1"
	"github.com/clankhost/clank-agent/internal/build"
	"github.com/clankhost/clank-agent/internal/certs"
	"github.com/clankhost/clank-agent/internal/certwatch"
	"github.com/clankhost/clank-agent/internal/deploy"
	"github.com/clankhost/clank-agent/internal/docker"
	"github.com/clankhost/clank-agent/internal/grpcclient"
	"github.com/clankhost/clank-agent/internal/logs"
	"github.com/clankhost/clank-agent/internal/metrics"
	"github.com/clankhost/clank-agent/internal/selfupdate"
	"github.com/clankhost/clank-agent/internal/sysinfo"
	"google.golang.org/grpc"
)

const (
	heartbeatInterval     = 30 * time.Second
	reconnectBaseWait     = 2 * time.Second
	reconnectMaxWait      = 60 * time.Second
	detachedDeployTimeout = 30 * time.Minute
)

const (
	// detachedUpdateTimeout covers downloading an update with retries and then
	// waiting updateDrainTimeout for running work.
	detachedUpdateTimeout = time.Hour
	// shutdownGrace is how long a stopping agent waits for cancelled work to
	// clean up after itself. It must stay below the service's TimeoutStopSec (30s).
	shutdownGrace = 25 * time.Second
)

const streamReconnectWait = 5 * time.Second

// updateGraceWindow is how long a freshly updated binary has to establish a
// healthy control-plane connection. Long enough to ride out a control-plane
// deploy and a slow Traefik pull at startup.
const updateGraceWindow = 10 * time.Minute

// updateHealthyAfter is how long a stream must stay open to count as healthy.
// Variable so tests need not wait.
var updateHealthyAfter = heartbeatInterval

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
	updateGuard  *selfupdate.Guard // nil unless a self-update awaits confirmation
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
	ctx, cancel := context.WithCancel(ctx)
	// Cancelled deploys still have to remove their half-started containers.
	defer func() {
		a.handler.work.close()
		cancel()
		if !a.handler.work.wait(shutdownGrace, nil) {
			log.Printf("Warning: work still running after %s, exiting anyway", shutdownGrace)
		}
	}()
	a.rootCtx = ctx
	// A deploy during the swap may have attached its network to the old Traefik.
	a.handler.proxyUpdater.Reconnect = a.reconnectTraefikToProjectNetworks
	a.handler.restart = cancel // the service manager starts the agent again
	defer a.handler.CloseAllPTY()

	// After a self-update, roll back unless a control-plane connection proves
	// healthy within the grace window. Started first so that a hang in the
	// setup below is covered too.
	if a.updateGuard != nil {
		go a.updateGuard.Watch(ctx, updateGraceWindow, func() { os.Exit(1) })
	}

	// Ensure Traefik is running on this host (bind to LAN IP to avoid Tailscale port conflicts)
	netInfo := sysinfo.CollectNetworkInfo()
	if err := a.dockerMgr.EnsureTraefik(ctx, netInfo.TraefikBindIPs()); err != nil {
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

	// Start periodic network and BuildKit cache pruning
	go a.runNetworkPruner(ctx)
	go a.runBuildCachePruner(ctx)

	// Retry HTTPS certificates that Traefik failed to get
	go certwatch.New(a.dockerMgr).Run(ctx)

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
				log.Printf("[credentials] Credentials recovered; reconnecting with backoff")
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

	if a.updateGuard != nil {
		go a.confirmUpdateWhenHealthy(streamCtx)
	}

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
	return context.WithTimeout(a.rootContext(), detachedDeployTimeout)
}

// rootContext returns the agent's lifecycle context.
func (a *Agent) rootContext() context.Context {
	if a.rootCtx == nil {
		return context.Background()
	}
	return a.rootCtx
}

// detached adapts a command handler to run on detachedCommandContext.
func detached[C any](a *Agent, handle func(context.Context, grpcclient.ConnectStream, C)) func(context.Context, grpcclient.ConnectStream, C) {
	return func(_ context.Context, stream grpcclient.ConnectStream, cmd C) {
		ctx, cancel := a.detachedCommandContext()
		defer cancel()
		handle(ctx, stream, cmd)
	}
}

func (a *Agent) commandHandlers() grpcclient.CommandHandlers {
	return grpcclient.CommandHandlers{
		OnDeploy: func(_ context.Context, stream grpcclient.ConnectStream, cmd *clankv1.DeployCommand) {
			// HandleDeploy applies detachedDeployTimeout itself, once the
			// deploy no longer waits for a build slot.
			a.handler.HandleDeploy(a.rootContext(), stream, cmd)
		},
		OnContainerCommand: detached(a, a.handler.HandleContainerCommand),
		OnTunnelConfig: func(_ context.Context, cfg *clankv1.TunnelConfig) {
			ctx, cancel := a.detachedCommandContext()
			defer cancel()
			a.handler.HandleTunnelConfig(ctx, cfg)
		},
		OnUpdate: func(_ context.Context, stream grpcclient.ConnectStream, cmd *clankv1.UpdateCommand) {
			ctx, cancel := context.WithTimeout(a.rootContext(), detachedUpdateTimeout)
			defer cancel()
			a.handler.HandleUpdate(ctx, stream, cmd)
		},
		OnEndpoint:           detached(a, a.handler.HandleEndpoint),
		OnBackup:             detached(a, a.handler.HandleBackup),
		OnPushImage:          detached(a, a.handler.HandlePushImage),
		OnMaintenance:        detached(a, a.handler.HandleMaintenance),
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
	info, containers := a.collectInfo(ctx)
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
			info, containers := a.collectInfo(ctx)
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

// SetUpdateGuard hands the agent the pending self-update to confirm or roll back.
func (a *Agent) SetUpdateGuard(g *selfupdate.Guard) { a.updateGuard = g }

// confirmUpdateWhenHealthy confirms a pending self-update once the control-plane
// stream behind ctx has stayed open for updateHealthyAfter. An open stream alone
// proves nothing: a rejected agent only finds out when its first receive fails,
// which ends the connection and cancels ctx. The real stream is used rather than
// a probe because the control plane sends queued commands once, to the first
// stream that connects.
func (a *Agent) confirmUpdateWhenHealthy(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(updateHealthyAfter):
		if ctx.Err() == nil {
			a.updateGuard.Confirm()
		}
	}
}

func (a *Agent) collectInfo(ctx context.Context) (*sysinfo.Info, []sysinfo.ContainerStatus) {
	info := sysinfo.Collect()
	info.AgentVersion = a.agentVersion
	info.ProxyLatestVersion = docker.TraefikLatestVersion()
	failure := a.handler.proxyUpdater.LastFailure()
	info.ProxyUpdateError, info.ProxyUpdateCommandID = failure.Error, failure.CommandID

	// Collect managed container statuses for heartbeat with a bounded timeout
	// so a slow Docker daemon never stalls the heartbeat loop.
	var statuses []sysinfo.ContainerStatus
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if traefik, err := a.dockerMgr.InspectTraefikConfig(listCtx); err == nil {
		info.ProxyVersion = traefik.Version
	}
	managed, err := a.dockerMgr.ListManagedContainers(listCtx)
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

const (
	networkPruneInterval    = 30 * time.Minute
	buildCachePruneInterval = 6 * time.Hour
	buildCacheKeepBytes     = 4 * 1024 * 1024 * 1024 // 4 GiB
	buildCachePruneTimeout  = 2 * time.Minute
)

// runBuildCachePruner periodically prunes unused BuildKit cache entries so
// build cache cannot grow unbounded on long-lived hosts. Skips ticks while
// any build is active.
func (a *Agent) runBuildCachePruner(ctx context.Context) {
	// Let startup deploys settle before the first prune.
	select {
	case <-ctx.Done():
		return
	case <-time.After(5 * time.Minute):
	}
	a.pruneBuildCacheIfIdle(ctx)

	ticker := time.NewTicker(buildCachePruneInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.pruneBuildCacheIfIdle(ctx)
		}
	}
}

func (a *Agent) pruneBuildCacheIfIdle(ctx context.Context) {
	if a.handler != nil && a.handler.HasActiveBuilds() {
		log.Printf("[buildcache-prune] Skipping prune while build is active")
		return
	}
	pruneCtx, cancel := context.WithTimeout(ctx, buildCachePruneTimeout)
	defer cancel()
	reclaimed, err := a.dockerMgr.PruneBuildCache(pruneCtx, buildCacheKeepBytes)
	if err != nil {
		log.Printf("[buildcache-prune] Failed to prune build cache: %v", err)
		return
	}
	if reclaimed > 0 {
		log.Printf("[buildcache-prune] Reclaimed %d bytes of BuildKit cache", reclaimed)
	}
}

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
