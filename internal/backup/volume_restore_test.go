package backup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	clankv1 "github.com/clankhost/clank-agent/gen/clank/v1"
	"github.com/clankhost/clank-agent/internal/docker"
)

const testBackupDir = "backups/optionidea/optionidea-daily-span/b-1"

func volumeCommand(backupType string, volumes ...string) *clankv1.BackupCommand {
	cmd := newVolumeBackupCommand("b-1")
	cmd.BackupType, cmd.VolumeMounts = backupType, nil
	for _, name := range volumes {
		cmd.VolumeMounts = append(cmd.VolumeMounts, &clankv1.VolumeMount{Name: name, MountPath: "/" + name})
	}
	return cmd
}

func execute(dm dockerManager, cmd *clankv1.BackupCommand) *clankv1.BackupResult {
	return newExecutor(dm, newHelperImageCoordinator(), time.Second).Execute(context.Background(), cmd)
}

func (d *shellDocker) read(rel string) string {
	d.t.Helper()
	data, err := os.ReadFile(filepath.Join(d.root, filepath.FromSlash(rel)))
	if err != nil {
		d.t.Fatal(err)
	}
	return string(data)
}

func TestVolumesAreRestoredByNameNotPosition(t *testing.T) {
	dm := newShellDocker(t)
	dm.volumeUsers = []string{"service-container"}
	dm.write("src0/data.txt", "from-a")
	dm.write("src1/data.txt", "from-b")

	res := execute(dm, volumeCommand("volume", "vol-a", "vol-b"))
	if !res.GetSuccess() {
		t.Fatalf("backup failed: %s", res.GetErrorMessage())
	}
	var wantSize int64
	for _, name := range []string{"vol-a.tar.gz", "vol-b.tar.gz"} {
		wantSize += int64(len(dm.read(testBackupDir + "/" + name)))
	}
	if res.GetSizeBytes() != wantSize {
		t.Errorf("SizeBytes = %d, want %d", res.GetSizeBytes(), wantSize)
	}
	var meta struct {
		Volumes []struct{ Name, Archive string }
	}
	if err := json.Unmarshal([]byte(dm.read(testBackupDir+"/metadata.json")), &meta); err != nil {
		t.Fatal(err)
	}
	if len(meta.Volumes) != 2 || meta.Volumes[1].Name != "vol-b" || meta.Volumes[1].Archive != "vol-b.tar.gz" {
		t.Errorf("metadata volumes = %+v", meta.Volumes)
	}

	// The mounts were reordered since, and files were added after the backup.
	dm.write("vol/vol-a/newer.txt", "x")
	dm.write("vol/vol-b/.hidden/newer.txt", "x")
	if res := execute(dm, volumeCommand("restore:volume", "vol-b", "vol-a")); !res.GetSuccess() {
		t.Fatalf("restore failed: %s", res.GetErrorMessage())
	}
	for vol, want := range map[string]string{"vol-a": "from-a", "vol-b": "from-b"} {
		if got := dm.read("vol/" + vol + "/data.txt"); got != want {
			t.Errorf("%s holds %q, want %q", vol, got, want)
		}
		if left := dm.ls("vol/" + vol); !slices.Equal(left, []string{"data.txt"}) {
			t.Errorf("%s contains %v, want only the backed-up file", vol, left)
		}
	}
	if want := []string{"stop service-container", "start service-container"}; !slices.Equal(dm.serviceCalls, want) {
		t.Errorf("service calls = %v, want %v", dm.serviceCalls, want)
	}
}

func TestRefusedVolumeRestoreChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		archives []string
		volumes  []string
		corrupt  bool
	}{
		{name: "volume added since the backup", archives: []string{"vol-a"}, volumes: []string{"vol-a", "vol-b"}},
		{name: "legacy backup with another volume count", archives: []string{"volume_0", "volume_1"}, volumes: []string{"vol-a"}},
		{name: "corrupt archive", archives: []string{"vol-a"}, volumes: []string{"vol-a"}, corrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dm := newShellDocker(t)
			dm.volumeUsers = []string{"service-container"}
			dm.write("vol/vol-a/data.txt", "current")
			dm.write(testBackupDir+"/metadata.json", "{}")
			content := string(gzipBytes(t, buildTestTar(t, map[string]string{"data.txt": "backed up"})))
			if tc.corrupt {
				content = content[:len(content)/2]
			}
			for _, name := range tc.archives {
				dm.write(testBackupDir+"/"+name+".tar.gz", content)
			}

			if execute(dm, volumeCommand("restore:volume", tc.volumes...)).GetSuccess() {
				t.Fatal("restore succeeded")
			}
			if got := dm.ls("vol/vol-a"); !slices.Equal(got, []string{"data.txt"}) || dm.read("vol/vol-a/data.txt") != "current" {
				t.Fatalf("volume changed by a failed restore: %v", got)
			}
			if !slices.Contains(dm.serviceCalls, "start service-container") {
				t.Fatal("service was left stopped")
			}
		})
	}
}

func TestLegacyPositionalArchiveIsStillRestored(t *testing.T) {
	dm := newShellDocker(t)
	dm.write("vol/vol-a/data.txt", "current")
	dm.write(testBackupDir+"/metadata.json", "{}")
	dm.write(testBackupDir+"/volume_0.tar.gz", string(gzipBytes(t, buildTestTar(t, map[string]string{"data.txt": "backed up"}))))
	if res := execute(dm, volumeCommand("restore:volume", "vol-a")); !res.GetSuccess() {
		t.Fatalf("restore failed: %s", res.GetErrorMessage())
	}
	if got := dm.read("vol/vol-a/data.txt"); got != "backed up" {
		t.Fatalf("restored %q", got)
	}
}

func TestServiceRestartsWhenRestoreIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dm := &fakeDockerManager{imagePresent: true, volumeUsers: []string{"svc"}}
	dm.waitFn = func(_ string, opts docker.RunOpts) (int64, error) {
		if strings.HasPrefix(opts.Name, "clank-restore-vol-") {
			cancel()
			return -1, ctx.Err()
		}
		return 0, nil
	}
	res := newExecutor(dm, newHelperImageCoordinator(), time.Second).Execute(ctx, volumeCommand("restore:volume", "vol-a"))
	if res.GetSuccess() || !slices.Equal(dm.serviceCalls, []string{"stop svc", "start svc"}) {
		t.Fatalf("success=%v service calls=%v", res.GetSuccess(), dm.serviceCalls)
	}
}

func TestUnusableDumpSizeFailsBackup(t *testing.T) {
	for _, tc := range []struct{ name, output, wantErr string }{
		{"empty dump", "0\n", "dump is empty"},
		{"timestamped output", "2026-12-21T19:20:00Z 1234567\n", "unexpected size output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dm := &fakeDockerManager{imagePresent: true, logStdout: tc.output}
			cmd := newVolumeBackupCommand("b-1")
			cmd.BackupType, cmd.ContainerName, cmd.DatabaseType = "database", "db", "postgres"
			res := execute(dm, cmd)
			if res.GetSuccess() || !strings.Contains(res.GetErrorMessage(), tc.wantErr) {
				t.Fatalf("success=%v err=%q, want %q", res.GetSuccess(), res.GetErrorMessage(), tc.wantErr)
			}
		})
	}
}
