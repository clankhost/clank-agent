// Package backup implements service data backup operations.
//
// Backups are stored in a "clank-backups" Docker volume, organised as:
//
//	<project-slug>/<service-slug>/<backup-id>/
//
// Database dumps use docker exec on the running container. Volume backups
// use an ephemeral alpine container with the service volumes mounted read-only.
package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	clankv1 "github.com/clankhost/clank-agent/gen/clank/v1"
	"github.com/clankhost/clank-agent/internal/docker"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
)

const (
	backupVolumeName        = "clank-backups"
	alpineHelperImage       = "alpine:3.20"
	helperImagePullTimeout  = 2 * time.Minute
	dbImagePullTimeout      = 10 * time.Minute // database images are hundreds of MB
	helperCleanupTimeout    = 30 * time.Second
	maxHelperLogBytes       = 1 << 20 // 1 MiB
	envOffsiteUploadURL     = "__CLANK_OFFSITE_UPLOAD_URL"
	envOffsiteDownloadURL   = "__CLANK_OFFSITE_DOWNLOAD_URL"
	offsiteTransferTimeout  = 15 * time.Minute
	maxOffsiteDownloadBytes = 20 << 30 // 20 GiB
	offsiteUploadedMarker   = "offsite_uploaded"
	restoreCompletedMarker  = "restore_completed"
)

var safeBackupSegmentRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

func validateBackupSegment(field, value string) error {
	if value == "" {
		return fmt.Errorf("invalid %s: must not be empty", field)
	}
	if value == "." || value == ".." || strings.Contains(value, "..") || strings.ContainsAny(value, `/\`) {
		return fmt.Errorf("invalid %s %q: path traversal not allowed", field, value)
	}
	if !safeBackupSegmentRe.MatchString(value) {
		return fmt.Errorf("invalid %s %q: contains disallowed characters", field, value)
	}
	return nil
}

func validateBackupCommandIDs(cmd *clankv1.BackupCommand) error {
	if err := validateBackupSegment("project_slug", cmd.GetProjectSlug()); err != nil {
		return err
	}
	if err := validateBackupSegment("service_slug", cmd.GetServiceSlug()); err != nil {
		return err
	}
	if err := validateBackupSegment("backup_id", cmd.GetBackupId()); err != nil {
		return err
	}
	return nil
}

func shortID(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n]
}

// uniqueHelperName appends a random hex suffix to a helper container name prefix
// so concurrent or retried backup/restore helpers never collide on container name.
func uniqueHelperName(prefix string) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%x", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b[:]))
}

type dockerManager interface {
	ImageExists(context.Context, string) (bool, error)
	PullImage(context.Context, string, *docker.RegistryAuth, func(string)) error
	FindContainerByLabel(context.Context, string, string) (string, string, error)
	ContainerExec(context.Context, string, []string) (int, string, error)
	RunContainer(context.Context, docker.RunOpts) (string, error)
	StopAndRemove(context.Context, string) error
	StopContainer(context.Context, string) error
	StartContainer(context.Context, string) error
	RunningContainersUsingVolume(context.Context, string) ([]string, error)
	WaitContainer(context.Context, string) (int64, error)
	ContainerOutput(context.Context, string) (io.ReadCloser, error)
	CopyFromContainer(context.Context, string, string) (io.ReadCloser, error)
	CopyToContainer(context.Context, string, string, io.Reader) error
}

// helperImageCoordinator makes concurrent backups share one pull per image.
// Locks are per image so a slow database pull never blocks alpine helpers.
type helperImageCoordinator struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

func newHelperImageCoordinator() *helperImageCoordinator {
	return &helperImageCoordinator{locks: map[string]chan struct{}{}}
}

func (c *helperImageCoordinator) lockFor(image string) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	lock, ok := c.locks[image]
	if !ok {
		lock = make(chan struct{}, 1)
		lock <- struct{}{}
		c.locks[image] = lock
	}
	return lock
}

var sharedHelperImageCoordinator = newHelperImageCoordinator()

// Executor performs backup operations using the Docker API.
type Executor struct {
	docker             dockerManager
	helperImage        *helperImageCoordinator
	helperImageTimeout time.Duration
	httpClient         *http.Client
	urlValidator       func(string) error
	maxDownloadBytes   int64
}

// NewExecutor creates a backup executor.
func NewExecutor(dm *docker.Manager) *Executor {
	return newExecutor(dm, sharedHelperImageCoordinator, helperImagePullTimeout)
}

func newExecutor(dm dockerManager, coordinator *helperImageCoordinator, timeout time.Duration) *Executor {
	return &Executor{
		docker:             dm,
		helperImage:        coordinator,
		helperImageTimeout: timeout,
		httpClient:         &http.Client{},
		urlValidator:       validateHTTPSOffsiteURL,
		maxDownloadBytes:   maxOffsiteDownloadBytes,
	}
}

// ensure pulls image unless it is already present locally. Docker's create API
// never pulls, so every helper needs this before it can start.
func (c *helperImageCoordinator) ensure(ctx context.Context, timeout time.Duration, dm dockerManager, image string) error {
	ensureCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ensureCtx.Err(); err != nil {
		return fmt.Errorf("waiting for image check: %w", err)
	}

	lock := c.lockFor(image)
	select {
	case <-ensureCtx.Done():
		return fmt.Errorf("waiting for image check: %w", ensureCtx.Err())
	case <-lock:
	}
	defer func() { lock <- struct{}{} }()

	exists, err := dm.ImageExists(ensureCtx, image)
	if err != nil {
		return fmt.Errorf("checking local image: %w", err)
	}
	if exists {
		return nil
	}

	if err := dm.PullImage(ensureCtx, image, nil, func(string) {}); err != nil {
		return fmt.Errorf("pull failed: %w", err)
	}
	return nil
}

func (e *Executor) runAlpineHelper(ctx context.Context, opts docker.RunOpts) (string, error) {
	opts.Image = alpineHelperImage
	return e.runHelper(ctx, opts)
}

// runHelper starts a one-shot helper container, pulling its image if needed.
// Every backup/restore helper must go through here: with the default
// unless-stopped policy Docker would re-run the helper after it exits,
// truncating the dump it just wrote.
func (e *Executor) runHelper(ctx context.Context, opts docker.RunOpts) (string, error) {
	timeout := e.helperImageTimeout
	if opts.Image != alpineHelperImage {
		timeout = dbImagePullTimeout
	}
	if err := e.helperImage.ensure(ctx, timeout, e.docker, opts.Image); err != nil {
		return "", fmt.Errorf("ensuring backup helper image %s: %w", opts.Image, err)
	}
	opts.RestartPolicy = container.RestartPolicyDisabled
	// Backup helpers are agent-owned and must reach the clank-backups volume.
	opts.AllowReservedVolumes = true
	return e.docker.RunContainer(ctx, opts)
}

// removeHelper stops and removes a helper container, even if ctx is already
// cancelled. Removing an already-removed helper is harmless.
func (e *Executor) removeHelper(ctx context.Context, helperID string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), helperCleanupTimeout)
	defer cancel()
	_ = e.docker.StopAndRemove(cleanupCtx, helperID)
}

// Execute runs the backup described by cmd and returns the result.
func (e *Executor) Execute(ctx context.Context, cmd *clankv1.BackupCommand) *clankv1.BackupResult {
	result := &clankv1.BackupResult{
		CommandId: cmd.GetCommandId(),
		BackupId:  cmd.GetBackupId(),
	}

	if err := validateBackupCommandIDs(cmd); err != nil {
		result.ErrorMessage = err.Error()
		return result
	}

	// Handle delete-only cleanup
	if cmd.GetDeleteOnly() {
		err := e.deleteBackup(ctx, cmd)
		if err != nil {
			result.ErrorMessage = err.Error()
		} else {
			result.Success = true
		}
		return result
	}

	backupDir := path.Join(cmd.GetProjectSlug(), cmd.GetServiceSlug(), cmd.GetBackupId())
	backupType := cmd.GetBackupType()

	// Handle restore operations
	if strings.HasPrefix(backupType, "restore:") {
		return e.executeRestore(ctx, cmd, backupDir, backupType)
	}

	var totalSize int64
	var allFiles []string

	switch backupType {
	case "database":
		size, files, err := e.databaseBackup(ctx, cmd, backupDir)
		if err != nil {
			result.ErrorMessage = fmt.Sprintf("database backup failed: %v", err)
			return result
		}
		totalSize = size
		allFiles = files

	case "volume":
		size, files, err := e.volumeBackup(ctx, cmd, backupDir)
		if err != nil {
			result.ErrorMessage = fmt.Sprintf("volume backup failed: %v", err)
			return result
		}
		totalSize = size
		allFiles = files

	case "all":
		dbSize, dbFiles, err := e.databaseBackup(ctx, cmd, backupDir)
		if err != nil {
			result.ErrorMessage = fmt.Sprintf("database backup failed: %v", err)
			return result
		}
		volSize, volFiles, err := e.volumeBackup(ctx, cmd, backupDir)
		if err != nil {
			result.ErrorMessage = fmt.Sprintf("volume backup failed: %v", err)
			return result
		}
		totalSize = dbSize + volSize
		allFiles = append(dbFiles, volFiles...)

	default:
		result.ErrorMessage = fmt.Sprintf("unknown backup type: %s", backupType)
		return result
	}

	// metadata.json marks the backup as complete. Restores ignore a directory
	// without it, so a backup that could not write it must not report success.
	if err := e.writeMetadata(ctx, cmd, backupDir, totalSize, allFiles); err != nil {
		result.ErrorMessage = fmt.Sprintf("writing backup metadata failed: %v", err)
		return result
	}
	allFiles = append(allFiles, "metadata.json")

	// Best-effort offsite upload when presigned URL is provided
	if uploadURL := strings.TrimSpace(cmd.GetEnvVars()[envOffsiteUploadURL]); uploadURL != "" {
		if err := e.uploadOffsite(ctx, cmd, backupDir, uploadURL); err != nil {
			log.Printf("Offsite upload failed for backup %s: %v", cmd.GetBackupId(), err)
		} else {
			allFiles = append(allFiles, offsiteUploadedMarker)
		}
	}

	// Enforce retention on the agent side
	if cmd.GetRetentionCount() > 0 {
		e.enforceRetention(ctx, cmd)
	}

	result.Success = true
	result.SizeBytes = totalSize
	result.Files = allFiles
	return result
}

// databaseBackup runs a dump from an ephemeral sidecar container connected to
// the service's network and writes directly to the clank-backups volume.
func (e *Executor) databaseBackup(ctx context.Context, cmd *clankv1.BackupCommand, backupDir string) (int64, []string, error) {
	containerName := cmd.GetContainerName()
	dbType := cmd.GetDatabaseType()

	if containerName == "" {
		return 0, nil, fmt.Errorf("no container name for database backup")
	}

	var outFile string
	switch dbType {
	case "postgres", "mysql":
		outFile = "dump.sql"
	case "mongo":
		outFile = "dump.archive"
	default:
		return 0, nil, fmt.Errorf("unsupported database type: %s", dbType)
	}

	log.Printf("Running database backup for %s (%s)", cmd.GetServiceSlug(), dbType)

	size, err := e.runDumpViaHelper(ctx, cmd, backupDir, outFile, dbType)
	if err != nil {
		return 0, nil, err
	}

	return size, []string{outFile}, nil
}

// runDumpViaHelper runs the database dump from an ephemeral sidecar container
// that connects to the service's network and writes directly to the backup volume.
func (e *Executor) runDumpViaHelper(ctx context.Context, cmd *clankv1.BackupCommand, backupDir, outFile, dbType string) (int64, error) {
	envVars := sanitizeDBEnvVars(cmd.GetEnvVars())
	serviceSlug := cmd.GetServiceSlug()
	backupRoot := path.Join("/backups", backupDir)
	outPath := path.Join(backupRoot, outFile)

	// Determine image, env, and dump command (no shell interpolation of untrusted
	// inputs). Dumps go to a .tmp file that is renamed into place only on success,
	// so a partial dump never appears under the final name.
	tmpPath := outPath + ".tmp"
	var image string
	var command []string
	var env map[string]string

	switch dbType {
	case "postgres":
		user := envOrDefault(envVars, "POSTGRES_USER", "postgres")
		db := envOrDefault(envVars, "POSTGRES_DB", "postgres")
		image = "postgres:16-alpine"
		env = map[string]string{
			"PGPASSWORD": envOrDefault(envVars, "POSTGRES_PASSWORD", ""),
		}
		command = []string{
			`mkdir -p -- "$1" && pg_dump --clean --if-exists -h "$2" -U "$3" -- "$4" > "$5" && mv -f -- "$5" "$6" || { rc=$?; rm -f -- "$5"; exit "$rc"; }`,
			"--",
			backupRoot, serviceSlug, user, db, tmpPath, outPath,
		}

	case "mysql":
		image = "mysql:8.0"
		env = map[string]string{
			"MYSQL_PWD": envOrDefault(envVars, "MYSQL_ROOT_PASSWORD", ""),
		}
		command = []string{
			`mkdir -p -- "$1" && mysqldump -h "$2" -u root --all-databases > "$3" 2>/dev/null && mv -f -- "$3" "$4" || { rc=$?; rm -f -- "$3"; exit "$rc"; }`,
			"--",
			backupRoot, serviceSlug, tmpPath, outPath,
		}

	case "mongo":
		image = "mongo:7"
		command = []string{
			`mkdir -p -- "$1" && mongodump --host "$2" --archive="$3" && mv -f -- "$3" "$4" || { rc=$?; rm -f -- "$3"; exit "$rc"; }`,
			"--",
			backupRoot, serviceSlug, tmpPath, outPath,
		}
		if user, toolsEnv := mongoAuth(envVars); user != "" {
			env = toolsEnv
			command = []string{
				`mkdir -p -- "$1" && ` + writeMongoConfig + ` && mongodump --host "$2" ` + mongoAuthFlags + `"$5" --archive="$3" && mv -f -- "$3" "$4" || { rc=$?; rm -f -- "$3"; exit "$rc"; }`,
				"--",
				backupRoot, serviceSlug, tmpPath, outPath, user,
			}
		}

	default:
		return 0, fmt.Errorf("unsupported database type: %s", dbType)
	}

	// Resolve project network
	projectNetwork := fmt.Sprintf("clank-project-%s", cmd.GetProjectSlug())
	helperName := uniqueHelperName(fmt.Sprintf("clank-backup-%s", shortID(cmd.GetBackupId(), 8)))

	helperID, err := e.runHelper(ctx, docker.RunOpts{
		Image:      image,
		Name:       helperName,
		Env:        env,
		Entrypoint: []string{"sh", "-c"},
		Command:    command,
		Network:    projectNetwork,
		Volumes: []docker.VolumeMount{
			{Name: backupVolumeName, MountPath: "/backups"},
		},
	})
	if err != nil {
		return 0, fmt.Errorf("starting dump helper: %w", err)
	}
	defer e.removeHelper(ctx, helperID)

	// Wait for completion
	exitCode, err := e.docker.WaitContainer(ctx, helperID)
	e.removeHelper(ctx, helperID)
	if err != nil {
		return 0, fmt.Errorf("waiting for dump: %w", err)
	}
	if exitCode != 0 {
		return 0, fmt.Errorf("dump helper exited with code %d", exitCode)
	}

	size, err := e.filesSize(ctx, outPath)
	if err != nil {
		return 0, fmt.Errorf("checking dump size: %w", err)
	}
	if size == 0 {
		return 0, fmt.Errorf("dump is empty")
	}
	return size, nil
}

// filesSize returns the total size in bytes of files in the backup volume.
func (e *Executor) filesSize(ctx context.Context, paths ...string) (int64, error) {
	out, err := e.execInHelper(ctx, `total=0
for f in "$@"; do
  size="$(stat -c %s -- "$f")" || exit 1
  total=$((total + size))
done
echo "$total"`, paths...)
	if err != nil {
		return 0, err
	}
	size, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("unexpected size output: %w", err)
	}
	return size, nil
}

// volumeArchiveName is the backup file that holds the named volume.
func volumeArchiveName(volume string) string { return volume + ".tar.gz" }

// volumeBackup tars the service's mounted volumes into the backup directory.
func (e *Executor) volumeBackup(ctx context.Context, cmd *clankv1.BackupCommand, backupDir string) (int64, []string, error) {
	volumeMounts := cmd.GetVolumeMounts()
	if len(volumeMounts) == 0 {
		return 0, nil, nil // nothing to back up
	}

	log.Printf("Running volume backup for %s (%d volumes)", cmd.GetServiceSlug(), len(volumeMounts))

	var mounts []docker.VolumeMount
	var tarArgs []string // source directory and archive path of each volume
	var files, archives []string
	backupRoot := path.Join("/backups", backupDir)

	// Mount backup volume + all service volumes
	mounts = append(mounts, docker.VolumeMount{Name: backupVolumeName, MountPath: "/backups"})
	for i, vm := range volumeMounts {
		if err := validateBackupSegment("volume_name", vm.GetName()); err != nil {
			return 0, nil, err
		}
		srcPath := fmt.Sprintf("/src%d", i)
		mounts = append(mounts, docker.VolumeMount{Name: vm.GetName(), MountPath: srcPath})

		// Each volume gets its own tar file, named after the volume so that a
		// restore finds it even if the service's mounts have changed since.
		tarName := volumeArchiveName(vm.GetName())
		archive := path.Join(backupRoot, tarName)
		tarArgs = append(tarArgs, srcPath, archive)
		files = append(files, tarName)
		archives = append(archives, archive)
	}

	script := `set -e
backup_dir="$1"
shift
mkdir -p -- "$backup_dir"
while [ "$#" -gt 0 ]; do
  src="$1"
  out="$2"
  shift 2
  tar czf "$out.tmp" -C "$src" . || { rc=$?; rm -f -- "$out.tmp"; exit "$rc"; }
  mv -f -- "$out.tmp" "$out"
done`

	command := make([]string, 0, 3+len(tarArgs))
	command = append(command, script, "--", backupRoot)
	command = append(command, tarArgs...)

	helperName := uniqueHelperName(fmt.Sprintf("clank-backup-vol-%s", shortID(cmd.GetBackupId(), 8)))
	helperID, err := e.runAlpineHelper(ctx, docker.RunOpts{
		Name:       helperName,
		Entrypoint: []string{"sh", "-c"},
		Command:    command,
		Volumes:    mounts,
	})
	if err != nil {
		return 0, nil, fmt.Errorf("starting volume backup helper: %w", err)
	}
	defer e.removeHelper(ctx, helperID)

	exitCode, err := e.docker.WaitContainer(ctx, helperID)
	e.removeHelper(ctx, helperID)
	if err != nil {
		return 0, nil, fmt.Errorf("waiting for volume backup: %w", err)
	}
	if exitCode != 0 {
		return 0, nil, fmt.Errorf("volume backup helper exited with code %d", exitCode)
	}

	totalSize, err := e.filesSize(ctx, archives...)
	if err != nil {
		return 0, nil, fmt.Errorf("checking volume archive size: %w", err)
	}
	return totalSize, files, nil
}

// writeMetadata atomically writes metadata.json to the backup directory. It is
// the completion marker, so it must be written after every other backup file.
func (e *Executor) writeMetadata(ctx context.Context, cmd *clankv1.BackupCommand, backupDir string, size int64, files []string) error {
	meta := map[string]interface{}{
		"backup_id":     cmd.GetBackupId(),
		"service_slug":  cmd.GetServiceSlug(),
		"project_slug":  cmd.GetProjectSlug(),
		"backup_type":   cmd.GetBackupType(),
		"database_type": cmd.GetDatabaseType(),
		"size_bytes":    size,
		"files":         files,
		"created_at":    time.Now().UTC().Format(time.RFC3339),
	}
	if cmd.GetBackupType() != "database" {
		volumes := make([]map[string]string, 0, len(cmd.GetVolumeMounts()))
		for _, vm := range cmd.GetVolumeMounts() {
			volumes = append(volumes, map[string]string{
				"name":       vm.GetName(),
				"mount_path": vm.GetMountPath(),
				"archive":    volumeArchiveName(vm.GetName()),
			})
		}
		meta["volumes"] = volumes
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshaling metadata: %w", err)
	}

	backupRoot := path.Join("/backups", backupDir)
	helperName := uniqueHelperName(fmt.Sprintf("clank-backup-meta-%s", shortID(cmd.GetBackupId(), 8)))

	helperID, err := e.runAlpineHelper(ctx, docker.RunOpts{
		Name:       helperName,
		Env:        map[string]string{"CLANK_BACKUP_META": string(metaJSON)},
		Entrypoint: []string{"sh", "-c"},
		Command:    []string{`mkdir -p -- "$1" && printf '%s\n' "$CLANK_BACKUP_META" > "$1/metadata.json.tmp" && mv -f -- "$1/metadata.json.tmp" "$1/metadata.json"`, "--", backupRoot},
		Volumes: []docker.VolumeMount{
			{Name: backupVolumeName, MountPath: "/backups"},
		},
	})
	if err != nil {
		return fmt.Errorf("starting metadata helper: %w", err)
	}
	defer e.removeHelper(ctx, helperID)

	exitCode, err := e.docker.WaitContainer(ctx, helperID)
	if err != nil {
		return fmt.Errorf("waiting for metadata helper: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("metadata helper exited with code %d", exitCode)
	}
	return nil
}

// deleteBackup removes a backup directory from the backup volume.
func (e *Executor) deleteBackup(ctx context.Context, cmd *clankv1.BackupCommand) error {
	if err := validateBackupCommandIDs(cmd); err != nil {
		return err
	}
	backupRoot := path.Join("/backups", cmd.GetProjectSlug(), cmd.GetServiceSlug(), cmd.GetBackupId())

	helperName := uniqueHelperName(fmt.Sprintf("clank-backup-del-%s", shortID(cmd.GetBackupId(), 8)))
	helperID, err := e.runAlpineHelper(ctx, docker.RunOpts{
		Name:       helperName,
		Entrypoint: []string{"sh", "-c"},
		Command:    []string{`rm -rf -- "$1"`, "--", backupRoot},
		Volumes: []docker.VolumeMount{
			{Name: backupVolumeName, MountPath: "/backups"},
		},
	})
	if err != nil {
		return fmt.Errorf("starting delete helper: %w", err)
	}
	defer e.removeHelper(ctx, helperID)

	exitCode, err := e.docker.WaitContainer(ctx, helperID)
	if err != nil {
		return fmt.Errorf("waiting for delete: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("delete helper exited with code %d", exitCode)
	}
	log.Printf("Deleted backup %s/%s/%s", cmd.GetProjectSlug(), cmd.GetServiceSlug(), cmd.GetBackupId())
	return nil
}

// listBackupsScript prints "<epoch seconds> <directory>" for each completed
// backup under $1. metadata.json is written last, so its presence marks a backup
// as complete and its mtime is the completion time. Directories without it
// (failed or still running) are skipped, matching the control plane, which only
// counts completed backups towards retention.
const listBackupsScript = `cd -- "$1" 2>/dev/null || exit 0
for d in */; do
  d="${d%/}"
  [ ! -L "$d" ] && [ -f "$d/metadata.json" ] || continue
  printf '%s %s\n' "$(stat -c %Y -- "$d/metadata.json")" "$d"
done`

type backupEntry struct {
	id        string
	createdAt int64 // Unix seconds
}

// parseBackupEntries parses listBackupsScript output, skipping any line that is
// not a timestamp followed by a safe directory name.
func parseBackupEntries(output string) []backupEntry {
	var entries []backupEntry
	for _, line := range strings.Split(output, "\n") {
		ts, id, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		createdAt, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			continue
		}
		if err := validateBackupSegment("retention_dir", id); err != nil {
			log.Printf("Retention prune: skipping unexpected entry: %v", err)
			continue
		}
		entries = append(entries, backupEntry{id: id, createdAt: createdAt})
	}
	return entries
}

// selectBackupsToPrune returns the IDs of the oldest backups beyond the retention
// count, oldest first. currentID counts towards retention but is never returned.
func selectBackupsToPrune(entries []backupEntry, currentID string, retention int) []string {
	keep := retention
	candidates := make([]backupEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.id == currentID {
			keep--
			continue
		}
		candidates = append(candidates, entry)
	}
	excess := len(candidates) - max(keep, 0)
	if excess <= 0 {
		return nil
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].createdAt < candidates[j].createdAt
	})
	ids := make([]string, excess)
	for i := range ids {
		ids[i] = candidates[i].id
	}
	return ids
}

// enforceRetention prunes the oldest completed backups beyond the retention count.
// The backup that was just created is never pruned.
func (e *Executor) enforceRetention(ctx context.Context, cmd *clankv1.BackupCommand) {
	serviceDir := path.Join(cmd.GetProjectSlug(), cmd.GetServiceSlug())
	serviceRoot := path.Join("/backups", serviceDir)
	retention := int(cmd.GetRetentionCount())
	if retention < 1 {
		retention = 5
	}

	output, err := e.execInHelper(ctx, listBackupsScript, serviceRoot)
	if err != nil {
		log.Printf("Retention prune: listing backups in %s failed: %v", serviceDir, err)
		return
	}

	for _, id := range selectBackupsToPrune(parseBackupEntries(output), cmd.GetBackupId(), retention) {
		log.Printf("Retention prune: deleting backup dir %s/%s", serviceDir, id)
		if _, err := e.execInHelper(ctx, `rm -rf -- "$1"`, path.Join(serviceRoot, id)); err != nil {
			log.Printf("Retention prune: deleting %s/%s failed: %v", serviceDir, id, err)
		}
	}
}

// execInHelper runs a shell command in an ephemeral alpine container with
// the backup volume mounted. Returns the demuxed stdout output.
func (e *Executor) execInHelper(ctx context.Context, shellCmd string, args ...string) (string, error) {
	helperName := uniqueHelperName("clank-backup-helper")
	command := make([]string, 0, 2+len(args))
	command = append(command, shellCmd, "--")
	command = append(command, args...)

	helperID, err := e.runAlpineHelper(ctx, docker.RunOpts{
		Name:       helperName,
		Entrypoint: []string{"sh", "-c"},
		Command:    command,
		Volumes: []docker.VolumeMount{
			{Name: backupVolumeName, MountPath: "/backups"},
		},
	})
	if err != nil {
		return "", err
	}
	defer e.removeHelper(ctx, helperID)

	exitCode, err := e.docker.WaitContainer(ctx, helperID)
	if err != nil {
		return "", fmt.Errorf("waiting for helper: %w", err)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("helper exited with code %d", exitCode)
	}

	// Read and demux Docker multiplexed stdout/stderr output
	reader, err := e.docker.ContainerOutput(ctx, helperID)
	if err != nil {
		return "", err
	}
	defer reader.Close()

	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, io.LimitReader(reader, maxHelperLogBytes)); err != nil {
		return "", fmt.Errorf("demuxing helper logs: %w", err)
	}
	return stdout.String(), nil
}

// envOrDefault returns the value for key from the map, or the fallback.
func envOrDefault(m map[string]string, key, fallback string) string {
	if v, ok := m[key]; ok && v != "" {
		return v
	}
	return fallback
}
