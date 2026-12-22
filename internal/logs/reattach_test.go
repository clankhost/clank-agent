package logs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/client"

	"github.com/clankhost/clank-agent/internal/docker"
)

// fakeLogDaemon serves one container whose log stream ends after each request.
type fakeLogDaemon struct {
	mu     sync.Mutex
	state  string
	lines  []time.Time
	sinces []string
}

func (d *fakeLogDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/containers/json") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `[{"Id":"cid-1234567890abcdef","Names":["/app"],"State":%q,"Labels":{"clank.managed":"true","clank.deployment_id":"dep-1"}}]`, d.state)
		return
	}
	since := r.URL.Query().Get("since")
	d.sinces = append(d.sinces, since)
	var sec, nsec int64
	_, _ = fmt.Sscanf(since, "%d.%d", &sec, &nsec)
	for i, at := range d.lines {
		if !at.Before(time.Unix(sec, nsec)) { // inclusive, like Docker
			_, _ = w.Write(makeDockerFrame(1, []byte(fmt.Sprintf("%s line%d\n", at.UTC().Format(time.RFC3339Nano), i))))
		}
	}
}

// tailOnce reconciles, waits for the tailers to end and returns new entries.
func tailOnce(t *testing.T, c *Collector) (got []string) {
	t.Helper()
	c.reconcile(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		running := len(c.tailers)
		c.mu.Unlock()
		if running == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tailer did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	for {
		select {
		case e := <-c.Entries():
			fields := strings.Fields(e.Line)
			got = append(got, fields[len(fields)-1])
		default:
			return got
		}
	}
}

func TestReattachShipsEachLineOnce(t *testing.T) {
	daemon := &fakeLogDaemon{state: "running"}
	srv := httptest.NewServer(daemon)
	defer srv.Close()
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.45"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	c := NewCollector(docker.NewManagerWithClient(cli))
	at := func(offset time.Duration) time.Time { return c.startedAt.Add(offset) }

	// line0 predates this agent run; line1 was written before the first tail.
	daemon.lines = []time.Time{at(-time.Minute), at(time.Second)}
	check := func(step, want string) {
		t.Helper()
		if got := strings.Join(tailOnce(t, c), " "); got != want {
			t.Fatalf("%s: shipped %q, want %q", step, got, want)
		}
	}
	check("first tail", "line1")
	check("reattach without new lines", "")

	// Written while no tailer was attached, then the container crashed.
	daemon.lines = append(daemon.lines, at(2*time.Second), at(3*time.Second))
	daemon.state = "exited"
	check("crashed container", "line2 line3")

	requests := len(daemon.sinces)
	check("already drained", "")
	if len(daemon.sinces) != requests {
		t.Error("a stopped container was read again")
	}

	daemon.lines = append(daemon.lines, at(4*time.Second))
	daemon.state = "running"
	check("restarted container", "line4")
}

func TestLogEntriesCarryTheTimeTheyWereWritten(t *testing.T) {
	c := NewCollector(nil)
	written := time.Date(2026, 1, 2, 3, 4, 5, 678, time.UTC)
	c.consumeLogStream(context.Background(), docker.ContainerInfo{ContainerID: "cid"}, "dep",
		strings.NewReader(string(makeDockerFrame(1, []byte(written.Format(time.RFC3339Nano)+" hello\n")))))
	if e := <-c.Entries(); e.TimestampNs != written.UnixNano() {
		t.Fatalf("timestamp = %d, want %d", e.TimestampNs, written.UnixNano())
	}
}
