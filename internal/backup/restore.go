package backup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path"
	"slices"
	"strconv"
	"strings"

	clankv1 "github.com/clankhost/clank-agent/gen/clank/v1"
	"github.com/clankhost/clank-agent/internal/docker"
)

// executeRestore handles restore:database, restore:volume, and restore:all commands.
func (e *Executor) executeRestore(ctx context.Context, cmd *clankv1.BackupCommand, backupDir, backupType string) *clankv1.BackupResult {
	result := &clankv1.BackupResult{
		CommandId: cmd.GetCommandId(),
		BackupId:  cmd.GetBackupId(),
	}

	switch backupType {
	case "restore:database", "restore:volume", "restore:all":
	default:
		result.ErrorMessage = fmt.Sprintf("unknown restore type: %s", backupType)
		return result
	}

	exists, err := e.backupDirExists(ctx, cmd, backupDir)
	if err != nil {
		result.ErrorMessage = fmt.Sprintf("checking local backup directory: %v", err)
		return result
	}

	if !exists {
		downloadURL := strings.TrimSpace(cmd.GetEnvVars()[envOffsiteDownloadURL])
		if downloadURL == "" {
			result.ErrorMessage = fmt.Sprintf("complete local backup /backups/%s not found (missing directory or metadata.json) and no offsite download URL provided", backupDir)
			return result
		}
		log.Printf("Local backup %s missing or incomplete; downloading from offsite storage (%s)", cmd.GetBackupId(), redactURL(downloadURL))
		if err := e.downloadOffsite(ctx, cmd, backupDir, downloadURL); err != nil {
			result.ErrorMessage = fmt.Sprintf("offsite backup download failed: %v", err)
			return result
		}
	}

	switch backupType {
	case "restore:database":
		if err := e.restoreDatabase(ctx, cmd, backupDir); err != nil {
			result.ErrorMessage = fmt.Sprintf("database restore failed: %v", err)
			return result
		}
	case "restore:volume":
		if err := e.restoreVolumes(ctx, cmd, backupDir); err != nil {
			result.ErrorMessage = fmt.Sprintf("volume restore failed: %v", err)
			return result
		}
	case "restore:all":
		if err := e.validateRestoreVolumes(ctx, cmd, backupDir); err != nil {
			result.ErrorMessage = fmt.Sprintf("volume restore preflight failed: %v", err)
			return result
		}
		if err := e.restoreDatabase(ctx, cmd, backupDir); err != nil {
			result.ErrorMessage = fmt.Sprintf("database restore failed: %v", err)
			return result
		}
		if err := e.restoreVolumes(ctx, cmd, backupDir); err != nil {
			result.ErrorMessage = fmt.Sprintf("volume restore failed: %v", err)
			return result
		}
	}

	result.Success = true
	result.Files = []string{restoreCompletedMarker}
	return result
}

// backupDirExists reports whether /backups/<backupDir> holds a complete backup.
// metadata.json is written last, so a directory without it is a partial or
// failed backup and must not be restored.
func (e *Executor) backupDirExists(ctx context.Context, cmd *clankv1.BackupCommand, backupDir string) (bool, error) {
	backupRoot := path.Join("/backups", backupDir)
	helperName := uniqueHelperName(fmt.Sprintf("clank-restore-check-%s", shortID(cmd.GetBackupId(), 8)))

	helperID, err := e.runAlpineHelper(ctx, docker.RunOpts{
		Name:       helperName,
		Entrypoint: []string{"sh", "-c"},
		Command:    []string{`[ -f "$1/metadata.json" ]`, "--", backupRoot},
		Volumes: []docker.VolumeMount{
			{Name: backupVolumeName, MountPath: "/backups", ReadOnly: true},
		},
	})
	if err != nil {
		return false, fmt.Errorf("starting backup check helper: %w", err)
	}
	defer e.removeHelper(ctx, helperID)

	exitCode, err := e.docker.WaitContainer(ctx, helperID)
	if err != nil {
		return false, fmt.Errorf("waiting for backup check helper: %w", err)
	}
	return exitCode == 0, nil
}

// restoreDatabase restores a database dump from /backups/<backupDir> into the target service container.
func (e *Executor) restoreDatabase(ctx context.Context, cmd *clankv1.BackupCommand, backupDir string) error {
	dbType := cmd.GetDatabaseType()
	envVars := sanitizeDBEnvVars(cmd.GetEnvVars())
	serviceSlug := cmd.GetServiceSlug()
	backupRoot := path.Join("/backups", backupDir)

	var image string
	var command []string
	var env map[string]string

	switch dbType {
	case "postgres":
		user := envOrDefault(envVars, "POSTGRES_USER", "postgres")
		db := envOrDefault(envVars, "POSTGRES_DB", "postgres")
		dumpPath := path.Join(backupRoot, "dump.sql")
		image = "postgres:16-alpine"
		env = map[string]string{
			"PGPASSWORD": envOrDefault(envVars, "POSTGRES_PASSWORD", ""),
		}
		command = []string{
			`[ -r "$4" ] || exit 1; { printf 'DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public; GRANT ALL ON SCHEMA public TO PUBLIC;\n'; cat "$4"; } | psql -1 -v ON_ERROR_STOP=1 -h "$1" -U "$2" -d "$3"`,
			"--",
			serviceSlug, user, db, dumpPath,
		}

	case "mysql":
		dumpPath := path.Join(backupRoot, "dump.sql")
		image = "mysql:8.0"
		env = map[string]string{
			"MYSQL_PWD": envOrDefault(envVars, "MYSQL_ROOT_PASSWORD", ""),
		}
		command = []string{
			`mysql -h "$1" -u root < "$2"`,
			"--",
			serviceSlug, dumpPath,
		}

	case "mongo":
		dumpPath := path.Join(backupRoot, "dump.archive")
		image = "mongo:7"
		command = []string{
			`mongorestore --host "$1" --archive="$2" --drop`,
			"--",
			serviceSlug, dumpPath,
		}
		if user, toolsEnv := mongoAuth(envVars); user != "" {
			env = toolsEnv
			command = []string{
				writeMongoConfig + ` && mongorestore --host "$1" ` + mongoAuthFlags + `"$3" --archive="$2" --drop`,
				"--",
				serviceSlug, dumpPath, user,
			}
		}

	default:
		return fmt.Errorf("unsupported database type: %s", dbType)
	}

	log.Printf("Running database restore for %s (%s)", serviceSlug, dbType)

	projectNetwork := fmt.Sprintf("clank-project-%s", cmd.GetProjectSlug())
	helperName := uniqueHelperName(fmt.Sprintf("clank-restore-db-%s", shortID(cmd.GetBackupId(), 8)))

	helperID, err := e.runHelper(ctx, docker.RunOpts{
		Image:      image,
		Name:       helperName,
		Env:        env,
		Entrypoint: []string{"sh", "-c"},
		Command:    command,
		Network:    projectNetwork,
		Volumes: []docker.VolumeMount{
			{Name: backupVolumeName, MountPath: "/backups", ReadOnly: true},
		},
	})
	if err != nil {
		return fmt.Errorf("starting database restore helper: %w", err)
	}
	defer e.removeHelper(ctx, helperID)

	exitCode, err := e.docker.WaitContainer(ctx, helperID)
	if err != nil {
		return fmt.Errorf("waiting for database restore: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("database restore helper exited with code %d", exitCode)
	}
	return nil
}

// restoreVolumeScript replaces the contents of /target with a volume archive.
// $1 is the archive named after the volume, $2 the backup directory, $3 the
// volume's position, and the rest the archives of all volumes being restored.
//
// Older backups named their archives by position only. They are accepted if none
// of the named archives exist and the number of volumes still matches.
//
// The archive is unpacked into a staging directory first, so a corrupt archive
// or a full disk leaves the current contents untouched. The staging directory is
// on the same volume, which makes the final moves plain renames.
const restoreVolumeScript = `set -e
archive="$1"; dir="$2"; index="$3"; shift 3
found=0
for a in "$@"; do if [ -f "$a" ]; then found=$((found + 1)); fi; done
if [ "$found" -eq 0 ]; then
  legacy=0
  while [ -f "$dir/volume_$legacy.tar.gz" ]; do legacy=$((legacy + 1)); done
  if [ "$legacy" -ne "$#" ]; then
    echo "backup holds $legacy volume(s) but the service has $#" >&2; exit 1
  fi
  archive="$dir/volume_$index.tar.gz"
elif [ "$found" -ne "$#" ]; then
  echo "backup has archives for only $found of $# volumes" >&2; exit 1
fi
stage=/target/.clank-restore
rm -rf -- "$stage"
mkdir -- "$stage"
tar -xzf "$archive" -C "$stage" || { rm -rf -- "$stage"; exit 1; }
rm -rf -- "$stage/.clank-restore"
find /target -mindepth 1 -maxdepth 1 ! -name .clank-restore -exec rm -rf -- {} +
find "$stage" -mindepth 1 -maxdepth 1 -exec mv -- {} /target/ \;
chown "$(stat -c %u:%g "$stage")" /target
chmod "$(stat -c %a "$stage")" /target
rmdir -- "$stage"`

// pauseVolumeUsers stops the running containers that mount any of the volumes,
// so they neither see nor modify half-restored data. The returned function
// starts them again and works even if ctx has expired by then.
func (e *Executor) pauseVolumeUsers(ctx context.Context, volumes []*clankv1.VolumeMount) (func() error, error) {
	var stopped []string
	resume := func() error {
		startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), helperCleanupTimeout)
		defer cancel()
		var errs []error
		for _, id := range stopped {
			if err := e.docker.StartContainer(startCtx, id); err != nil {
				errs = append(errs, fmt.Errorf("restarting container %s: %w", shortID(id, 12), err))
			}
		}
		return errors.Join(errs...)
	}
	for _, vm := range volumes {
		ids, err := e.docker.RunningContainersUsingVolume(ctx, vm.GetName())
		if err != nil {
			return nil, errors.Join(err, resume())
		}
		for _, id := range ids {
			if slices.Contains(stopped, id) {
				continue
			}
			// Recorded first: a stop that fails may still take effect.
			stopped = append(stopped, id)
			if err := e.docker.StopContainer(ctx, id); err != nil {
				return nil, errors.Join(fmt.Errorf("stopping container %s: %w", shortID(id, 12), err), resume())
			}
		}
	}
	return resume, nil
}

// validateRestoreVolumesScript verifies that the backup contains archives for
// all requested volumes (either named or legacy positional archives) without
// modifying any target volume or database.
const validateRestoreVolumesScript = `set -e
dir="$1"; shift
found=0
for a in "$@"; do if [ -f "$a" ]; then found=$((found + 1)); fi; done
if [ "$found" -eq 0 ]; then
  legacy=0
  while [ -f "$dir/volume_$legacy.tar.gz" ]; do legacy=$((legacy + 1)); done
  if [ "$legacy" -ne "$#" ]; then
    echo "backup holds $legacy volume(s) but the service has $#" >&2; exit 1
  fi
elif [ "$found" -ne "$#" ]; then
  echo "backup has archives for only $found of $# volumes" >&2; exit 1
fi`

// validateRestoreVolumes checks volume names and archive presence before
// mutating the database in a restore:all operation.
func (e *Executor) validateRestoreVolumes(ctx context.Context, cmd *clankv1.BackupCommand, backupDir string) error {
	volumeMounts := cmd.GetVolumeMounts()
	if len(volumeMounts) == 0 {
		return nil
	}

	backupRoot := path.Join("/backups", backupDir)
	archives := make([]string, 0, len(volumeMounts))
	for _, vm := range volumeMounts {
		if err := validateBackupSegment("volume_name", vm.GetName()); err != nil {
			return err
		}
		archives = append(archives, path.Join(backupRoot, volumeArchiveName(vm.GetName())))
	}

	helperName := uniqueHelperName(fmt.Sprintf("clank-restore-volcheck-%s", shortID(cmd.GetBackupId(), 8)))
	helperID, err := e.runAlpineHelper(ctx, docker.RunOpts{
		Name:       helperName,
		Entrypoint: []string{"sh", "-c"},
		Command:    append([]string{validateRestoreVolumesScript, "--", backupRoot}, archives...),
		Volumes: []docker.VolumeMount{
			{Name: backupVolumeName, MountPath: "/backups", ReadOnly: true},
		},
	})
	if err != nil {
		return fmt.Errorf("starting volume restore preflight helper: %w", err)
	}
	defer e.removeHelper(ctx, helperID)

	exitCode, err := e.docker.WaitContainer(ctx, helperID)
	if err != nil {
		return fmt.Errorf("waiting for volume restore preflight helper: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("volume archives missing or mismatched (exit code %d)", exitCode)
	}
	return nil
}

// restoreVolumes replaces the contents of each volume with its backed-up archive.
// Containers using the volumes are stopped for the duration.
func (e *Executor) restoreVolumes(ctx context.Context, cmd *clankv1.BackupCommand, backupDir string) (err error) {
	volumeMounts := cmd.GetVolumeMounts()
	if len(volumeMounts) == 0 {
		return nil
	}

	backupRoot := path.Join("/backups", backupDir)
	log.Printf("Running volume restore for %s (%d volumes)", cmd.GetServiceSlug(), len(volumeMounts))

	archives := make([]string, 0, len(volumeMounts))
	for _, vm := range volumeMounts {
		if err := validateBackupSegment("volume_name", vm.GetName()); err != nil {
			return err
		}
		archives = append(archives, path.Join(backupRoot, volumeArchiveName(vm.GetName())))
	}

	resume, err := e.pauseVolumeUsers(ctx, volumeMounts)
	if err != nil {
		return fmt.Errorf("stopping the service for the restore: %w", err)
	}
	defer func() { err = errors.Join(err, resume()) }()

	for i, vm := range volumeMounts {
		volName := vm.GetName()
		helperName := uniqueHelperName(fmt.Sprintf("clank-restore-vol-%s-%d", shortID(cmd.GetBackupId(), 8), i))

		helperID, err := e.runAlpineHelper(ctx, docker.RunOpts{
			Name:       helperName,
			Entrypoint: []string{"sh", "-c"},
			Command: append([]string{
				restoreVolumeScript, "--", archives[i], backupRoot, strconv.Itoa(i),
			}, archives...),
			Volumes: []docker.VolumeMount{
				{Name: volName, MountPath: "/target", ReadOnly: false},
				{Name: backupVolumeName, MountPath: "/backups", ReadOnly: true},
			},
		})
		if err != nil {
			return fmt.Errorf("starting volume restore helper for %s: %w", volName, err)
		}

		exitCode, waitErr := e.docker.WaitContainer(ctx, helperID)
		e.removeHelper(ctx, helperID)
		if waitErr != nil {
			return fmt.Errorf("waiting for volume restore of %s: %w", volName, waitErr)
		}
		if exitCode != 0 {
			return fmt.Errorf("volume restore helper for %s exited with code %d", volName, exitCode)
		}
	}

	return nil
}
