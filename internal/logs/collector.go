package logs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	clankv1 "github.com/clankhost/clank-agent/gen/clank/v1"
	"github.com/clankhost/clank-agent/internal/docker"
)

const (
	reconcileInterval = 10 * time.Second
	channelSize       = 4096
	dropLogInterval   = 30 * time.Second
	maxLogFrameSize   = 1 << 20 // 1 MiB cap per Docker log frame
)

type tailerHandle struct {
	cancel context.CancelFunc
}

// logPosition tracks how far a container's logs have been shipped.
type logPosition struct {
	next    time.Time // where the next tailer starts reading
	drained bool      // container stopped and its remaining logs were read
}

func shortID(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n]
}

func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// Collector watches managed containers and tails their logs.
type Collector struct {
	docker  *docker.Manager
	outCh   chan *clankv1.LogEntry
	tailers map[string]*tailerHandle // containerID -> handle
	mu      sync.Mutex
	dropped int64

	// startedAt bounds how far back a first tail reads: logs of containers that
	// were already running when the agent started were shipped by its previous run.
	startedAt time.Time
	positions map[string]*logPosition // containerID -> position
}

// NewCollector creates a log collector.
func NewCollector(dm *docker.Manager) *Collector {
	return &Collector{
		docker:  dm,
		outCh:   make(chan *clankv1.LogEntry, channelSize),
		tailers: make(map[string]*tailerHandle),

		startedAt: time.Now(),
		positions: make(map[string]*logPosition),
	}
}

// Entries returns the read-only channel of log entries.
func (c *Collector) Entries() <-chan *clankv1.LogEntry {
	return c.outCh
}

// Inject sends a log entry directly into the collector's output channel.
// Used by the build pipeline to stream build logs through the same
// gRPC StreamLogs infrastructure as runtime container logs.
// Non-blocking: drops the entry if the channel is full.
func (c *Collector) Inject(entry *clankv1.LogEntry) {
	if entry != nil {
		entry.Line = sanitizeUTF8(entry.Line)
	}
	select {
	case c.outCh <- entry:
	default:
		c.mu.Lock()
		c.dropped++
		c.mu.Unlock()
	}
}

// Run starts the reconciliation loop. It watches for new and removed
// containers, starting/stopping tailers accordingly. Blocks until ctx is done.
func (c *Collector) Run(ctx context.Context) {
	log.Println("[logs] Collector started")

	// Run an initial reconciliation immediately
	c.reconcile(ctx)

	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()

	dropTicker := time.NewTicker(dropLogInterval)
	defer dropTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			c.stopAll()
			log.Println("[logs] Collector stopped")
			return
		case <-ticker.C:
			c.reconcile(ctx)
		case <-dropTicker.C:
			c.mu.Lock()
			if c.dropped > 0 {
				log.Printf("[logs] Dropped %d log lines due to backpressure", c.dropped)
				c.dropped = 0
			}
			c.mu.Unlock()
		}
	}
}

func (c *Collector) reconcile(ctx context.Context) {
	containers, err := c.docker.ListManagedContainers(ctx)
	if err != nil {
		log.Printf("[logs] Error listing containers: %v", err)
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Build set of current container IDs. Stopped containers are included so
	// that one which crashed between two reconciles still gets its logs shipped.
	current := make(map[string]docker.ContainerInfo)
	for _, ci := range containers {
		if ci.State == "created" || ci.State == "removing" {
			continue
		}
		// Skip containers without deployment_id label
		if ci.Labels["clank.deployment_id"] == "" {
			continue
		}
		current[ci.ContainerID] = ci
	}

	// Start tailers for new containers
	for id, ci := range current {
		pos := c.positions[id]
		if pos == nil {
			pos = &logPosition{next: c.startedAt}
			c.positions[id] = pos
		}
		if ci.State == "running" {
			pos.drained = false
		}
		if _, exists := c.tailers[id]; !exists && !pos.drained {
			pos.drained = ci.State != "running" // one pass reads all that is left
			tailerCtx, cancel := context.WithCancel(ctx)
			handle := &tailerHandle{cancel: cancel}
			c.tailers[id] = handle
			go c.tailContainer(tailerCtx, ci, handle)
		}
	}

	// Stop tailers for removed containers
	for id, handle := range c.tailers {
		if _, exists := current[id]; !exists {
			handle.cancel()
			delete(c.tailers, id)
		}
	}
	for id := range c.positions {
		if _, exists := current[id]; !exists {
			delete(c.positions, id)
		}
	}
}

// position returns the time from which containerID's logs are still unshipped.
func (c *Collector) position(containerID string) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pos := c.positions[containerID]; pos != nil {
		return pos.next
	}
	return c.startedAt
}

// advance records that containerID's logs were read up to and including t.
func (c *Collector) advance(containerID string, t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pos := c.positions[containerID]; pos != nil && !t.Before(pos.next) {
		pos.next = t.Add(time.Nanosecond) // Docker's "since" is inclusive
	}
}

func (c *Collector) stopAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, handle := range c.tailers {
		handle.cancel()
		delete(c.tailers, id)
	}
}

func (c *Collector) tailContainer(ctx context.Context, ci docker.ContainerInfo, handle *tailerHandle) {
	defer func() {
		c.mu.Lock()
		if c.tailers[ci.ContainerID] == handle {
			delete(c.tailers, ci.ContainerID)
		}
		c.mu.Unlock()
	}()

	deploymentID := ci.Labels["clank.deployment_id"]
	log.Printf("[logs] Tailing container %s (deployment %s)", ci.Name, shortID(deploymentID, 8))

	reader, err := c.docker.ContainerLogs(ctx, ci.ContainerID, true, "all", c.position(ci.ContainerID))
	if err != nil {
		c.mu.Lock()
		if pos := c.positions[ci.ContainerID]; pos != nil {
			pos.drained = false // nothing was read, try again
		}
		c.mu.Unlock()
		log.Printf("[logs] Error starting log tail for %s: %v", ci.Name, err)
		return
	}
	defer reader.Close()

	c.consumeLogStream(ctx, ci, deploymentID, reader)
}

func (c *Collector) consumeLogStream(ctx context.Context, ci docker.ContainerInfo, deploymentID string, reader io.Reader) {
	// Docker multiplexed stream format:
	// [8-byte header][payload]
	// Header: [stream_type(1), 0, 0, 0, size(4 big-endian)]
	// stream_type: 1=stdout, 2=stderr
	hdr := make([]byte, 8)
	for {
		if ctx.Err() != nil {
			return
		}

		// Read the 8-byte header
		_, err := io.ReadFull(reader, hdr)
		if err != nil {
			if ctx.Err() != nil || err == io.EOF {
				return
			}
			log.Printf("[logs] Error reading log header for %s: %v", ci.Name, err)
			return
		}

		streamType := "stdout"
		if hdr[0] == 2 {
			streamType = "stderr"
		}

		size := binary.BigEndian.Uint32(hdr[4:8])
		if size == 0 {
			continue
		}
		if size > maxLogFrameSize {
			log.Printf("[logs] Dropping oversized log frame (%d bytes > %d) for %s (possibly TTY stream)", size, maxLogFrameSize, ci.Name)
			c.advance(ci.ContainerID, time.Now()) // don't trip over it again on reattach
			return
		}

		// Read the payload
		payload := make([]byte, size)
		_, err = io.ReadFull(reader, payload)
		if err != nil {
			if ctx.Err() != nil || err == io.EOF {
				return
			}
			log.Printf("[logs] Error reading log payload for %s: %v", ci.Name, err)
			return
		}

		// Parse lines from payload (may contain multiple lines)
		scanner := bufio.NewScanner(bytes.NewReader(payload))
		scanner.Buffer(make([]byte, 0, 64*1024), maxLogFrameSize)
		for scanner.Scan() {
			line := sanitizeUTF8(scanner.Text())
			if line == "" {
				continue
			}
			writtenAt, ok := lineTimestamp(line)
			if ok {
				c.advance(ci.ContainerID, writtenAt)
			} else {
				writtenAt = time.Now()
			}

			entry := &clankv1.LogEntry{
				DeploymentId: deploymentID,
				ContainerId:  ci.ContainerID,
				Line:         line,
				TimestampNs:  writtenAt.UnixNano(),
				Stream:       streamType,
			}

			// Non-blocking send for backpressure
			select {
			case c.outCh <- entry:
			default:
				c.mu.Lock()
				c.dropped++
				c.mu.Unlock()
			}
		}
		if err := scanner.Err(); err != nil {
			log.Printf("[logs] Error scanning log payload for %s: %v", ci.Name, err)
		}
	}
}

// lineTimestamp parses the timestamp Docker puts in front of each log line.
func lineTimestamp(line string) (time.Time, bool) {
	prefix, _, _ := strings.Cut(line, " ")
	t, err := time.Parse(time.RFC3339Nano, prefix)
	return t, err == nil
}
