package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/siderolabs/image-factory/pkg/schematic"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/imagefactory"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	talosmeta "github.com/siderolabs/talos/pkg/machinery/meta"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"go.yaml.in/yaml/v4"

	"github.com/siderolabs/omni-infra-provider-aws/internal/pkg/provider/resources"
)

const (
	testSchematic = "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"
	// testMediaURL has a query with '&', which must reach iPXE verbatim.
	testMediaURL = "https://pxe.factory.siderolabs.com/pxe/" + testSchematic + "/v1.13.10/metal-amd64?token=secret-token&x=1"
)

// testTimeServersMeta is the META value for DefaultIPXETimeServers.
const testTimeServersMeta = `timeServers:
    - timeServers: [169.254.169.123]
`

var testConnArgs = []string{
	"siderolink.api=https://omni.example.com:8090/?jointoken=abc&grpc_tunnel=true",
	"talos.events.sink=[fdae:41e4:649b:9303::1]:8090",
	"talos.logging.kernel=tcp://[fdae:41e4:649b:9303::1]:8092",
}

const testJoinConfig = `apiVersion: v1alpha1
kind: SideroLinkConfig
apiUrl: https://omni.example.com:8090/?jointoken=abc
`

const testScript = `#!ipxe
set attempt:int8 0
:retry
inc attempt
iseq ${attempt} 20 && goto fail ||
imgfree
chain --autofree ` + testMediaURL + ` || goto wait
:wait
echo Talos boot attempt ${attempt} failed, retrying
sleep 15
goto retry
:fail
reboot
`

func TestRenderIPXEScript(t *testing.T) {
	// The template without the URL, so this URL length makes the script exactly maxUserDataSize bytes.
	maxURLLen := maxUserDataSize - (len(testScript) - len(testMediaURL))

	tests := []struct {
		name    string
		url     string
		want    string
		wantErr string
	}{
		{"query kept verbatim", testMediaURL, testScript, ""},
		{"at size limit", "https://f/" + strings.Repeat("a", maxURLLen-len("https://f/")), "", ""},
		{"empty", "", "", "empty"},
		{"space", "https://f/a b", "", "whitespace"},
		{"tab", "https://f/a\tb", "", "whitespace"},
		{"newline", "https://f/a\nreboot", "", "whitespace"},
		{"leading hash", "#https://f/a", "", "starts with '#'"},
		{"semicolon", ";", "", "iPXE operator"},
		{"or", "||", "", "iPXE operator"},
		{"and", "&&", "", "iPXE operator"},
		{"setting expansion", "https://f/${net0/mac}", "", "setting expansion"},
		{"over size limit", "https://f/" + strings.Repeat("a", maxURLLen+1-len("https://f/")), "", "exceeds EC2 limit"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RenderIPXEScript(tt.url)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Expected error containing %q, got %v", tt.wantErr, err)
				}
				if tt.url != "" && len(tt.url) > 2 && strings.Contains(err.Error(), tt.url) {
					t.Errorf("Error must not contain the URL: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if tt.want != "" && got != tt.want {
				t.Errorf("Rendered script mismatch\ngot:\n%s\nwant:\n%s", got, tt.want)
			}
			if !strings.Contains(got, "chain --autofree "+tt.url+" || goto wait\n") {
				t.Errorf("Expected the URL to be chained verbatim")
			}
		})
	}
}

// newTestContext returns a provision context for a machine request whose media resolver is resolve.
func newTestContext(t *testing.T, resolve provision.InstallationMediaResolver) provision.Context[*resources.Machine] {
	t.Helper()

	return newTestContextVersion(t, "v1.13.10", resolve)
}

// newTestContextVersion is newTestContext for a machine request of the given Talos version.
func newTestContextVersion(t *testing.T, talosVersion string, resolve provision.InstallationMediaResolver) provision.Context[*resources.Machine] {
	t.Helper()

	request := infra.NewMachineRequest("request-1")
	request.TypedSpec().Value.TalosVersion = talosVersion
	request.TypedSpec().Value.KernelArgs = []string{"net.ifnames=0"}
	request.TypedSpec().Value.MetaValues = []*specs.MetaValue{
		{Key: talosmeta.MetalNetworkPlatformConfig, Value: "class"},
		{Key: talosmeta.UserReserved1, Value: "user"},
	}

	return provision.NewContext(
		request,
		infra.NewMachineRequestStatus("request-1"),
		resources.NewMachine("ns", "request-1"),
		// CustomDataEncoded makes the schematic refuse connection params, as WithEncodeRequestIDsIntoTokens does.
		provision.ConnectionParams{KernelArgs: testConnArgs, JoinConfig: testJoinConfig, CustomDataEncoded: true},
		nil,
		resolve,
	)
}

func TestIPXEUserData(t *testing.T) {
	var (
		gotVersion   string
		gotSchematic schematic.Schematic
		gotSpec      provision.MediaSpec
	)

	media := imagefactory.InstallationMedia{
		URL:              testMediaURL,
		SchematicID:      testSchematic,
		ImageFactoryHost: "pxe.factory.siderolabs.com",
		ExpiresAt:        time.Now().Add(36 * time.Hour),
	}

	pctx := newTestContext(t, func(_ context.Context, talosVersion string, s schematic.Schematic, spec provision.MediaSpec) (imagefactory.InstallationMedia, error) {
		gotVersion, gotSchematic, gotSpec = talosVersion, s, spec

		return media, nil
	})

	core, logs := observer.New(zap.DebugLevel)
	p := &Provisioner{opts: Options{IPXEDownloadTokenTTL: 36 * time.Hour, IPXETimeServers: []string{DefaultIPXETimeServers}}}

	got, err := p.ipxeUserData(context.Background(), zap.New(core), pctx, "arm64")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if got != testScript {
		t.Errorf("Rendered script mismatch\ngot:\n%s\nwant:\n%s", got, testScript)
	}

	if gotVersion != "v1.13.10" {
		t.Errorf("Expected Talos version v1.13.10, got %q", gotVersion)
	}

	// Talos 1.12+ gets the join config embedded, so no connection args on the cmdline.
	wantArgs := []string{"net.ifnames=0", "console=tty1", "console=ttyS0", "net.ifnames=0", "nvme_core.io_timeout=4294967295"}
	if !slices.Equal(gotSchematic.Customization.ExtraKernelArgs, wantArgs) {
		t.Errorf("Expected kernel args %v, got %v", wantArgs, gotSchematic.Customization.ExtraKernelArgs)
	}

	// The time servers replace the machine request's network config; its other META values are kept.
	wantMeta := []schematic.MetaValue{
		{Key: talosmeta.MetalNetworkPlatformConfig, Value: testTimeServersMeta},
		{Key: talosmeta.UserReserved1, Value: "user"},
	}
	if !slices.Equal(gotSchematic.Customization.Meta, wantMeta) {
		t.Errorf("Expected META %v, got %v", wantMeta, gotSchematic.Customization.Meta)
	}
	if gotSchematic.Customization.EmbeddedMachineConfiguration != testJoinConfig {
		t.Errorf("Expected the join config embedded, got %q", gotSchematic.Customization.EmbeddedMachineConfiguration)
	}

	wantSpec := provision.MediaSpec{
		MediaSpec: imagefactory.MediaSpec{
			Kind:         imagefactory.InstallationMediaKindPXE,
			Platform:     "metal",
			Architecture: "arm64",
		},
		StandaloneURL:    true,
		DownloadTokenTTL: 36 * time.Hour,
	}
	if gotSpec != wantSpec {
		t.Errorf("Expected spec %+v, got %+v", wantSpec, gotSpec)
	}

	for _, entry := range logs.All() {
		if strings.Contains(fmt.Sprint(entry.Message, entry.ContextMap()), "secret-token") {
			t.Errorf("Log entry %q leaks the download token", entry.Message)
		}
	}
	if logs.FilterField(zap.String("schematic", testSchematic)).Len() != 1 {
		t.Errorf("Expected the schematic ID to be logged")
	}

	media.Headers = http.Header{"Authorization": []string{"Bearer x"}}
	if _, err = p.ipxeUserData(context.Background(), zap.NewNop(), pctx, "arm64"); err == nil || !strings.Contains(err.Error(), "headers") {
		t.Errorf("Expected headers error, got %v", err)
	}

	media.Headers = nil
	media.URL = "https://user:factory-password@pxe.factory.example/pxe/x/v1.13.10/metal-arm64"
	if _, err = p.ipxeUserData(context.Background(), zap.NewNop(), pctx, "arm64"); err == nil || strings.Contains(err.Error(), "factory-password") {
		t.Errorf("Expected credentials error without the password, got %v", err)
	}

	media.URL = "https://f/a b"
	if _, err = p.ipxeUserData(context.Background(), zap.NewNop(), pctx, "arm64"); err == nil {
		t.Errorf("Expected invalid URL error")
	}

	failing := newTestContext(t, func(context.Context, string, schematic.Schematic, provision.MediaSpec) (imagefactory.InstallationMedia, error) {
		return imagefactory.InstallationMedia{}, errors.New("factory unavailable")
	})
	if _, err = p.ipxeUserData(context.Background(), zap.NewNop(), failing, "amd64"); err == nil || !strings.Contains(err.Error(), "factory unavailable") {
		t.Errorf("Expected resolver error, got %v", err)
	}
}

func TestResolveBootMode(t *testing.T) {
	tests := []struct {
		name            string
		classMode       string
		providerDefault string
		want            string
		wantErr         bool
	}{
		{"defaults to ami", "", "", BootModeAMI, false},
		{"provider default ami", "", BootModeAMI, BootModeAMI, false},
		{"provider default ipxe", "", BootModeIPXE, BootModeIPXE, false},
		{"class overrides provider", BootModeIPXE, BootModeAMI, BootModeIPXE, false},
		{"class ami overrides provider ipxe", BootModeAMI, BootModeIPXE, BootModeAMI, false},
		{"invalid class mode", "pxe", BootModeAMI, "", true},
		{"invalid provider mode", "", "IPXE", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveBootMode(tt.classMode, tt.providerDefault)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Expected error %v, got %v", tt.wantErr, err)
			}
			if got != tt.want {
				t.Errorf("Expected %q, got %q", tt.want, got)
			}
		})
	}
}

func TestOptionsValidate(t *testing.T) {
	valid := Options{
		BootMode:             BootModeAMI,
		IPXEIMDSHTTPTokens:   "optional",
		IPXEIMDSHopLimit:     DefaultIPXEIMDSHopLimit,
		IPXERootVolumeSize:   20,
		IPXEDownloadTokenTTL: DefaultIPXEDownloadTokenTTL,
	}

	if err := valid.Validate(); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(o *Options)
	}{
		{"bad boot mode", func(o *Options) { o.BootMode = "pxe" }},
		{"bad http tokens", func(o *Options) { o.IPXEIMDSHTTPTokens = "disabled" }},
		{"zero hop limit", func(o *Options) { o.IPXEIMDSHopLimit = 0 }},
		{"large hop limit", func(o *Options) { o.IPXEIMDSHopLimit = 65 }},
		{"zero token TTL", func(o *Options) { o.IPXEDownloadTokenTTL = 0 }},
		{"negative token TTL", func(o *Options) { o.IPXEDownloadTokenTTL = -time.Hour }},
		{"small root volume", func(o *Options) { o.IPXERootVolumeSize = 5 }},
		{"large root volume", func(o *Options) { o.IPXERootVolumeSize = 4294967302 }},
		{"iPXE without AMIs", func(o *Options) { o.BootMode = BootModeIPXE }},
		{"empty time server", func(o *Options) { o.IPXETimeServers = []string{"a", "", "b"} }},
		{"time server with whitespace", func(o *Options) { o.IPXETimeServers = []string{"a b"} }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := valid
			tt.mutate(&o)
			if err := o.Validate(); err == nil {
				t.Errorf("Expected error")
			}
		})
	}

	timeServers := valid
	timeServers.IPXETimeServers = []string{DefaultIPXETimeServers, "time.example.com"}
	if err := timeServers.Validate(); err != nil {
		t.Errorf("Unexpected time servers error: %v", err)
	}

	ipxe := valid
	ipxe.BootMode = BootModeIPXE
	ipxe.IPXEAMIArm64 = "ami-arm"
	if err := ipxe.Validate(); err != nil {
		t.Errorf("Expected one iPXE AMI to be enough, got %v", err)
	}
}

func TestIPXEAMI(t *testing.T) {
	p := &Provisioner{opts: Options{IPXEAMIAmd64: "ami-amd"}}

	if got, err := p.ipxeAMI("amd64"); err != nil || got != "ami-amd" {
		t.Errorf("Expected ami-amd, got %q, %v", got, err)
	}

	if _, err := p.ipxeAMI("arm64"); err == nil || !strings.Contains(err.Error(), "--ipxe-ami-arm64") {
		t.Errorf("Expected error naming --ipxe-ami-arm64, got %v", err)
	}
}

type fakeDescribeImages struct {
	input  *ec2.DescribeImagesInput
	err    error
	images []types.Image
}

func (f *fakeDescribeImages) DescribeImages(_ context.Context, params *ec2.DescribeImagesInput, _ ...func(*ec2.Options)) (*ec2.DescribeImagesOutput, error) {
	f.input = params
	if f.err != nil {
		return nil, f.err
	}
	return &ec2.DescribeImagesOutput{Images: f.images}, nil
}

// apiError is an EC2 API error with the given code.
type apiError string

func (e apiError) Error() string     { return string(e) }
func (e apiError) ErrorCode() string { return string(e) }

func TestDescribeImage(t *testing.T) {
	tests := []struct {
		name string
		fake *fakeDescribeImages
	}{
		{"no images", &fakeDescribeImages{}},
		{"deregistered", &fakeDescribeImages{images: []types.Image{{ImageId: aws.String("ami-1"), RootDeviceName: aws.String("/dev/sda1"), State: types.ImageStateDeregistered}}}},
		{"no root device", &fakeDescribeImages{images: []types.Image{{ImageId: aws.String("ami-1"), State: types.ImageStateAvailable}}}},
		{"API error", &fakeDescribeImages{err: apiError("InvalidAMIID.NotFound")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := describeImage(context.Background(), tt.fake, "ami-1"); err == nil {
				t.Errorf("Expected error")
			}
		})
	}

	fake := &fakeDescribeImages{images: []types.Image{{ImageId: aws.String("ami-1"), RootDeviceName: aws.String("/dev/xvda"), State: types.ImageStateAvailable}}}
	image, err := describeImage(context.Background(), fake, "ami-1")
	if err != nil || aws.ToString(image.RootDeviceName) != "/dev/xvda" {
		t.Errorf("Expected image with root device /dev/xvda, got %v, %v", image, err)
	}
	if len(fake.input.ImageIds) != 1 || fake.input.ImageIds[0] != "ami-1" {
		t.Errorf("Unexpected image IDs %v", fake.input.ImageIds)
	}
}

func TestIPXESchematicLegacyTalos(t *testing.T) {
	var gotSchematic schematic.Schematic

	pctx := newTestContextVersion(t, "v1.11.6", func(_ context.Context, _ string, s schematic.Schematic, _ provision.MediaSpec) (imagefactory.InstallationMedia, error) {
		gotSchematic = s

		return imagefactory.InstallationMedia{URL: testMediaURL}, nil
	})

	p := &Provisioner{opts: Options{IPXEDownloadTokenTTL: time.Hour, IPXETimeServers: []string{DefaultIPXETimeServers}}}
	if _, err := p.ipxeUserData(context.Background(), zap.NewNop(), pctx, "amd64"); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// No embedded config before Talos 1.12: machine request args, the aws platform args, then the connection args.
	wantArgs := append([]string{"net.ifnames=0", "console=tty1", "console=ttyS0", "net.ifnames=0", "nvme_core.io_timeout=4294967295"}, testConnArgs...)
	if !slices.Equal(gotSchematic.Customization.ExtraKernelArgs, wantArgs) {
		t.Errorf("Expected kernel args %v, got %v", wantArgs, gotSchematic.Customization.ExtraKernelArgs)
	}
	if gotSchematic.Customization.EmbeddedMachineConfiguration != "" {
		t.Errorf("Expected no embedded config, got %q", gotSchematic.Customization.EmbeddedMachineConfiguration)
	}

	wantMeta := []schematic.MetaValue{
		{Key: talosmeta.MetalNetworkPlatformConfig, Value: testTimeServersMeta},
		{Key: talosmeta.UserReserved1, Value: "user"},
	}
	if !slices.Equal(gotSchematic.Customization.Meta, wantMeta) {
		t.Errorf("Expected META %v, got %v", wantMeta, gotSchematic.Customization.Meta)
	}
}

func TestIPXESchematicNoTimeServers(t *testing.T) {
	var gotSchematic schematic.Schematic

	pctx := newTestContext(t, func(_ context.Context, _ string, s schematic.Schematic, _ provision.MediaSpec) (imagefactory.InstallationMedia, error) {
		gotSchematic = s

		return imagefactory.InstallationMedia{URL: testMediaURL}, nil
	})

	p := &Provisioner{opts: Options{IPXEDownloadTokenTTL: time.Hour}}
	if _, err := p.ipxeUserData(context.Background(), zap.NewNop(), pctx, "amd64"); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// Without time servers the provider sets no META, so the machine request's is kept as is.
	wantMeta := []schematic.MetaValue{
		{Key: talosmeta.MetalNetworkPlatformConfig, Value: "class"},
		{Key: talosmeta.UserReserved1, Value: "user"},
	}
	if !slices.Equal(gotSchematic.Customization.Meta, wantMeta) {
		t.Errorf("Expected META %v, got %v", wantMeta, gotSchematic.Customization.Meta)
	}
}

func TestTimeServersMetaValue(t *testing.T) {
	got, err := timeServersMetaValue([]string{DefaultIPXETimeServers})
	if err != nil || got != testTimeServersMeta {
		t.Errorf("Expected %q, got %q, %v", testTimeServersMeta, got, err)
	}

	// Servers which YAML would misread unquoted must round-trip.
	servers := []string{"time.example.com", "# comment", "a: b", "[x]", "'q\"", "123"}

	got, err = timeServersMetaValue(servers)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	var decoded struct {
		TimeServers []struct {
			TimeServers []string `yaml:"timeServers"`
		} `yaml:"timeServers"`
	}
	if err = yaml.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("Failed to decode %q: %v", got, err)
	}
	if len(decoded.TimeServers) != 1 || !slices.Equal(decoded.TimeServers[0].TimeServers, servers) {
		t.Errorf("Expected servers %q, got %+v from %q", servers, decoded, got)
	}
}
