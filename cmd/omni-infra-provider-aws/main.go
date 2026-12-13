package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/siderolabs/omni/client/pkg/client"
	"github.com/siderolabs/omni/client/pkg/infra"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/siderolabs/omni-infra-provider-aws/internal/pkg/provider"
	"github.com/siderolabs/omni-infra-provider-aws/internal/pkg/provider/meta"
)

//go:embed data/schema.json
var schema string

//go:embed data/icon.svg
var icon []byte

var rootCmd = &cobra.Command{
	Use:          "provider",
	Short:        "AWS Omni infrastructure provider",
	Long:         `Connects to Omni as an infra provider and manages EC2 instances`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		loggerConfig := zap.NewProductionConfig()
		logger, err := loggerConfig.Build(zap.AddStacktrace(zapcore.ErrorLevel))
		if err != nil {
			return fmt.Errorf("failed to create logger: %w", err)
		}

		// Check environment variable at runtime if flag is not set
		if cfg.omniAPIEndpoint == "" {
			cfg.omniAPIEndpoint = os.Getenv("OMNI_ENDPOINT")
		}

		if cfg.omniAPIEndpoint == "" {
			return fmt.Errorf("omni-api-endpoint is not set (provide via --omni-api-endpoint flag or OMNI_ENDPOINT env var)")
		}

		ctx := cmd.Context()

		// Check environment variables at runtime if flags are not set
		if cfg.awsProfile == "" {
			cfg.awsProfile = os.Getenv("AWS_PROFILE")
		}
		if cfg.awsRegion == "" {
			cfg.awsRegion = os.Getenv("AWS_REGION")
		}

		var opts []func(*config.LoadOptions) error
		if cfg.awsProfile != "" {
			opts = append(opts, config.WithSharedConfigProfile(cfg.awsProfile))
		}

		awsCfg, err := config.LoadDefaultConfig(ctx, opts...)
		if err != nil {
			return fmt.Errorf("failed to load AWS config: %w", err)
		}

		if cfg.awsRegion != "" {
			awsCfg.Region = cfg.awsRegion
		}

		if awsCfg.Region == "" {
			return fmt.Errorf("AWS region is not set (provide via --aws-region flag or AWS_REGION env var)")
		}

		// Parsed here rather than as the flag default so that a malformed value fails startup.
		if !cmd.Flags().Changed("ipxe-root-volume-size") {
			if cfg.ipxeRootVolumeSize, err = envInt64OrDefault("IPXE_ROOT_VOLUME_SIZE", cfg.ipxeRootVolumeSize); err != nil {
				return err
			}
		}

		if !cmd.Flags().Changed("ipxe-imds-hop-limit") {
			if cfg.ipxeIMDSHopLimit, err = envInt64OrDefault("IPXE_IMDS_HOP_LIMIT", cfg.ipxeIMDSHopLimit); err != nil {
				return err
			}
		}

		if !cmd.Flags().Changed("ipxe-download-token-ttl") {
			if cfg.ipxeDownloadTokenTTL, err = envDurationOrDefault("IPXE_DOWNLOAD_TOKEN_TTL", cfg.ipxeDownloadTokenTTL); err != nil {
				return err
			}
		}

		providerOpts := provider.Options{
			BootMode:             cfg.bootMode,
			IPXEAMIAmd64:         cfg.ipxeAMIAmd64,
			IPXEAMIArm64:         cfg.ipxeAMIArm64,
			IPXEIMDSHTTPTokens:   cfg.ipxeIMDSHTTPTokens,
			IPXEIMDSHopLimit:     cfg.ipxeIMDSHopLimit,
			IPXERootVolumeSize:  cfg.ipxeRootVolumeSize,
			IPXEDownloadTokenTTL: cfg.ipxeDownloadTokenTTL,
			IPXETimeServers:      splitList(cfg.ipxeTimeServers),
		}

		if err = providerOpts.Validate(); err != nil {
			return err
		}

		ec2Client := ec2.NewFromConfig(awsCfg)
		provisioner := provider.NewProvisioner(ec2Client, awsCfg.Region, providerOpts)

		ip, err := infra.NewProvider(meta.ProviderID, provisioner, infra.ProviderConfig{
			Name:        cfg.providerName,
			Description: cfg.providerDescription,
			Icon:        base64.RawStdEncoding.EncodeToString(icon),
			Schema:      schema,
		})
		if err != nil {
			return fmt.Errorf("failed to create infra provider: %w", err)
		}

		logger.Info("starting infra provider", zap.String("region", awsCfg.Region), zap.String("boot-mode", cfg.bootMode))

		clientOptions := []client.Option{
			client.WithInsecureSkipTLSVerify(cfg.insecureSkipVerify),
		}

		// Check environment variable at runtime if flag is not set
		if cfg.serviceAccountKey == "" {
			cfg.serviceAccountKey = os.Getenv("OMNI_SERVICE_ACCOUNT_KEY")
		}

		if cfg.serviceAccountKey != "" {
			clientOptions = append(clientOptions, client.WithServiceAccount(cfg.serviceAccountKey))
		} else if cfg.serviceAccountFile != "" {
			key, err := os.ReadFile(cfg.serviceAccountFile)
			if err != nil {
				return fmt.Errorf("failed to read service account file: %w", err)
			}
			clientOptions = append(clientOptions, client.WithServiceAccount(string(key)))
		} else {
			// Try to fetch from IMDS UserData
			imdsClient := imds.NewFromConfig(awsCfg)
			out, err := imdsClient.GetUserData(ctx, &imds.GetUserDataInput{})
			if err == nil {
				defer out.Content.Close()
				content, err := io.ReadAll(out.Content)
				if err == nil && len(content) > 0 {
					clientOptions = append(clientOptions, client.WithServiceAccount(string(content)))
					logger.Info("using service account from IMDS userdata")
				}
			}
		}

		return ip.Run(ctx, logger, infra.WithOmniEndpoint(cfg.omniAPIEndpoint), infra.WithClientOptions(
			clientOptions...,
		), infra.WithEncodeRequestIDsIntoTokens())
	},
}

var cfg struct {
	omniAPIEndpoint      string
	serviceAccountKey    string
	serviceAccountFile   string
	providerName         string
	providerDescription  string
	awsRegion            string
	awsProfile           string
	insecureSkipVerify   bool
	bootMode             string
	ipxeAMIAmd64         string
	ipxeAMIArm64         string
	ipxeIMDSHTTPTokens   string
	ipxeIMDSHopLimit     int64
	ipxeRootVolumeSize   int64
	ipxeDownloadTokenTTL time.Duration
	ipxeTimeServers      string
}

func main() {
	if err := app(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func app() error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
	defer cancel()

	return rootCmd.ExecuteContext(ctx)
}

func init() {
	rootCmd.Flags().StringVar(&cfg.omniAPIEndpoint, "omni-api-endpoint", os.Getenv("OMNI_ENDPOINT"),
		"Omni API endpoint (defaults to OMNI_ENDPOINT env var)")
	rootCmd.Flags().StringVar(&meta.ProviderID, "id", meta.ProviderID, "the id of the infra provider")
	rootCmd.Flags().StringVar(&cfg.serviceAccountKey, "omni-service-account-key", os.Getenv("OMNI_SERVICE_ACCOUNT_KEY"),
		"Omni service account key (defaults to OMNI_SERVICE_ACCOUNT_KEY env var)")
	rootCmd.Flags().StringVar(&cfg.serviceAccountFile, "omni-service-account-file", "", "Path to Omni service account key file")
	rootCmd.Flags().StringVar(&cfg.providerName, "provider-name", "AWS", "provider name as it appears in Omni")
	rootCmd.Flags().StringVar(&cfg.providerDescription, "provider-description", "AWS infrastructure provider", "Provider description as it appears in Omni")
	rootCmd.Flags().StringVar(&cfg.awsRegion, "aws-region", os.Getenv("AWS_REGION"),
		"AWS region (defaults to AWS_REGION env var)")
	rootCmd.Flags().StringVar(&cfg.awsProfile, "aws-profile", os.Getenv("AWS_PROFILE"),
		"AWS profile (defaults to AWS_PROFILE env var)")
	rootCmd.Flags().BoolVar(&cfg.insecureSkipVerify, "insecure-skip-verify", false, "ignores untrusted certs on Omni side")
	rootCmd.Flags().StringVar(&cfg.bootMode, "boot-mode", envOrDefault("BOOT_MODE", provider.BootModeAMI),
		"default boot mode, ami or ipxe; machine classes can override with boot_mode (defaults to BOOT_MODE env var)")
	rootCmd.Flags().StringVar(&cfg.ipxeAMIAmd64, "ipxe-ami-amd64", os.Getenv("IPXE_AMI_AMD64"),
		"iPXE AMI ID for amd64, required to boot amd64 in iPXE mode (defaults to IPXE_AMI_AMD64 env var)")
	rootCmd.Flags().StringVar(&cfg.ipxeAMIArm64, "ipxe-ami-arm64", os.Getenv("IPXE_AMI_ARM64"),
		"iPXE AMI ID for arm64, required to boot arm64 in iPXE mode (defaults to IPXE_AMI_ARM64 env var)")
	rootCmd.Flags().StringVar(&cfg.ipxeIMDSHTTPTokens, "ipxe-imds-http-tokens", envOrDefault("IPXE_IMDS_HTTP_TOKENS", "optional"),
		"IMDS HttpTokens for iPXE instances, optional or required (defaults to IPXE_IMDS_HTTP_TOKENS env var)")
	rootCmd.Flags().Int64Var(&cfg.ipxeIMDSHopLimit, "ipxe-imds-hop-limit", provider.DefaultIPXEIMDSHopLimit,
		"IMDS hop limit for iPXE instances, 1 to 64 (defaults to IPXE_IMDS_HOP_LIMIT env var)")
	rootCmd.Flags().Int64Var(&cfg.ipxeRootVolumeSize, "ipxe-root-volume-size", 20,
		"default root volume size in GiB for iPXE instances (defaults to IPXE_ROOT_VOLUME_SIZE env var)")
	rootCmd.Flags().DurationVar(&cfg.ipxeDownloadTokenTTL, "ipxe-download-token-ttl", provider.DefaultIPXEDownloadTokenTTL,
		"lifetime of the iPXE media download token on factories that authenticate downloads (defaults to IPXE_DOWNLOAD_TOKEN_TTL env var)")
	rootCmd.Flags().StringVar(&cfg.ipxeTimeServers, "ipxe-time-servers", envSetOrDefault("IPXE_TIME_SERVERS", provider.DefaultIPXETimeServers),
		"comma-separated time servers for iPXE instances, empty for none (defaults to IPXE_TIME_SERVERS env var)")
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return def
}

// envSetOrDefault is envOrDefault, except that an env var set to an empty value is returned as is.
func envSetOrDefault(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}

	return def
}

// splitList splits a comma-separated list, trimming spaces around the items. An empty list is nil;
// empty items are kept for validation to reject.
func splitList(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}

	items := strings.Split(s, ",")
	for i := range items {
		items[i] = strings.TrimSpace(items[i])
	}

	return items
}

// envInt64OrDefault returns def if the env var is unset, and an error if it is set but not an integer.
func envInt64OrDefault(key string, def int64) (int64, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}

	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: must be an integer", key, v)
	}

	return n, nil
}

// envDurationOrDefault returns def if the env var is unset, and an error if it is set but not a duration.
func envDurationOrDefault(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}

	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: must be a duration such as 4h", key, v)
	}

	return d, nil
}
