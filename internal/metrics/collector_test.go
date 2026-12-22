package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/docker/docker/client"

	"github.com/clankhost/clank-agent/internal/docker"
)

// Docker sends the headers first; the body must still be readable afterwards.
func TestContainerStatsReadsBodyArrivingAfterHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write([]byte(`{"memory_stats":{"usage":1024}}`))
	}))
	defer srv.Close()
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.45"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	stats, err := NewCollector(docker.NewManagerWithClient(cli), "s1").containerStats(context.Background(), "cid")
	if err != nil {
		t.Fatalf("containerStats() error = %v", err)
	}
	if stats.MemoryStats.Usage != 1024 {
		t.Fatalf("memory usage = %d, want 1024", stats.MemoryStats.Usage)
	}
}
