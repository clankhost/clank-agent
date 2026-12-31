package cmd

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/clankhost/clank-agent/internal/agent"
	"github.com/clankhost/clank-agent/internal/docker"
	"github.com/spf13/cobra"
)

var uninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Remove the Clank agent from this server",
	Long:  "Stops the agent service, removes binaries, config, and optionally managed containers.",
	RunE:  runUninstall,
}

var (
	uninstallForce          bool
	uninstallKeepContainers bool
)

const (
	serviceName = "clank-agent"
	serviceFile = "/etc/systemd/system/clank-agent.service"
	installDir  = "/opt/clank"
	symlinkPath = "/usr/local/bin/clank-agent"
)

func runUninstall(cmd *cobra.Command, args []string) error {
	if runtime.GOOS == "linux" && os.Getuid() != 0 {
		return fmt.Errorf("uninstall must be run as root (use sudo)")
	}

	configDir := resolveUninstallConfigDir(cfgFile)

	// Show what will be removed
	fmt.Println("This will remove the Clank agent from this server:")
	fmt.Println()

	switch runtime.GOOS {
	case "linux":
		fmt.Printf("  • Stop and remove systemd service (%s)\n", serviceName)
	case "darwin":
		fmt.Printf("  • Stop and remove launchd service (%s)\n", launchdLabel)
	}
	fmt.Printf("  • Remove binary (%s)\n", installDir)
	fmt.Printf("  • Remove symlink (%s)\n", symlinkPath)
	fmt.Printf("  • Remove config and certificates (%s)\n", configDir)

	if !uninstallKeepContainers {
		count := countManagedContainers()
		if count > 0 {
			fmt.Printf("  • Stop and remove %d managed container(s)\n", count)
		}
	}

	fmt.Println()

	if !uninstallForce {
		fmt.Print("Continue? [y/N] ")
		reader := bufio.NewReader(os.Stdin)
		answer, _ := reader.ReadString('\n')
		answer = strings.TrimSpace(strings.ToLower(answer))
		if answer != "y" && answer != "yes" {
			fmt.Println("Aborted.")
			return nil
		}
		fmt.Println()
	}

	// 1. Stop and remove managed containers
	if !uninstallKeepContainers {
		removeAllManagedContainers()
	}

	// 2. Stop and remove background service
	switch runtime.GOOS {
	case "linux":
		removeSystemdService()
	case "darwin":
		if err := uninstallLaunchd(); err != nil {
			fmt.Printf("  ⚠ Could not remove launchd service %s: %v\n", launchdLabel, err)
		} else {
			fmt.Printf("  ✓ Removed launchd service %s\n", launchdLabel)
		}
	}

	// With the agent stopped, nothing else removes its certificate helper.
	if mgr, err := docker.NewManager(); err == nil {
		if err := mgr.EndTraefikNudge(context.Background()); err != nil {
			fmt.Printf("  ⚠ Could not remove the certificate helper container: %v\n", err)
		}
	}

	// 3. Remove binary and install directory
	if err := os.RemoveAll(installDir); err != nil {
		fmt.Printf("  ⚠ Could not remove %s: %v\n", installDir, err)
	} else {
		fmt.Printf("  ✓ Removed %s\n", installDir)
	}

	// 4. Remove symlink
	if err := os.Remove(symlinkPath); err != nil && !os.IsNotExist(err) {
		fmt.Printf("  ⚠ Could not remove %s: %v\n", symlinkPath, err)
	} else if !os.IsNotExist(err) {
		fmt.Printf("  ✓ Removed %s\n", symlinkPath)
	}

	// 5. Remove known agent files from config directory (never wipe unrelated files)
	if err := removeAgentConfigDir(configDir); err != nil {
		fmt.Printf("  ⚠ Could not remove %s: %v\n", configDir, err)
	} else {
		fmt.Printf("  ✓ Removed %s\n", configDir)
	}

	fmt.Println()
	fmt.Println("Clank agent has been removed.")
	fmt.Println("You can also delete this server from the Clank dashboard.")
	return nil
}

func removeSystemdService() {
	// Stop
	_ = exec.Command("systemctl", "stop", serviceName).Run()
	fmt.Printf("  ✓ Stopped %s\n", serviceName)

	// Disable
	_ = exec.Command("systemctl", "disable", serviceName).Run()

	// Remove unit file
	if err := os.Remove(serviceFile); err != nil && !os.IsNotExist(err) {
		fmt.Printf("  ⚠ Could not remove %s: %v\n", serviceFile, err)
	} else {
		fmt.Printf("  ✓ Removed %s\n", serviceFile)
	}

	// Reload
	_ = exec.Command("systemctl", "daemon-reload").Run()
}

func removeAllManagedContainers() {
	mgr, err := docker.NewManager()
	if err != nil {
		return
	}
	containers, err := mgr.ListManagedContainers(context.Background())
	if err != nil || len(containers) == 0 {
		return
	}

	for _, c := range containers {
		name := c.Name
		if name == "" {
			name = c.ContainerID[:min(12, len(c.ContainerID))]
		}
		if err := mgr.StopAndRemove(context.Background(), c.ContainerID); err != nil {
			fmt.Printf("  ⚠ Could not remove container %s: %v\n", name, err)
		} else {
			fmt.Printf("  ✓ Removed container %s\n", name)
		}
	}
}

func resolveUninstallConfigDir(cfgFlag string) string {
	if cfgFlag == "" {
		return agent.DefaultConfigDir()
	}
	if info, err := os.Stat(cfgFlag); err == nil && !info.IsDir() {
		return filepath.Dir(cfgFlag)
	}
	return cfgFlag
}

// removeAgentConfigDir removes only known Clank agent config and certificate
// artifacts after verifying that configDir actually holds a Clank agent config.
// The directory itself is removed only if it becomes empty, so passing a shared
// directory such as /etc never deletes unrelated files.
func removeAgentConfigDir(configDir string) error {
	info, err := os.Stat(configDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", configDir)
	}

	cfgPath := filepath.Join(configDir, "config.yaml")
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		return fmt.Errorf("%s does not contain config.yaml; refusing to remove", configDir)
	} else if err != nil {
		return err
	}

	knownFiles := []string{
		"config.yaml",
		"client.crt",
		"client.key",
		"ca.crt",
		"current-credentials",
		"rotation.csr",
	}
	for _, name := range knownFiles {
		if err := os.Remove(filepath.Join(configDir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}

	// Remove agent-managed credential bundle subdirectories
	for _, sub := range []string{"credential-bundles", "certs"} {
		subPath := filepath.Join(configDir, sub)
		if err := os.RemoveAll(subPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}

	// Remove the directory itself only if it is now empty
	if err := os.Remove(configDir); err != nil && !os.IsNotExist(err) {
		// Non-empty directory (shared dir like /etc): leave it intact
		return nil
	}
	return nil
}

func init() {
	uninstallCmd.Flags().BoolVarP(&uninstallForce, "force", "f", false, "skip confirmation prompt")
	uninstallCmd.Flags().BoolVar(&uninstallKeepContainers, "keep-containers", false, "don't remove managed containers")
	rootCmd.AddCommand(uninstallCmd)
}
