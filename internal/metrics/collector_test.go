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

func TestCollectFansOutContainerStatsInParallel(t *testing.T) {
	const numContainers = 12
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1.45/containers/json" {
			_, _ = w.Write([]byte(`[`))
			for i := 0; i < numContainers; i++ {
				if i > 0 {
					_, _ = w.Write([]byte(`,`))
				}
				_, _ = w.Write([]byte(`{"Id":"cid00000000` + string(rune('a'+i)) + `1234","Names":["/svc-` + string(rune('a'+i)) + `"],"State":"running","Labels":{"clank.managed":"true","clank.deployment_id":"dep-` + string(rune('a'+i)) + `","clank.service_slug":"svc"}}`))
			}
			_, _ = w.Write([]byte(`]`))
			return
		}
		time.Sleep(40 * time.Millisecond)
		_, _ = w.Write([]byte(`{"cpu_stats":{"cpu_usage":{"total_usage":1000000000}},"memory_stats":{"usage":2048,"limit":4096}}`))
	}))
	defer srv.Close()

	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.45"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	c := NewCollector(docker.NewManagerWithClient(cli), "s1")
	start := time.Now()
	c.collect(context.Background())
	elapsed := time.Since(start)

	// Serial would take >= 480ms (12 * 40ms); 8 workers should finish in ~80-200ms.
	if elapsed > 380*time.Millisecond {
		t.Fatalf("collect() took %v, expected parallel fan-out", elapsed)
	}

	select {
	case batch := <-c.Batches():
		if len(batch.Metrics) != numContainers*5 {
			t.Fatalf("got %d metrics, want %d", len(batch.Metrics), numContainers*5)
		}
	default:
		t.Fatal("expected a metric batch")
	}
}
