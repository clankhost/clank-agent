package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
)

// TestRealEngine exercises the Manager against the Docker Engine in DOCKER_HOST.
// Mocks can't show that a given engine version accepts our requests, so run it
// on the oldest and newest supported Docker, on a throwaway host, when the client library changes:
//
//	CLANK_TEST_DOCKER=1 go test ./internal/docker -run TestRealEngine -v
func TestRealEngine(t *testing.T) {
	if os.Getenv("CLANK_TEST_DOCKER") == "" {
		t.Skip("set CLANK_TEST_DOCKER=1 to run against a real Docker Engine")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	m, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	refuseHostWithTraefik(ctx, t, m)
	quiet := func(string) {}
	const (
		base   = "alpine:3.20"
		slug   = "engine-test"
		tag    = "clank-" + slug + ":1"
		name   = "clank-engine-test"
		netA   = "clank-project-engine-test"
		netB   = "clank-project-engine-test-b"
		volume = "clank-engine-test-data"
	)
	labels := map[string]string{"clank.managed": "true", "clank.engine_test": "true"}

	must(m.PullImage(ctx, base, nil, quiet))
	if err := m.PullImage(ctx, "alpine:no-such-tag-here", nil, quiet); err == nil {
		t.Error("pulling a missing tag succeeded")
	}
	if ok, err := m.ImageExists(ctx, "clank-no-such-image:1"); ok || err != nil {
		t.Errorf("ImageExists(missing) = %v, %v", ok, err)
	}

	src := t.TempDir()
	must(os.WriteFile(filepath.Join(src, "Dockerfile"), []byte(
		"FROM "+base+"\nARG WHO\nRUN echo $WHO > /who\nEXPOSE 8080\nVOLUME /v\nLABEL traefik.enable=true\nUSER nobody\nCMD [\"sh\",\"-c\",\"echo out; echo err >&2; exec sleep 300\"]\n"), 0o600))
	must(m.BuildImageWithOpts(ctx, ImageBuildOpts{ContextPath: src, Tag: tag, Dockerfile: "Dockerfile", BuildArgs: map[string]string{"WHO": "world"}, Labels: labels}, quiet))
	t.Cleanup(func() { m.RemoveImages(context.Background(), "clank-"+slug+":") })
	meta, err := m.InspectImage(ctx, tag)
	must(err)
	if !slices.Equal(meta.ExposedPorts, []int{8080}) || !slices.Equal(meta.Volumes, []string{"/v"}) {
		t.Errorf("InspectImage() = %+v", meta)
	}
	if got := m.LatestImageForSlug(ctx, slug); got != tag {
		t.Errorf("LatestImageForSlug() = %q", got)
	}

	for _, n := range []string{netA, netB} {
		must(m.EnsureNetwork(ctx, n))
		must(m.EnsureNetwork(ctx, n)) // a second call finds it already there
	}
	t.Cleanup(func() {
		for _, n := range []string{netA, netB} {
			if removed, err := m.RemoveNetworkIfEmpty(context.Background(), n); !removed || err != nil {
				t.Errorf("RemoveNetworkIfEmpty(%s) = %v, %v", n, removed, err)
			}
			if removed, err := m.RemoveNetworkIfEmpty(context.Background(), n); removed || err != nil {
				t.Errorf("RemoveNetworkIfEmpty(gone) = %v, %v", removed, err)
			}
		}
	})

	mounts := []VolumeMount{{Name: volume, MountPath: "/data"}}
	t.Cleanup(func() {
		if err := m.RemoveVolume(context.Background(), volume); err != nil {
			t.Error(err)
		}
		if err := m.RemoveVolume(context.Background(), volume); err != nil {
			t.Errorf("removing a volume that is gone: %v", err)
		}
	})
	must(m.EnsureVolumeOwnership(ctx, tag, mounts))
	id, err := m.RunContainer(ctx, RunOpts{
		Image: tag, Name: name, Env: map[string]string{"A": "b"}, Port: 8080, Labels: labels,
		Network: netA, NetworkAlias: "api", CPULimit: 0.5, MemoryLimitMB: 64, Volumes: mounts,
		Healthcheck: &container.HealthConfig{Test: []string{"CMD", "true"}, Interval: time.Second},
	})
	must(err)
	t.Cleanup(func() { _ = m.StopAndRemove(context.Background(), id) })

	must(m.ConnectToNetworkIfNeeded(ctx, id, netB))
	must(m.ConnectToNetworkIfNeeded(ctx, id, netB))
	ip, err := m.GetContainerIP(ctx, id, netA)
	must(err)
	if strings.Count(ip, ".") != 3 {
		t.Errorf("GetContainerIP() = %q", ip)
	}
	info, err := m.InspectContainer(ctx, id)
	must(err)
	if info.State != "running" || info.IP == "" || !slices.Equal(info.Networks, []string{netA, netB}) {
		t.Errorf("InspectContainer() = %+v", info)
	}
	refs, err := m.FindAllContainersByLabel(ctx, "clank.engine_test", "true")
	must(err)
	if len(refs) != 1 || refs[0].State != "running" || refs[0].Labels["traefik.enable"] == "true" ||
		!slices.ContainsFunc(refs[0].Volumes, func(v VolumeMount) bool { return v.Name == volume }) {
		t.Errorf("FindAllContainersByLabel() = %+v", refs)
	}
	if found, _, err := m.FindContainerByName(ctx, name); found != id || err != nil {
		t.Errorf("FindContainerByName() = %q, %v", found, err)
	}
	if users, err := m.RunningContainersUsingVolume(ctx, volume); len(users) != 1 || err != nil {
		t.Errorf("RunningContainersUsingVolume() = %v, %v", users, err)
	}

	res, err := m.ExecInContainer(ctx, id, []string{"sh", "-c", "cat /who; echo oops >&2; echo x > /data/f; exit 3"}, 0)
	must(err)
	if res.ExitCode != 3 || res.Stdout != "world\n" || res.Stderr != "oops\n" {
		t.Errorf("ExecInContainer() = %+v", res)
	}
	pty, err := m.ExecAttachPTY(ctx, id, []string{"sh", "-c", "sleep 1; stty size; read x; echo got-$x"}, 90, 20)
	must(err)
	must(m.ExecResizePTY(ctx, pty.ExecID, 100, 30))
	_, err = pty.Conn.Write([]byte("hi\n"))
	must(err)
	screen, _ := io.ReadAll(pty.Reader)
	_ = pty.Close()
	if !strings.Contains(string(screen), "30 100") || !strings.Contains(string(screen), "got-hi") {
		t.Errorf("console output = %q", screen)
	}
	if code, err := m.ExecInspectExitCode(ctx, pty.ExecID); code != 0 || err != nil {
		t.Errorf("ExecInspectExitCode() = %d, %v", code, err)
	}

	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	must(tw.WriteHeader(&tar.Header{Name: "copied", Mode: 0o644, Size: 2}))
	_, err = tw.Write([]byte("ok"))
	must(err)
	must(tw.Close())
	must(m.CopyToContainer(ctx, id, "/data", &archive))
	rc, err := m.CopyFromContainer(ctx, id, "/data/copied")
	must(err)
	tr := tar.NewReader(rc)
	_, err = tr.Next()
	must(err)
	body, _ := io.ReadAll(tr)
	_ = rc.Close()
	if string(body) != "ok" {
		t.Errorf("copied file = %q", body)
	}

	logs, err := m.GetStartupLogs(ctx, id, 10)
	must(err)
	if !strings.Contains(logs, "out") || !strings.Contains(logs, "err") {
		t.Errorf("GetStartupLogs() = %q", logs)
	}
	stats, err := m.ContainerStatsOneShot(ctx, id)
	must(err)
	sample, _ := io.ReadAll(stats.Body)
	_ = stats.Body.Close()
	if !bytes.Contains(sample, []byte(`"memory_stats"`)) {
		t.Errorf("stats = %.200s", sample)
	}
	for m.GetHealthStatus(ctx, id) != "healthy" && ctx.Err() == nil {
		time.Sleep(200 * time.Millisecond)
	}

	usage, err := m.DiskUsage(ctx)
	must(err)
	if usage.ImagesBytes == 0 || !slices.ContainsFunc(usage.Volumes, func(v VolumeUsage) bool { return v.Name == volume && v.SizeBytes > 0 }) {
		t.Errorf("DiskUsage() = %+v", usage)
	}
	plan, err := m.PreviewCleanup(ctx, nil)
	must(err)
	if !slices.ContainsFunc(plan.Inventory.Images, func(i ImageInventoryItem) bool {
		return slices.Contains(i.RepoTags, tag) && i.InUseByRunningContainer
	}) {
		t.Errorf("inventory misses the running image: %+v", plan.Inventory)
	}

	must(m.RestartContainer(ctx, id))
	must(m.StopContainer(ctx, id))
	if code, err := m.WaitContainer(ctx, id); err != nil || code == 0 {
		t.Errorf("WaitContainer() = %d, %v", code, err)
	}
	must(m.StartContainer(ctx, id))

	canary := "6ba96be4-ab40-4d13-ac0b-b33aac0165ea"
	ref, err := expectedRetentionCanaryRef(canary)
	must(err)
	_, err = m.CreateRetentionCanary(ctx, canary, ref)
	must(err)
	m.RemoveImages(ctx, ref)

	must(m.EnsureTraefik(ctx, []string{"127.0.0.2"}))
	t.Cleanup(func() {
		if id := m.FindTraefikContainer(context.Background()); id != "" {
			_ = m.StopAndRemove(context.Background(), id)
		}
		_, _ = m.RemoveNetworkIfEmpty(context.Background(), servicesNetwork)
		_ = m.RemoveVolume(context.Background(), traefikACMEVolume)
	})
	status, err := m.InspectTraefikConfig(ctx)
	must(err)
	if !status.HasACMEConfig() || status.missingBindIP([]string{"127.0.0.2"}) != "" || status.missingBindIP([]string{"127.0.0.3"}) == "" {
		t.Errorf("InspectTraefikConfig() = %+v", status)
	}
}
