package provider

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/siderolabs/image-factory/pkg/schematic"
	"github.com/siderolabs/omni/client/pkg/imagefactory"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/talos/pkg/machinery/imager/quirks"
	talosmeta "github.com/siderolabs/talos/pkg/machinery/meta"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v4"

	"github.com/siderolabs/omni-infra-provider-aws/internal/pkg/provider/resources"
)

// Options configures provider-wide behavior. Machine classes can override BootMode.
type Options struct {
	// BootMode is the default boot mode (ami or ipxe).
	BootMode string
	// IPXEAMIAmd64 and IPXEAMIArm64 are the iPXE AMIs per arch. iPXE mode needs one for each arch it boots.
	IPXEAMIAmd64 string
	IPXEAMIArm64 string
	// IPXEIMDSHTTPTokens is the IMDS HttpTokens setting for iPXE instances (optional or required).
	IPXEIMDSHTTPTokens string
	// IPXEIMDSHopLimit is the IMDS HttpPutResponseHopLimit for iPXE instances (1 to 64).
	IPXEIMDSHopLimit int64
	// IPXERootVolumeSize is the default root volume size in GiB for iPXE instances.
	IPXERootVolumeSize int64
	// IPXEDownloadTokenTTL is how long the PXE media URL must keep working on a factory that
	// authenticates downloads with a token. It has to outlive the boot retries and any reboot before
	// Omni installs Talos: until then every boot fetches the media again with the same URL. Installed
	// nodes boot from disk, so an expired token doesn't affect them.
	IPXEDownloadTokenTTL time.Duration
	// IPXETimeServers are the time servers iPXE instances get as metal platform network config.
	// Empty sets none.
	IPXETimeServers []string
}

// Validate checks the options.
func (o Options) Validate() error {
	if err := ValidateBootMode(o.BootMode); err != nil {
		return err
	}

	// Classes may override the boot mode, so only one arch is required here; ipxeAMI checks the rest per class.
	if o.BootMode == BootModeIPXE && o.IPXEAMIAmd64 == "" && o.IPXEAMIArm64 == "" {
		return errors.New("iPXE boot mode requires --ipxe-ami-amd64 or --ipxe-ami-arm64")
	}

	switch types.HttpTokensState(o.IPXEIMDSHTTPTokens) {
	case types.HttpTokensStateOptional, types.HttpTokensStateRequired:
	default:
		return fmt.Errorf("invalid IMDS http tokens %q (must be optional or required)", o.IPXEIMDSHTTPTokens)
	}

	if o.IPXEIMDSHopLimit < 1 || o.IPXEIMDSHopLimit > 64 {
		return fmt.Errorf("IMDS hop limit must be between 1 and 64, got %d", o.IPXEIMDSHopLimit)
	}

	if o.IPXERootVolumeSize < MinIPXERootVolumeSize || o.IPXERootVolumeSize > MaxRootVolumeSize {
		return fmt.Errorf("iPXE root volume size must be between %d and %d GiB", MinIPXERootVolumeSize, MaxRootVolumeSize)
	}

	// Checked in any boot mode, since classes can switch to iPXE. Zero would take Omni's default of 2h.
	if o.IPXEDownloadTokenTTL <= 0 {
		return fmt.Errorf("iPXE download token TTL must be positive, got %s", o.IPXEDownloadTokenTTL)
	}

	for i, server := range o.IPXETimeServers {
		if server == "" || strings.ContainsAny(server, " \t\r\n\v\f") {
			return fmt.Errorf("iPXE time server %d is empty or contains whitespace: %q", i+1, server)
		}
	}

	return nil
}

type Provisioner struct {
	ec2Client *ec2.Client
	region    string
	opts      Options
}

func NewProvisioner(ec2Client *ec2.Client, region string, opts Options) *Provisioner {
	return &Provisioner{
		ec2Client: ec2Client,
		region:    region,
		opts:      opts,
	}
}

// ipxeAMI returns the iPXE AMI configured for the arch.
func (p *Provisioner) ipxeAMI(arch string) (string, error) {
	amiID := p.opts.IPXEAMIAmd64
	if arch == "arm64" {
		amiID = p.opts.IPXEAMIArm64
	}

	if amiID == "" {
		return "", fmt.Errorf("no iPXE AMI configured for %s, set --ipxe-ami-%s", arch, arch)
	}

	return amiID, nil
}

// ipxeSchematicOptions returns the schematic options for the machine request's PXE media.
//
// The user data is the iPXE script, so the PXE media itself has to carry this machine request's join
// config. From Talos 1.12 on it goes in as embedded machine configuration, the way Omni 1.13+ builds
// its own media and install images; Omni swaps it for the machine's own join config when it installs.
// Older Talos gets the connection args as kernel args instead, where they also have to survive the
// install: the installer takes the kernel cmdline from the schematic (UKI).
// Either way the join token is in the schematic, so every machine gets its own schematic and the token
// is stored in whichever image factory Omni uses. The schematic refuses to embed encoded tokens itself,
// hence WithoutConnectionParams.
//
// Talos boots as metal, so the schematic adds what the aws platform would; both survive the install.
// The aws platform's kernel args: console=ttyS0 (next to tty1) keeps the EC2 serial console,
// net.ifnames=0 names interfaces eth0 as on the aws platform, and nvme_core.io_timeout is the NVMe
// timeout AWS recommends for EBS. The time servers go in META as the metal platform's network config.
func ipxeSchematicOptions(pctx provision.Context[*resources.Machine], timeServers []string) ([]provision.SchematicOption, error) {
	opts := []provision.SchematicOption{provision.WithoutConnectionParams()}

	if len(timeServers) > 0 {
		value, err := timeServersMetaValue(timeServers)
		if err != nil {
			return nil, err
		}

		// Replaces a machine request META value with the same key, since the request's can't be read to merge.
		opts = append(opts, provision.WithMetaValues(schematic.MetaValue{Key: talosmeta.MetalNetworkPlatformConfig, Value: value}))
	}

	if quirks.New(pctx.GetTalosVersion()).SupportsEmbeddedConfig() {
		return append(opts,
			provision.WithExtraKernelArgs(awsKernelArgs...),
			provision.WithEmbeddedMachineConfig(pctx.ConnectionParams.JoinConfig),
		), nil
	}

	kernelArgs := append(slices.Clone(awsKernelArgs), pctx.ConnectionParams.KernelArgs...)

	return append(opts, provision.WithExtraKernelArgs(kernelArgs...)), nil
}

// awsKernelArgs are the kernel args the aws platform adds, in its order.
var awsKernelArgs = []string{"console=tty1", "console=ttyS0", "net.ifnames=0", "nvme_core.io_timeout=4294967295"}

// timeServersMetaValue renders the metal platform network config which sets the time servers.
// The metal platform applies it at the platform config layer, so machine config time servers still win.
func timeServersMetaValue(servers []string) (string, error) {
	type timeServerSpec struct {
		TimeServers []string `yaml:"timeServers,flow"`
	}

	out, err := yaml.Marshal(struct {
		TimeServers []timeServerSpec `yaml:"timeServers"`
	}{[]timeServerSpec{{servers}}})
	if err != nil {
		return "", fmt.Errorf("failed to render time servers META: %w", err)
	}

	return string(out), nil
}

// ipxeUserData asks Omni for the machine request's PXE media and renders the iPXE script which chains it.
//
// Omni uploads the schematic to the image factory it is configured with and returns the URL of the
// factory's iPXE script, with a download token if the factory authenticates downloads. The URL is a
// secret, so it is only written into the user data: it's never logged or stored in the Machine resource.
func (p *Provisioner) ipxeUserData(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine], arch string) (string, error) {
	schematicOpts, err := ipxeSchematicOptions(pctx, p.opts.IPXETimeServers)
	if err != nil {
		return "", err
	}

	media, err := pctx.EnsureInstallationMedia(ctx, logger, provision.MediaSpec{
		MediaSpec: imagefactory.MediaSpec{
			Kind:         imagefactory.InstallationMediaKindPXE,
			Platform:     "metal",
			Architecture: arch,
		},
		// iPXE fetches the script, and the script fetches the kernel and initramfs, so headers can't be sent.
		StandaloneURL:    true,
		DownloadTokenTTL: p.opts.IPXEDownloadTokenTTL,
	}, schematicOpts...)
	if err != nil {
		return "", fmt.Errorf("failed to get iPXE installation media: %w", err)
	}

	if len(media.Headers) > 0 {
		return "", errors.New("installation media requires request headers, which iPXE user data can't send")
	}

	// An Omni without the installation media API makes the client build the URL itself, putting a basic-auth
	// factory's long-lived credentials in it. Never write those into user data.
	if u, parseErr := url.Parse(media.URL); parseErr != nil || u.User != nil {
		return "", errors.New("installation media URL carries factory credentials or is invalid; upgrade Omni so it issues download tokens")
	}

	fields := []zap.Field{zap.String("schematic", media.SchematicID), zap.String("host", media.ImageFactoryHost)}
	if !media.ExpiresAt.IsZero() {
		fields = append(fields, zap.Time("expires-at", media.ExpiresAt))
	}

	logger.Info("resolved iPXE installation media", fields...)

	return RenderIPXEScript(media.URL)
}

// configureIPXE sets the iPXE user data, IMDS options and root volume on the RunInstances input.
func (p *Provisioner) configureIPXE(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine], data Data, input *ec2.RunInstancesInput) error {
	arch, err := normalizeArch(data.Arch)
	if err != nil {
		return err
	}

	image, err := describeImage(ctx, p.ec2Client, aws.ToString(input.ImageId))
	if err != nil {
		return fmt.Errorf("failed to describe iPXE AMI: %w", err)
	}

	if image.Architecture != ec2Architecture(arch) {
		return fmt.Errorf("iPXE AMI %s has architecture %s, machine class requests %s", aws.ToString(input.ImageId), image.Architecture, arch)
	}

	volumeSize := data.VolumeSize
	if volumeSize <= 0 {
		volumeSize = p.opts.IPXERootVolumeSize
	}

	if volumeSize < MinIPXERootVolumeSize || volumeSize > MaxRootVolumeSize {
		return fmt.Errorf("volume_size must be between %d and %d GiB in iPXE mode", MinIPXERootVolumeSize, MaxRootVolumeSize)
	}

	userData, err := p.ipxeUserData(ctx, logger, pctx, arch)
	if err != nil {
		return err
	}

	input.UserData = aws.String(base64.StdEncoding.EncodeToString([]byte(userData)))
	input.MetadataOptions = &types.InstanceMetadataOptionsRequest{
		HttpEndpoint:            types.InstanceMetadataEndpointStateEnabled,
		HttpTokens:              types.HttpTokensState(p.opts.IPXEIMDSHTTPTokens),
		HttpPutResponseHopLimit: aws.Int32(int32(p.opts.IPXEIMDSHopLimit)),
	}
	// Omni installs Talos onto this volume, overwriting the iPXE image.
	input.BlockDeviceMappings = []types.BlockDeviceMapping{
		{
			DeviceName: image.RootDeviceName,
			Ebs: &types.EbsBlockDevice{
				VolumeSize:          aws.Int32(int32(volumeSize)),
				VolumeType:          types.VolumeTypeGp3,
				DeleteOnTermination: aws.Bool(true),
			},
		},
	}

	return nil
}

func (p *Provisioner) ProvisionSteps() []provision.Step[*resources.Machine] {
	return []provision.Step[*resources.Machine]{
		provision.NewStep("lookupAMI", func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
			var data Data
			if err := pctx.UnmarshalProviderData(&data); err != nil {
				return err
			}

			bootMode, err := ResolveBootMode(data.BootMode, p.opts.BootMode)
			if err != nil {
				return err
			}

			arch := data.Arch
			if arch == "" {
				arch = "amd64"
			}

			version := pctx.GetTalosVersion()
			if version == "" {
				return fmt.Errorf("talos version is not set in machine request")
			}

			if bootMode == BootModeIPXE {
				if arch, err = normalizeArch(arch); err != nil {
					return err
				}

				amiID, err := p.ipxeAMI(arch)
				if err != nil {
					return err
				}

				// The media is resolved in runInstance, right before launch: resolving it here too would mint
				// a second download token, and a failure there still happens before any instance exists.
				pctx.State.TypedSpec().Value.AmiId = amiID
				pctx.State.TypedSpec().Value.Region = p.region
				logger.Info("looked up iPXE AMI", zap.String("ami", amiID), zap.String("version", version))
				return nil
			}

			amiID, err := LookupAMI(ctx, p.region, arch, version)
			if err != nil {
				return err
			}

			pctx.State.TypedSpec().Value.AmiId = amiID
			pctx.State.TypedSpec().Value.Region = p.region
			logger.Info("looked up AMI", zap.String("ami", amiID), zap.String("version", version))
			return nil
		}),
		provision.NewStep("runInstance", func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
			var data Data
			if err := pctx.UnmarshalProviderData(&data); err != nil {
				return err
			}

			bootMode, err := ResolveBootMode(data.BootMode, p.opts.BootMode)
			if err != nil {
				return err
			}

			spec := pctx.State.TypedSpec().Value

			// Get request ID for subnet selection
			requestID := pctx.GetRequestID()

			// Get subnet ID (supports both single and multiple subnets)
			// Uses hash of requestID for deterministic distribution across AZs
			subnetID := data.GetSubnetID(requestID)

			// Validate that security groups are provided when using a subnet
			if subnetID != "" && len(data.SecurityGroupIDs) == 0 {
				return fmt.Errorf("security_group_ids must be specified when subnet_id or subnet_ids is provided")
			}

			input := &ec2.RunInstancesInput{
				ImageId:      aws.String(spec.AmiId),
				InstanceType: types.InstanceType(data.InstanceType),
				MinCount:     aws.Int32(1),
				MaxCount:     aws.Int32(1),
				UserData:     aws.String(base64.StdEncoding.EncodeToString([]byte(pctx.ConnectionParams.JoinConfig))),
				TagSpecifications: []types.TagSpecification{
					{
						ResourceType: types.ResourceTypeInstance,
						Tags: []types.Tag{
							{
								Key:   aws.String("omni-request-id"),
								Value: aws.String(pctx.GetRequestID()),
							},
							{
								Key:   aws.String("Name"),
								Value: aws.String(fmt.Sprintf("omni-%s", pctx.GetRequestID())),
							},
						},
					},
				},
			}

			if subnetID != "" {
				input.SubnetId = aws.String(subnetID)
				logger.Info("selected subnet", zap.String("subnet-id", subnetID))
			}
			if len(data.SecurityGroupIDs) > 0 {
				input.SecurityGroupIds = data.SecurityGroupIDs
			}

			switch bootMode {
			case BootModeIPXE:
				if err := p.configureIPXE(ctx, logger, pctx, data, input); err != nil {
					return err
				}
			default:
				if data.VolumeSize > MaxRootVolumeSize {
					return fmt.Errorf("volume_size must be at most %d GiB", MaxRootVolumeSize)
				}

				if data.VolumeSize > 0 {
					image, err := describeImage(ctx, p.ec2Client, spec.AmiId)
					if err != nil {
						return fmt.Errorf("failed to describe AMI: %w", err)
					}

					input.BlockDeviceMappings = []types.BlockDeviceMapping{
						{
							DeviceName: image.RootDeviceName,
							Ebs: &types.EbsBlockDevice{
								VolumeSize: aws.Int32(int32(data.VolumeSize)),
							},
						},
					}
				}
			}

			// IAM instance profile — required for VPC-CNI to hit ECR, EBS CSI
			// to provision volumes, CCM to tag resources, etc. Defaults to
			// AWS's documented convention ("AmazonEKSNodeRole") if the
			// machine class doesn't override it. The role itself must exist
			// in the target account with the standard EKS policies attached.
			iamProfileName := data.IamInstanceProfileName
			if data.IamInstanceProfileArn == "" && iamProfileName == "" {
				iamProfileName = DefaultIamInstanceProfileName
			}
			if data.IamInstanceProfileArn != "" {
				input.IamInstanceProfile = &types.IamInstanceProfileSpecification{
					Arn: aws.String(data.IamInstanceProfileArn),
				}
			} else if iamProfileName != "" {
				input.IamInstanceProfile = &types.IamInstanceProfileSpecification{
					Name: aws.String(iamProfileName),
				}
			}

			out, err := p.ec2Client.RunInstances(ctx, input)
			if err != nil {
				return err
			}

			if len(out.Instances) == 0 {
				return fmt.Errorf("no instances created")
			}

			instanceID := *out.Instances[0].InstanceId
			pctx.State.TypedSpec().Value.InstanceId = instanceID
			pctx.SetMachineInfraID(instanceID)

			logger.Info("instance created", zap.String("instance-id", instanceID))
			return nil
		}),
		provision.NewStep("waitRunning", func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
			spec := pctx.State.TypedSpec().Value
			out, err := p.ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
				InstanceIds: []string{spec.InstanceId},
			})
			if err != nil {
				return err
			}

			if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
				return fmt.Errorf("instance %s not found", spec.InstanceId)
			}

			instance := out.Reservations[0].Instances[0]
			if instance.State.Name == types.InstanceStateNameRunning {
				return nil
			}

			if instance.State.Name == types.InstanceStateNameTerminated || instance.State.Name == types.InstanceStateNameShuttingDown {
				return fmt.Errorf("instance %s is in state %s", spec.InstanceId, instance.State.Name)
			}

			return provision.NewRetryInterval(time.Second * 10)
		}),
	}
}

func (p *Provisioner) Deprovision(ctx context.Context, logger *zap.Logger, machine *resources.Machine, machineRequest *infra.MachineRequest) error {
	instanceID := machine.TypedSpec().Value.InstanceId
	if instanceID == "" {
		logger.Warn("instance id is empty, skipping termination")
		return nil
	}

	_, err := p.ec2Client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
		InstanceIds: []string{instanceID},
	})
	if err != nil {
		// If the instance no longer exists it was already terminated — treat as success.
		var apiErr interface{ ErrorCode() string }
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidInstanceID.NotFound" {
			logger.Info("instance already terminated", zap.String("instance-id", instanceID))
			return nil
		}

		return err
	}

	logger.Info("instance termination triggered", zap.String("instance-id", instanceID))
	return nil
}
