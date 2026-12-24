package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
)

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
