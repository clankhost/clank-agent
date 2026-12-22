package backup

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
)

// CopyToContainer really extracts the archive, as Docker does: entries read
// before an error stay on disk.
func (d *shellDocker) CopyToContainer(_ context.Context, _ string, dst string, content io.Reader) error {
	tr := tar.NewReader(content)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		f, err := os.Create(filepath.Join(d.root, filepath.FromSlash(dst), hdr.Name))
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		_ = f.Close()
		if err != nil {
			return err
		}
	}
}

func TestOffsiteDownloadIsAllOrNothing(t *testing.T) {
	const serviceDir = "backups/optionidea/optionidea-daily-span"
	const backupDir = "optionidea/optionidea-daily-span/b-1"
	good := gzipBytes(t, buildTestTar(t, map[string]string{
		"metadata.json": "{}",
		"dump.sql":      strings.Repeat("INSERT INTO t VALUES (1);\n", 1000),
	}))
	badChecksum := slices.Clone(good)
	badChecksum[len(badChecksum)-8] ^= 0xff // gzip trailer: CRC32, then size

	for _, tc := range []struct {
		name string
		body []byte
		ok   bool
	}{
		{"intact", good, true},
		{"truncated", good[:len(good)/2], false},
		{"bad checksum", badChecksum, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()

			dm := newShellDocker(t)
			dm.write(serviceDir+"/b-1/stale.sql", "left by an older agent")
			dm.write(serviceDir+"/.b-1.partial/stale.sql", "left by a killed agent")
			e := newExecutor(dm, newHelperImageCoordinator(), time.Second)
			e.httpClient, e.urlValidator = srv.Client(), allowLoopbackValidator
			cmd := newVolumeBackupCommand("b-1")

			err := e.downloadOffsite(context.Background(), cmd, backupDir, srv.URL)
			if (err == nil) != tc.ok {
				t.Fatalf("downloadOffsite() error = %v, want success = %v", err, tc.ok)
			}
			if got := dm.ls(serviceDir); !slices.Equal(got, []string{"b-1"}) {
				t.Errorf("service directory = %v, want no staging directory left", got)
			}
			exists, err := e.backupDirExists(context.Background(), cmd, backupDir)
			if err != nil || exists != tc.ok {
				t.Errorf("backupDirExists() = %v, %v, want %v", exists, err, tc.ok)
			}
			if tc.ok {
				if got := dm.ls(serviceDir + "/b-1"); !slices.Equal(got, []string{"dump.sql", "metadata.json"}) {
					t.Errorf("restored files = %v", got)
				}
			}
		})
	}
}

func TestBackupFailsWhenCompletionMarkerCannotBeWritten(t *testing.T) {
	dm := &fakeDockerManager{imagePresent: true, waitFn: func(_ string, opts docker.RunOpts) (int64, error) {
		if strings.HasPrefix(opts.Name, "clank-backup-meta-") {
			return 1, nil
		}
		return 0, nil
	}}
	res := newExecutor(dm, newHelperImageCoordinator(), time.Second).Execute(context.Background(), newVolumeBackupCommand("b-1"))
	if res.GetSuccess() || !strings.Contains(res.GetErrorMessage(), "metadata") {
		t.Fatalf("success=%v err=%q, want a metadata failure: restores would ignore this backup", res.GetSuccess(), res.GetErrorMessage())
	}
}

// imageStoreDocker refuses to run images that were not pulled, like Docker does.
type imageStoreDocker struct {
	*fakeDockerManager
	images  map[string]bool
	pullErr error
}

func (d *imageStoreDocker) ImageExists(_ context.Context, image string) (bool, error) {
	return d.images[image], nil
}

func (d *imageStoreDocker) PullImage(_ context.Context, image string, _ *docker.RegistryAuth, _ func(string)) error {
	if d.pullErr != nil {
		return d.pullErr
	}
	d.images[image] = true
	return nil
}

func (d *imageStoreDocker) RunContainer(ctx context.Context, opts docker.RunOpts) (string, error) {
	if !d.images[opts.Image] {
		return "", fmt.Errorf("No such image: %s", opts.Image)
	}
	return d.fakeDockerManager.RunContainer(ctx, opts)
}

func TestDatabaseHelpersPullMissingImage(t *testing.T) {
	for dbType, image := range map[string]string{"postgres": "postgres:16-alpine", "mysql": "mysql:8.0", "mongo": "mongo:7"} {
		for _, backupType := range []string{"database", "restore:database"} {
			t.Run(dbType+" "+backupType, func(t *testing.T) {
				dm := &imageStoreDocker{fakeDockerManager: &fakeDockerManager{}, images: map[string]bool{alpineHelperImage: true}}
				cmd := newVolumeBackupCommand("b-1")
				cmd.BackupType, cmd.ContainerName, cmd.DatabaseType = backupType, "db", dbType
				run := func() (bool, string) {
					res := newExecutor(dm, newHelperImageCoordinator(), time.Second).Execute(context.Background(), cmd)
					return res.GetSuccess(), res.GetErrorMessage()
				}

				dm.pullErr = errors.New("registry unavailable")
				if ok, msg := run(); ok || !strings.Contains(msg, image) || !strings.Contains(msg, "registry unavailable") {
					t.Fatalf("success=%v err=%q, want the failed pull of %s reported", ok, msg, image)
				}
				dm.pullErr = nil
				if ok, msg := run(); !ok || !dm.images[image] {
					t.Fatalf("success=%v err=%q, want %s pulled and used", ok, msg, image)
				}
			})
		}
	}
}
