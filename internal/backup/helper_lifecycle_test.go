package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
	"github.com/docker/docker/api/types/container"
)

// shellDocker runs helper scripts with a real shell against a temp directory,
// so tests cover what the scripts do rather than what they look like.
type shellDocker struct {
	*fakeDockerManager
	t       *testing.T
	root    string // holds backups/, src0/, bin/
	outputs map[string][]byte
	exits   map[string]int64
}

func newShellDocker(t *testing.T) *shellDocker {
	t.Helper()
	if runtime.GOOS == "darwin" {
		t.Skip("helper scripts use GNU/BusyBox stat and du flags")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	d := &shellDocker{
		fakeDockerManager: &fakeDockerManager{imagePresent: true},
		t:                 t,
		root:              t.TempDir(),
		outputs:           map[string][]byte{},
		exits:             map[string]int64{},
	}
	d.write("src0/data.txt", "payload")
	return d
}

func (d *shellDocker) write(rel, content string) {
	d.t.Helper()
	p := filepath.Join(d.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		d.t.Fatal(err)
	}
}

func (d *shellDocker) ls(rel string) []string {
	d.t.Helper()
	entries, err := os.ReadDir(filepath.Join(d.root, filepath.FromSlash(rel)))
	if err != nil {
		d.t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (d *shellDocker) RunContainer(ctx context.Context, opts docker.RunOpts) (string, error) {
	id, err := d.fakeDockerManager.RunContainer(ctx, opts)
	if err != nil {
		return "", err
	}
	args := append([]string{"-c"}, opts.Command...)
	for _, v := range opts.Volumes { // a restore target is the directory vol/<volume name>
		if v.MountPath == "/target" {
			args[1] = strings.ReplaceAll(args[1], "/target", "vol/"+v.Name)
		}
	}
	for i := 3; i < len(args); i++ { // positional args: container path -> relative path
		if strings.HasPrefix(args[i], "/backups") || strings.HasPrefix(args[i], "/src") {
			args[i] = strings.TrimPrefix(args[i], "/")
		}
	}
	cmd := exec.Command("sh", args...)
	cmd.Dir = d.root
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(d.root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	for k, v := range opts.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return "", err
		}
		d.exits[id] = int64(exitErr.ExitCode())
	}
	d.outputs[id] = encodeDockerLogs(stdout.String(), stderr.String())
	return id, nil
}

func (d *shellDocker) WaitContainer(_ context.Context, id string) (int64, error) {
	return d.exits[id], nil
}

func (d *shellDocker) ContainerOutput(_ context.Context, id string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(d.outputs[id])), nil
}

func TestEveryHelperDisablesRestart(t *testing.T) {
	archive := gzipBytes(t, buildTestTar(t, map[string]string{"dump.sql": "SELECT 1;\n"}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write(archive)
		}
	}))
	defer srv.Close()

	dm := &fakeDockerManager{
		imagePresent: true,
		waitFn: func(_ string, opts docker.RunOpts) (int64, error) {
			if strings.HasPrefix(opts.Name, "clank-restore-check-") {
				return 1, nil // force the offsite download path
			}
			return 0, nil
		},
	}
	executor := newExecutor(dm, newHelperImageCoordinator(), time.Second)
	executor.httpClient = srv.Client()
	executor.urlValidator = allowLoopbackValidator

	for _, backupType := range []string{"all", "restore:all", "delete"} {
		cmd := newVolumeBackupCommand("aaaaaaaa-1")
		cmd.BackupType = backupType
		cmd.DeleteOnly = backupType == "delete"
		cmd.ContainerName = "db"
		cmd.DatabaseType = "postgres"
		cmd.RetentionCount = 1
		cmd.EnvVars = map[string]string{envOffsiteUploadURL: srv.URL, envOffsiteDownloadURL: srv.URL}
		if res := executor.Execute(context.Background(), cmd); !res.GetSuccess() {
			t.Fatalf("%s failed: %s", backupType, res.GetErrorMessage())
		}
	}

	names := map[string]bool{}
	for i, opts := range dm.containers() {
		names[opts.Name] = true
		if opts.RestartPolicy != container.RestartPolicyDisabled {
			t.Errorf("helper %s RestartPolicy = %q, want %q", opts.Name, opts.RestartPolicy, container.RestartPolicyDisabled)
		}
		if !dm.removed[fmt.Sprintf("container-%d", i+1)] {
			t.Errorf("helper %s was not removed", opts.Name)
		}
	}
	for _, want := range []string{
		"clank-backup-aaaaaaaa-", "clank-backup-vol-aaaaaaaa-", "clank-backup-meta-aaaaaaaa-",
		"clank-backup-offsite-up-aaaaaaaa-", "clank-backup-del-aaaaaaaa-", "clank-restore-check-aaaaaaaa-",
		"clank-restore-dl-aaaaaaaa-", "clank-restore-volcheck-aaaaaaaa-", "clank-restore-db-aaaaaaaa-",
		"clank-restore-vol-aaaaaaaa-0-",
	} {
		matched := false
		for name := range names {
			if strings.HasPrefix(name, want) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("helper with prefix %s never ran, so its restart policy is unchecked", want)
		}
	}
}

func TestUniqueHelperNamesAvoidCollisions(t *testing.T) {
	seen := make(map[string]bool, 32)
	for i := 0; i < 32; i++ {
		name := uniqueHelperName("clank-backup-helper")
		if !strings.HasPrefix(name, "clank-backup-helper-") {
			t.Fatalf("unexpected helper name %q", name)
		}
		if seen[name] {
			t.Fatalf("duplicate helper name generated: %q", name)
		}
		seen[name] = true
	}
}

func TestRestoreAllPreValidatesVolumesBeforeDatabase(t *testing.T) {
	t.Run("invalid volume name aborts before database restore", func(t *testing.T) {
		dm := &fakeDockerManager{imagePresent: true}
		cmd := volumeCommand("restore:all", "../escape")
		cmd.DatabaseType = "postgres"
		res := execute(dm, cmd)
		if res.GetSuccess() {
			t.Fatal("expected restore:all with invalid volume name to fail")
		}
		for _, opts := range dm.containers() {
			if strings.HasPrefix(opts.Name, "clank-restore-db-") {
				t.Fatalf("database restore ran despite invalid volume name: %s", opts.Name)
			}
		}
	})

	t.Run("missing volume archive aborts before database restore", func(t *testing.T) {
		dm := &fakeDockerManager{
			imagePresent: true,
			waitFn: func(_ string, opts docker.RunOpts) (int64, error) {
				if strings.HasPrefix(opts.Name, "clank-restore-volcheck-") {
					return 1, nil
				}
				return 0, nil
			},
		}
		cmd := volumeCommand("restore:all", "vol-a")
		cmd.DatabaseType = "postgres"
		res := execute(dm, cmd)
		if res.GetSuccess() {
			t.Fatal("expected restore:all with missing volume archive to fail")
		}
		for _, opts := range dm.containers() {
			if strings.HasPrefix(opts.Name, "clank-restore-db-") {
				t.Fatalf("database restore ran despite failed volume preflight: %s", opts.Name)
			}
		}
	})
}

func TestDumpHelperRemovedBeforeSizeCheck(t *testing.T) {
	for _, backupType := range []string{"database", "volume"} {
		t.Run(backupType, func(t *testing.T) {
			dm := &fakeDockerManager{imagePresent: true}
			sizeChecked := false
			dm.waitFn = func(_ string, opts docker.RunOpts) (int64, error) {
				if strings.HasPrefix(opts.Name, "clank-backup-helper-") {
					sizeChecked = true
					if !dm.removed["container-1"] {
						t.Error("size check ran while the dump helper still existed")
					}
				}
				return 0, nil
			}
			cmd := newVolumeBackupCommand("b-1")
			cmd.BackupType, cmd.ContainerName, cmd.DatabaseType = backupType, "db", "postgres"
			res := newExecutor(dm, newHelperImageCoordinator(), time.Second).Execute(context.Background(), cmd)
			if !res.GetSuccess() || !sizeChecked {
				t.Fatalf("success=%v sizeChecked=%v err=%q", res.GetSuccess(), sizeChecked, res.GetErrorMessage())
			}
		})
	}
}

func TestHelperRemovedWhenContextCancelled(t *testing.T) {
	for _, backupType := range []string{"database", "volume", "restore:database", "restore:volume"} {
		t.Run(backupType, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			dm := &fakeDockerManager{imagePresent: true}
			dm.waitFn = func(_ string, opts docker.RunOpts) (int64, error) {
				if strings.HasPrefix(opts.Name, "clank-restore-check-") {
					return 0, nil
				}
				cancel()
				return -1, ctx.Err()
			}
			cmd := newVolumeBackupCommand("b-1")
			cmd.BackupType, cmd.ContainerName, cmd.DatabaseType = backupType, "db", "postgres"
			res := newExecutor(dm, newHelperImageCoordinator(), time.Second).Execute(ctx, cmd)
			if res.GetSuccess() {
				t.Fatal("cancelled operation reported success")
			}
			if got, want := len(dm.removed), len(dm.containers()); got != want {
				t.Fatalf("removed %d of %d helpers", got, want)
			}
		})
	}
}

func TestDumpIsPromotedOnlyOnSuccess(t *testing.T) {
	cases := []struct{ dbType, tool, outFile, stub string }{
		{"postgres", "pg_dump", "dump.sql", `printf new-dump`},
		{"mysql", "mysqldump", "dump.sql", `printf new-dump`},
		{"mongo", "mongodump", "dump.archive", `for a in "$@"; do case "$a" in --archive=*) printf new-dump > "${a#--archive=}";; esac; done`},
	}
	const dir = "backups/optionidea/optionidea-daily-span/b-1"

	for _, tc := range cases {
		for _, exitCode := range []int{0, 3} {
			t.Run(fmt.Sprintf("%s exit %d", tc.dbType, exitCode), func(t *testing.T) {
				dm := newShellDocker(t)
				dm.write("bin/"+tc.tool, fmt.Sprintf("#!/bin/sh\n%s\nexit %d\n", tc.stub, exitCode))
				dm.write(dir+"/"+tc.outFile, "previous-good-dump")

				cmd := newVolumeBackupCommand("b-1")
				cmd.BackupType, cmd.ContainerName, cmd.DatabaseType = "database", "db", tc.dbType
				res := newExecutor(dm, newHelperImageCoordinator(), time.Second).Execute(context.Background(), cmd)

				got, err := os.ReadFile(filepath.Join(dm.root, dir, tc.outFile))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(dm.root, dir, tc.outFile+".tmp")); !os.IsNotExist(err) {
					t.Errorf("temporary dump left behind (stat err = %v)", err)
				}
				if exitCode == 0 {
					if !res.GetSuccess() || string(got) != "new-dump" || res.GetSizeBytes() != int64(len("new-dump")) {
						t.Fatalf("success=%v err=%q dump=%q size=%d", res.GetSuccess(), res.GetErrorMessage(), got, res.GetSizeBytes())
					}
					return
				}
				if res.GetSuccess() || !strings.Contains(res.GetErrorMessage(), "exited with code 3") {
					t.Fatalf("success=%v err=%q, want the dump tool's exit code", res.GetSuccess(), res.GetErrorMessage())
				}
				if string(got) != "previous-good-dump" {
					t.Fatalf("failed dump overwrote the existing one: %q", got)
				}
			})
		}
	}
}

func TestVolumeArchiveIsNotPromotedOnFailure(t *testing.T) {
	dm := newShellDocker(t)
	dm.write("bin/tar", "#!/bin/sh\nprintf partial > \"$2\"\nexit 2\n")

	res := newExecutor(dm, newHelperImageCoordinator(), time.Second).Execute(context.Background(), newVolumeBackupCommand("b-1"))
	if res.GetSuccess() {
		t.Fatal("volume backup succeeded although tar failed")
	}
	if left := dm.ls("backups/optionidea/optionidea-daily-span/b-1"); len(left) != 0 {
		t.Fatalf("partial archive left behind: %v", left)
	}
}

func TestRetentionPrunesOldestCompletedBackups(t *testing.T) {
	const serviceDir = "backups/optionidea/optionidea-daily-span"
	// Age order is the reverse of lexical order, and the new backup sorts first
	// lexically, so sorting by name would delete exactly the wrong ones.
	const current = "00000000-0000-4000-8000-000000000000"
	byAge := []string{"ffff-oldest", "cccc-older", "bbbb-newer", "aaaa-newest"}

	for _, tc := range []struct {
		retention int32
		want      []string
	}{
		{10, []string{current, "aaaa-newest", "bbbb-newer", "cccc-older", "ffff-oldest"}},
		{5, []string{current, "aaaa-newest", "bbbb-newer", "cccc-older", "ffff-oldest"}},
		{3, []string{current, "aaaa-newest", "bbbb-newer"}},
		{1, []string{current}},
	} {
		t.Run(fmt.Sprintf("retention %d", tc.retention), func(t *testing.T) {
			dm := newShellDocker(t)
			for i, id := range byAge {
				meta := serviceDir + "/" + id + "/metadata.json"
				dm.write(meta, "{}")
				when := time.Now().Add(time.Duration(i-len(byAge)) * time.Hour)
				if err := os.Chtimes(filepath.Join(dm.root, meta), when, when); err != nil {
					t.Fatal(err)
				}
			}
			// None of these is a completed backup: not counted, not deleted.
			unrelated := []string{"in-progress", "name with spaces", "stray-file"}
			dm.write(serviceDir+"/in-progress/dump.sql.tmp", "partial")
			dm.write(serviceDir+"/name with spaces/metadata.json", "{}")
			dm.write(serviceDir+"/stray-file", "x")

			cmd := newVolumeBackupCommand(current)
			cmd.RetentionCount = tc.retention
			res := newExecutor(dm, newHelperImageCoordinator(), time.Second).Execute(context.Background(), cmd)
			if !res.GetSuccess() {
				t.Fatalf("Execute() failed: %s", res.GetErrorMessage())
			}

			want := append(slices.Clone(tc.want), unrelated...)
			slices.Sort(want)
			if got := dm.ls(serviceDir); !slices.Equal(got, want) {
				t.Fatalf("remaining = %v\nwant        %v", got, want)
			}
		})
	}
}

func TestSelectBackupsToPruneNeverSelectsCurrent(t *testing.T) {
	// A clock step backwards can make the new backup look like the oldest.
	entries := []backupEntry{{"current", 1}, {"b", 20}, {"a", 30}, {"c", 10}}
	for retention, want := range map[int][]string{1: {"c", "b", "a"}, 2: {"c", "b"}, 3: {"c"}, 4: nil} {
		if got := selectBackupsToPrune(entries, "current", retention); !slices.Equal(got, want) {
			t.Errorf("retention %d: got %v, want %v", retention, got, want)
		}
	}
}
