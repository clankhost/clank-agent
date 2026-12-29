package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Docker 29 leaves the item lists out unless the client asks for them.
func TestDiskUsageAsksNewDockerForItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("verbose") != "1" || len(r.URL.Query()["type"]) != 4 {
			t.Errorf("query = %q, want every type with verbose", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{
			"ImageUsage": {"TotalSize": 700, "Items": [{"Id": "sha256:a", "Size": 700}]},
			"ContainerUsage": {"TotalSize": 5, "Items": [{"Id": "c1", "State": "exited", "SizeRw": 5}]},
			"VolumeUsage": {"Items": [{"Name": "data", "UsageData": {"Size": 9, "RefCount": 1}}]},
			"BuildCacheUsage": {"Items": [{"ID": "b1", "Size": 11}]}
		}`))
	}))
	defer srv.Close()
	cli, err := client.New(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersion("1.52"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	got, err := NewManagerWithClient(cli).DiskUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := &DiskUsageResult{ImagesBytes: 700, ContainersBytes: 5, BuildCacheBytes: 11, Volumes: []VolumeUsage{{Name: "data", SizeBytes: 9}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DiskUsage() = %+v, want %+v", got, want)
	}
}

func TestPruneBuildCacheKeepsItsLimitOnOldDocker(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.43")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/build/prune") && r.URL.Query().Get("keep-storage") != "1000" {
			t.Errorf("query = %q, want keep-storage=1000", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	cli, err := client.New(client.WithHost("tcp://" + srv.Listener.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if _, err := NewManagerWithClient(cli).PruneBuildCache(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
}

func TestApplyCleanupRemovesOnlyUnreferencedClankImagesAndBuildCache(t *testing.T) {
	var removedImages []string
	var prunedBuildCache bool

	mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/system/df"):
			_, _ = w.Write([]byte(`{
				"Containers": [
					{"Id": "run1", "State": "running", "ImageID": "sha256:inuse", "SizeRw": 100}
				],
				"Images": [
					{"Id": "sha256:inuse", "RepoTags": ["clank-web:live"], "Size": 1000},
					{"Id": "sha256:protected", "RepoTags": ["clank-web:protected"], "Size": 2000},
					{"Id": "sha256:stale", "RepoTags": ["clank-web:old"], "Size": 3000},
					{"Id": "sha256:thirdparty", "RepoTags": ["postgres:16"], "Size": 4000}
				],
				"BuildCache": [
					{"ID": "bc1", "Size": 500, "InUse": false}
				]
			}`))
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/images/"):
			idx := strings.Index(r.URL.Path, "/images/")
			removedImages = append(removedImages, r.URL.Path[idx+len("/images/"):])
			_, _ = w.Write([]byte(`[{"Untagged": "clank-web:old"}]`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/build/prune"):
			prunedBuildCache = true
			_, _ = w.Write([]byte(`{"CachesDeleted": ["bc1"], "SpaceReclaimed": 500}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	summary, err := mgr.ApplyCleanup(context.Background(), []string{"clank-web:protected"})
	if err != nil {
		t.Fatalf("ApplyCleanup() error = %v", err)
	}
	if !summary.Applied {
		t.Fatal("expected summary.Applied == true")
	}
	if !prunedBuildCache {
		t.Fatal("expected BuildCachePrune to be called")
	}
	if len(removedImages) != 1 || removedImages[0] != "clank-web:old" {
		t.Fatalf("removed images = %v, want [clank-web:old]", removedImages)
	}
	if summary.ReclaimedBytesActual != 3500 {
		t.Fatalf("ReclaimedBytesActual = %d, want 3500", summary.ReclaimedBytesActual)
	}
}

func TestLogConfigRotationOnManagedContainers(t *testing.T) {
	// 1. RunContainer
	var gotLogConfig container.LogConfig
	mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/images/") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"sha256:img","Config":{}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/containers/create") {
			var body struct{ HostConfig container.HostConfig }
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotLogConfig = body.HostConfig.LogConfig
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"cid"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	if _, err := mgr.RunContainer(context.Background(), RunOpts{Image: "app", Name: "svc"}); err != nil {
		t.Fatalf("RunContainer() error = %v", err)
	}
	assertLogRotation(t, "RunContainer", gotLogConfig)

	// 2. Traefik singleton
	_, traefikHost, _ := traefikContainerConfig(nil)
	assertLogRotation(t, "traefik", traefikHost.LogConfig)
}

func assertLogRotation(t *testing.T, label string, lc container.LogConfig) {
	t.Helper()
	if lc.Type != "json-file" || lc.Config["max-size"] != "10m" || lc.Config["max-file"] != "3" {
		t.Fatalf("%s LogConfig = %+v, want json-file max-size=10m max-file=3", label, lc)
	}
}
