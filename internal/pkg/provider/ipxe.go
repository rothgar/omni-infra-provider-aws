package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"text/template"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

const (
	// BootModeAMI boots the stock Talos AMI with the Omni join config as user data.
	BootModeAMI = "ami"
	// BootModeIPXE boots an iPXE AMI that chainloads Talos (platform=metal) from the PXE media Omni resolves.
	BootModeIPXE = "ipxe"

	// MinIPXERootVolumeSize is the smallest root volume accepted in iPXE mode.
	// Omni only installs to disks larger than 5e9 bytes.
	MinIPXERootVolumeSize = 6
	// MaxRootVolumeSize is the largest EBS volume in GiB. It also keeps the size within int32.
	MaxRootVolumeSize = 65536

	// maxUserDataSize is the EC2 user data limit (before base64 encoding).
	maxUserDataSize = 16 * 1024
)

// DefaultIPXEDownloadTokenTTL is the default lifetime of the download token in the PXE media URL.
// It is longer than Omni's 2h PXE default, so boot retries and pre-install reboots keep working, but
// within the image factory's default ephemeral token maximum of 8h: a TTL above the factory's maximum
// makes every iPXE launch fail.
const DefaultIPXEDownloadTokenTTL = 4 * time.Hour

// DefaultIPXETimeServers is the Amazon Time Sync Service, which the aws platform would configure.
const DefaultIPXETimeServers = "169.254.169.123"

// DefaultIPXEIMDSHopLimit lets IMDSv2 token responses reach containers, as on Talos AMIs, so
// extensions such as the ECR credential provider can use the instance role.
const DefaultIPXEIMDSHopLimit = 2

// ResolveBootMode returns the effective boot mode: the machine class value if set, else the provider default.
func ResolveBootMode(classMode, providerDefault string) (string, error) {
	mode := classMode
	if mode == "" {
		mode = providerDefault
	}

	if mode == "" {
		mode = BootModeAMI
	}

	if err := ValidateBootMode(mode); err != nil {
		return "", err
	}

	return mode, nil
}

// ValidateBootMode checks that mode is a supported boot mode.
func ValidateBootMode(mode string) error {
	switch mode {
	case BootModeAMI, BootModeIPXE:
		return nil
	default:
		return fmt.Errorf("invalid boot mode %q (must be %q or %q)", mode, BootModeAMI, BootModeIPXE)
	}
}

// normalizeArch defaults an empty arch to amd64 and rejects unsupported values.
func normalizeArch(arch string) (string, error) {
	switch arch {
	case "":
		return "amd64", nil
	case "amd64", "arm64":
		return arch, nil
	default:
		return "", fmt.Errorf("unsupported arch %q (must be amd64 or arm64)", arch)
	}
}

// ec2Architecture maps a Talos arch to the EC2 image architecture.
func ec2Architecture(arch string) types.ArchitectureValues {
	if arch == "arm64" {
		return types.ArchitectureValuesArm64
	}

	return types.ArchitectureValuesX8664
}

// normalizeVersion returns the Talos version with a "v" prefix.
func normalizeVersion(version string) string {
	if !strings.HasPrefix(version, "v") {
		return "v" + version
	}

	return version
}

const ipxeTemplate = `#!ipxe
set attempt:int8 0
:retry
inc attempt
iseq ${attempt} 20 && goto fail ||
imgfree
chain --autofree {{ .URL }} || goto wait
:wait
echo Talos boot attempt ${attempt} failed, retrying
sleep 15
goto retry
:fail
reboot
`

var ipxeTmpl = template.Must(template.New("ipxe").Parse(ipxeTemplate))

// RenderIPXEScript renders the iPXE user data script which chains the PXE script of the installation media.
//
// The media URL is opaque and can carry a download token, so it is never part of an error.
// No dhcp line is needed: the iPXE AMI's embedded script already configured the network.
func RenderIPXEScript(mediaURL string) (string, error) {
	if err := validateIPXEURL(mediaURL); err != nil {
		return "", err
	}

	var buf bytes.Buffer
	if err := ipxeTmpl.Execute(&buf, struct{ URL string }{mediaURL}); err != nil {
		return "", err
	}

	if buf.Len() > maxUserDataSize {
		return "", fmt.Errorf("iPXE user data is %d bytes, exceeds EC2 limit of %d", buf.Len(), maxUserDataSize)
	}

	return buf.String(), nil
}

// validateIPXEURL rejects URLs which iPXE would not pass to chain as a single argument.
func validateIPXEURL(mediaURL string) error {
	switch {
	case mediaURL == "":
		return errors.New("installation media URL is empty")
	case strings.ContainsAny(mediaURL, " \t\r\n\v\f"):
		return errors.New("installation media URL contains whitespace")
	case strings.HasPrefix(mediaURL, "#"):
		return errors.New("installation media URL starts with '#'")
	case mediaURL == ";" || mediaURL == "||" || mediaURL == "&&":
		return errors.New("installation media URL is an iPXE operator")
	case strings.Contains(mediaURL, "${"):
		return errors.New("installation media URL contains an iPXE setting expansion")
	}

	return nil
}

// describeImagesAPI is the subset of the EC2 client used for image lookups.
type describeImagesAPI interface {
	DescribeImages(ctx context.Context, params *ec2.DescribeImagesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeImagesOutput, error)
}

// describeImage returns the image with the given ID.
func describeImage(ctx context.Context, client describeImagesAPI, imageID string) (types.Image, error) {
	out, err := client.DescribeImages(ctx, &ec2.DescribeImagesInput{
		ImageIds: []string{imageID},
	})
	if err != nil {
		return types.Image{}, err
	}

	// Recently deregistered images are still listed for a short time.
	if len(out.Images) == 0 || out.Images[0].State == types.ImageStateDeregistered {
		return types.Image{}, fmt.Errorf("image %s not found", imageID)
	}

	image := out.Images[0]
	if aws.ToString(image.RootDeviceName) == "" {
		return types.Image{}, fmt.Errorf("image %s has no root device name", imageID)
	}

	return image, nil
}
