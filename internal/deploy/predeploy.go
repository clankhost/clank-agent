package deploy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"

	"github.com/clankhost/clank-agent/internal/docker"
)

const (
	// defaultPreDeployTimeout applies when the control plane sends no limit.
	defaultPreDeployTimeout = 5 * time.Minute
	// preDeployLogGrace is how long to wait for the last output of a finished command.
	preDeployLogGrace = 5 * time.Second
)

// alreadyDeployed reports whether containers holds one this deployment started
// earlier (containerName, or its replicas). Its pre-deploy command has then
// succeeded and must not run again.
func alreadyDeployed(containers []docker.ContainerRef, containerName string) bool {
	for _, c := range containers {
		if c.Name == containerName || strings.HasPrefix(c.Name, containerName+"-r") {
			return true
		}
	}
	return false
}

// runPreDeploy runs opts.PreDeployCommand to completion in a one-off container
// of the new image. run supplies what it shares with the service container:
// environment, network, volumes and limits. An error must end the deploy before
// any running container is touched.
func (d *Deployer) runPreDeploy(ctx context.Context, opts DeployOpts, name string, run docker.RunOpts) error {
	timeout := opts.PreDeployTimeout
	if timeout <= 0 {
		timeout = defaultPreDeployTimeout
	}
	logLine := func(line string) {
		if opts.OnLog != nil {
			opts.OnLog(line)
		}
	}

	// An agent that stopped mid-command leaves its container behind. Two copies
	// of a migration must not run side by side.
	leftover, _, err := d.docker.FindContainerByName(ctx, name)
	if err != nil {
		return fmt.Errorf("checking for an earlier pre-deploy container: %w", err)
	}
	if leftover != "" {
		log.Printf("Removing pre-deploy container %s left by an earlier attempt", name)
		if err := d.docker.StopAndRemove(ctx, leftover); err != nil {
			return fmt.Errorf("removing an earlier pre-deploy container: %w", err)
		}
	}

	run.Name = name
	run.Entrypoint = []string{""} // run the command itself, not the image's ENTRYPOINT
	run.Command = []string{"/bin/sh", "-c", opts.PreDeployCommand}
	run.RestartPolicy = container.RestartPolicyDisabled

	log.Printf("Running pre-deploy command for deployment %s", opts.DeploymentID)
	logLine("[pre-deploy] Running: " + opts.PreDeployCommand)

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	id, err := d.docker.RunContainer(runCtx, run)
	if err != nil {
		return fmt.Errorf("starting pre-deploy command: %w", err)
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cleanupCancel()
		if err := d.docker.StopAndRemove(cleanupCtx, id); err != nil {
			log.Printf("Warning: failed to remove pre-deploy container %s: %v", name, err)
		}
	}()

	logCtx, stopLogs := context.WithCancel(runCtx)
	defer stopLogs()
	logsDone := make(chan struct{})
	go func() {
		defer close(logsDone)
		if err := d.docker.FollowOutput(logCtx, id, logLine); err != nil && logCtx.Err() == nil {
			log.Printf("Warning: reading pre-deploy output failed: %v", err)
		}
	}()

	exitCode, waitErr := d.docker.WaitContainer(runCtx, id)
	if waitErr != nil {
		stopLogs() // the container may still be running
	}
	select {
	case <-logsDone:
	case <-time.After(preDeployLogGrace):
		stopLogs()
		<-logsDone
	}

	switch {
	case waitErr != nil && ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(runCtx.Err(), context.DeadlineExceeded) && waitErr != nil:
		return fmt.Errorf("pre-deploy command timed out after %s", timeout)
	case waitErr != nil:
		return fmt.Errorf("waiting for pre-deploy command: %w", waitErr)
	case exitCode != 0:
		return fmt.Errorf("pre-deploy command failed with exit code %d", exitCode)
	}
	logLine("[pre-deploy] Completed successfully")
	return nil
}
