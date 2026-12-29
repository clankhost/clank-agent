package cmd

import (
	"fmt"
	"os"

	"github.com/clankhost/clank-agent/internal/agent"
	"github.com/clankhost/clank-agent/internal/certs"
	"github.com/clankhost/clank-agent/internal/grpcclient"
	"github.com/clankhost/clank-agent/internal/sysinfo"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/grpclog"
)

var enrollCmd = &cobra.Command{
	Use:   "enroll",
	Short: "Enroll this server with the Clank control plane",
	RunE:  runEnroll,
}

var (
	enrollToken         string
	enrollServer        string
	enrollCAFingerprint string
	enrollMode          string
	enrollInsecure      bool
)

// checkEnrollTrust decides whether a direct-mode enrollment may proceed.
// Without a CA fingerprint the enrollment TLS handshake cannot verify the
// control plane, so an on-path attacker could capture the enrollment token
// and hand the agent its own CA. That is refused unless the operator
// explicitly opts in with --insecure.
func checkEnrollTrust(isTunnel bool, caFingerprint string, insecure bool) error {
	if isTunnel || caFingerprint != "" {
		return nil
	}
	if !insecure {
		return fmt.Errorf("--ca-fingerprint is required for direct-mode enrollment " +
			"(copy the CA fingerprint shown in the Clank UI); pass --insecure to enroll " +
			"WITHOUT verifying the control plane's certificate")
	}
	return nil
}

func runEnroll(cmd *cobra.Command, args []string) error {
	token := enrollToken
	if token == "" {
		token = os.Getenv("CLANK_ENROLL_TOKEN")
	}
	if token == "" {
		return fmt.Errorf("--token (or CLANK_ENROLL_TOKEN) is required")
	}
	if enrollServer == "" {
		return fmt.Errorf("--server is required")
	}

	isTunnel := enrollMode == "tunnel"

	if err := checkEnrollTrust(isTunnel, enrollCAFingerprint, enrollInsecure); err != nil {
		return err
	}
	if !isTunnel && enrollCAFingerprint == "" {
		fmt.Fprintln(os.Stderr, "WARNING: --insecure: the control plane's certificate will NOT be verified")
		fmt.Fprintln(os.Stderr, "during enrollment. A man-in-the-middle could capture the enrollment token")
		fmt.Fprintln(os.Stderr, "and take control of this agent. Use --ca-fingerprint for production.")
		fmt.Fprintln(os.Stderr)
	}

	// Determine config/cert directory
	configDir := agent.DefaultConfigDir()
	if cfgFile != "" {
		configDir = cfgFile
	}

	// Enable verbose gRPC logging for direct-mode debugging
	if !isTunnel && os.Getenv("GRPC_DEBUG") == "1" {
		grpclog.SetLoggerV2(grpclog.NewLoggerV2WithVerbosity(os.Stderr, os.Stderr, os.Stderr, 99))
	}

	if isTunnel {
		fmt.Printf("Enrolling via tunnel with %s...\n", enrollServer)
	} else {
		fmt.Printf("Enrolling with %s...\n", enrollServer)
	}

	// Collect system information
	info := sysinfo.Collect()
	info.AgentVersion = Version

	// Tunnel mode: REST over HTTPS (Cloudflare gRPC proxy drops HTTP/2 trailers)
	// Direct mode: gRPC over mTLS
	var resp *grpcclient.EnrollResponse
	var err error
	if isTunnel {
		resp, err = grpcclient.EnrollTunnel(enrollServer, token, info)
	} else {
		resp, err = grpcclient.Enroll(enrollServer, token, enrollCAFingerprint, info)
	}
	if err != nil {
		return fmt.Errorf("enrollment failed: %w", err)
	}

	// Save certificates (useful for both modes — direct mode needs them,
	// tunnel mode stores them as backup)
	store := certs.NewStore(configDir)
	if err := store.Save(resp.ClientCert, resp.ClientKey, resp.CaCert); err != nil {
		return fmt.Errorf("saving certificates: %w", err)
	}

	// Determine auth mode and endpoint for the agent config
	authMode := "mtls"
	authToken := ""
	grpcEndpoint := resp.GrpcEndpoint
	if isTunnel {
		authMode = "token"
		authToken = resp.AuthToken
		if resp.TunnelEndpoint != "" {
			grpcEndpoint = resp.TunnelEndpoint
		}
	}

	cfg := &agent.Config{
		ServerID:              resp.ServerId,
		GRPCEndpoint:          grpcEndpoint,
		CertDir:               configDir,
		AuthMode:              authMode,
		AuthToken:             authToken,
		RenewalToken:          resp.RenewalToken,
		RenewalEndpoint:       resp.RenewalEndpoint,
		CredentialExpiresUnix: resp.CredentialExpiresUnix,
		AuthGeneration:        resp.AuthGeneration,
		RenewalStatus:         "healthy",
		RegistryURL:           resp.RegistryUrl,
		RegistryUsername:      resp.RegistryUsername,
		RegistryPassword:      resp.RegistryPassword,
	}
	keepLocalSettings(cfg, configDir)
	if err := agent.SaveConfig(configDir, cfg); err != nil {
		return fmt.Errorf("saving config: %w", err)
	}

	fmt.Printf("Enrolled successfully! Server ID: %s\n", resp.ServerId)
	fmt.Printf("Auth mode: %s\n", authMode)
	fmt.Printf("Config saved to %s\n", configDir)
	fmt.Println("")
	fmt.Println("The agent is running as a systemd service.")
	fmt.Println("Restart it to pick up the new config:")
	fmt.Println("  sudo systemctl restart clank-agent")
	fmt.Println("")
	fmt.Println("To watch logs:")
	fmt.Println("  journalctl -u clank-agent -f")
	return nil
}

// keepLocalSettings carries over what the control plane does not send again when
// the same server is enrolled a second time.
func keepLocalSettings(cfg *agent.Config, configDir string) {
	old, err := agent.LoadConfig(configDir)
	if err != nil || old == nil || old.ServerID != cfg.ServerID {
		return
	}
	cfg.TunnelToken = old.TunnelToken
	cfg.TunnelID = old.TunnelID
	cfg.MaxConcurrentBuilds = old.MaxConcurrentBuilds
}

func init() {
	enrollCmd.Flags().StringVar(&enrollToken, "token", "", "enrollment token (required; falls back to CLANK_ENROLL_TOKEN env var)")
	enrollCmd.Flags().StringVar(&enrollServer, "server", "", "gRPC endpoint host:port (required)")
	enrollCmd.Flags().StringVar(&enrollCAFingerprint, "ca-fingerprint", "",
		"SHA-256 fingerprint of the control plane CA cert (format: sha256:<hex>)")
	enrollCmd.Flags().BoolVar(&enrollInsecure, "insecure", false,
		"direct mode only: enroll without a CA fingerprint, skipping server certificate verification (NOT recommended)")
	enrollCmd.Flags().StringVar(&enrollMode, "mode", "direct",
		"connection mode: 'direct' for mTLS or 'tunnel' for Cloudflare Tunnel (JWT auth)")
	rootCmd.AddCommand(enrollCmd)
}
