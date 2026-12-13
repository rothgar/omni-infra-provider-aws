# Omni AWS Infrastructure Provider

:warning: This is not an official Siderolabs provider. Only run this if you liking being woken up at 2:00 AM. :warning:

An infrastructure provider for [Omni](https://www.siderolabs.com/platform/saas-for-kubernetes/) that provisions and manages Talos Linux machines on AWS EC2.

## Quick Start

### 1. Create VPC and subnets with IPv6 support

Create a VPC with IPv6 support and subnets across multiple availability zones:

```bash
# Create VPC with IPv4 CIDR
VPC_ID=$(aws ec2 create-vpc \
  --cidr-block 10.0.0.0/16 \
  --amazon-provided-ipv6-cidr-block \
  --tag-specifications 'ResourceType=vpc,Tags=[{Key=Name,Value=omni-vpc}]' \
  --query 'Vpc.VpcId' --output text)

aws ec2 modify-vpc-attribute --vpc-id $VPC_ID --enable-dns-support
aws ec2 modify-vpc-attribute --vpc-id $VPC_ID --enable-dns-hostnames

# Associate IPv6 CIDR block with VPC
IPV6_CIDR=$(aws ec2 describe-vpcs \
  --vpc-ids $VPC_ID \
  --query 'Vpcs[0].Ipv6CidrBlockAssociationSet[0].Ipv6CidrBlock' --output text)
```

Divide your IPV6_CIDR into 3 separate variables. Here is an example.

```bash
PREFIX=$(echo "$IPV6_CIDR" | cut -d':' -f1-3)
BASE_HEX=$(echo "$IPV6_CIDR" | cut -d':' -f4 | cut -d'/' -f1)
BASE_DEC=$((16#$BASE_HEX))

IPV6_SUBNET_A="${PREFIX}:$(printf "%x" $((BASE_DEC + 0)))::/64"
IPV6_SUBNET_B="${PREFIX}:$(printf "%x" $((BASE_DEC + 1)))::/64"
IPV6_SUBNET_C="${PREFIX}:$(printf "%x" $((BASE_DEC + 2)))::/64"
```

```bash
# Create Internet Gateway
IGW_ID=$(aws ec2 create-internet-gateway \
  --tag-specifications 'ResourceType=internet-gateway,Tags=[{Key=Name,Value=omni-igw}]' \
  --query 'InternetGateway.InternetGatewayId' --output text)

# Attach IGW to VPC
aws ec2 attach-internet-gateway \
  --vpc-id $VPC_ID \
  --internet-gateway-id $IGW_ID

# Create subnets in different AZs
SUBNET_1=$(aws ec2 create-subnet \
  --vpc-id $VPC_ID \
  --cidr-block 10.0.0.0/20 \
  --ipv6-cidr-block $IPV6_SUBNET_A \
  --availability-zone us-west-2a \
  --tag-specifications 'ResourceType=subnet,Tags=[{Key=Name,Value=omni-subnet-2a}]' \
  --query 'Subnet.SubnetId' --output text)

SUBNET_2=$(aws ec2 create-subnet \
  --vpc-id $VPC_ID \
  --cidr-block 10.0.16.0/20 \
  --ipv6-cidr-block $IPV6_SUBNET_B \
  --availability-zone us-west-2b \
  --tag-specifications 'ResourceType=subnet,Tags=[{Key=Name,Value=omni-subnet-2b}]' \
  --query 'Subnet.SubnetId' --output text)

SUBNET_3=$(aws ec2 create-subnet \
  --vpc-id $VPC_ID \
  --cidr-block 10.0.32.0/20 \
  --ipv6-cidr-block $IPV6_SUBNET_C \
  --availability-zone us-west-2c \
  --tag-specifications 'ResourceType=subnet,Tags=[{Key=Name,Value=omni-subnet-2c}]' \
  --query 'Subnet.SubnetId' --output text)

# Enable auto-assign public IPv4 and IPv6 addresses
aws ec2 modify-subnet-attribute --subnet-id $SUBNET_1 --map-public-ip-on-launch
aws ec2 modify-subnet-attribute --subnet-id $SUBNET_2 --map-public-ip-on-launch
aws ec2 modify-subnet-attribute --subnet-id $SUBNET_3 --map-public-ip-on-launch
aws ec2 modify-subnet-attribute --subnet-id $SUBNET_1 --assign-ipv6-address-on-creation
aws ec2 modify-subnet-attribute --subnet-id $SUBNET_2 --assign-ipv6-address-on-creation
aws ec2 modify-subnet-attribute --subnet-id $SUBNET_3 --assign-ipv6-address-on-creation

# Get main route table
RTB_ID=$(aws ec2 describe-route-tables \
  --filters "Name=vpc-id,Values=$VPC_ID" "Name=association.main,Values=true" \
  --query 'RouteTables[0].RouteTableId' --output text)

# Add routes to Internet Gateway
aws ec2 create-route \
  --route-table-id $RTB_ID \
  --destination-cidr-block 0.0.0.0/0 \
  --gateway-id $IGW_ID

aws ec2 create-route \
  --route-table-id $RTB_ID \
  --destination-ipv6-cidr-block ::/0 \
  --gateway-id $IGW_ID

# Create security group
SG_ID=$(aws ec2 create-security-group \
  --group-name omni-talos \
  --description "Security group for Omni Talos nodes" \
  --vpc-id $VPC_ID \
  --tag-specifications 'ResourceType=security-group,Tags=[{Key=Name,Value=omni-talos}]' \
  --query 'GroupId' --output text)

# Add security group rules
# SSH access from your current IP (for troubleshooting)
aws ec2 authorize-security-group-ingress \
  --group-id $SG_ID \
  --protocol tcp \
  --port 22 \
  --cidr $(curl -s ifconfig.me)/32

# Allow all traffic within the security group (for node-to-node communication)
aws ec2 authorize-security-group-ingress \
  --group-id $SG_ID \
  --protocol -1 \
  --source-group $SG_ID
```

### 2. Deploy Infrastructure Provider

> **Heads up on IAM:** the credentials the provider runs with (either the
> EC2 instance profile in the *Deploy to EC2* section below, or the local
> `~/.aws` profile in the Docker command) must include the `iam:PassRole`
> permission for the **node** IAM role — otherwise `RunInstances` fails
> before the machine ever boots. The policy below already includes it; if
> you run the provider locally with your own IAM user, add the same
> `PassNodeRoleToEC2` statement to that user or its role.
>
> The provider also needs `ec2:DescribeImages`: it reads the AMI's root
> device name when `volume_size` is set, and in [iPXE boot
> mode](#ipxe-boot-mode) it checks the configured iPXE AMI's root device
> and architecture. The policy below includes it.

Create the infrastructure provider via `omnictl`

```bash
omnictl infraprovider create aws
```
This will print output like:

```bash
OMNI_ENDPOINT=https://omni...
OMNI_SERVICE_ACCOUNT_KEY=elashecidgcegiDEDTNE...
```
Export these environment variables into your shell and save them to a file.

```bash
echo "export OMNI_ENDPOINT=$OMNI_ENDPOINT" > .env
echo "export OMNI_SERVICE_ACCOUNT_KEY=$OMNI_SERVICE_ACCOUNT_KEY" >> .env
```

Source the file

```bash
source .env
```

#### Run locally with Docker

This mounts your local AWS credentials into the container for AWS authentication.

```bash
docker run -d \
  --name omni-infra-provider-aws \
  --restart unless-stopped \
  -v $HOME/.aws:/home/omni/.aws:ro \
  -e OMNI_ENDPOINT \
  -e OMNI_SERVICE_ACCOUNT_KEY \
  -e AWS_PROFILE=default \
  ghcr.io/rothgar/omni-infra-provider-aws:latest
```

<details>
<summary><h4>Deploy to EC2 (Optional)</h4></summary>

**Prerequisites: Create IAM Role**

First, create an IAM role with the required permissions:

```bash
# Create IAM policy with minimal permissions
cat > omni-provider-policy.json <<'EOF'
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "ec2:RunInstances",
        "ec2:DescribeInstances",
        "ec2:DescribeInstanceStatus",
        "ec2:DescribeImages",
        "ec2:DescribeSubnets",
        "ec2:DescribeSecurityGroups",
        "ec2:DescribeKeyPairs",
        "ec2:CreateTags"
      ],
      "Resource": "*"
    },
    {
      "Effect": "Allow",
      "Action": [
        "ec2:TerminateInstances"
      ],
      "Resource": "arn:aws:ec2:*:*:instance/*",
      "Condition": {
        "StringLike": {
          "ec2:ResourceTag/omni-request-id": "*"
        }
      }
    },
    {
      "Sid": "PassNodeRoleToEC2",
      "Effect": "Allow",
      "Action": "iam:PassRole",
      "Resource": "arn:aws:iam::*:role/AmazonEKSNodeRole",
      "Condition": {
        "StringEquals": {
          "iam:PassedToService": "ec2.amazonaws.com"
        }
      }
    }
  ]
}
EOF

# Create the IAM policy
aws iam create-policy \
  --policy-name OmniInfraProviderPolicy \
  --policy-document file://omni-provider-policy.json

# Create IAM role for EC2
cat > trust-policy.json <<'EOF'
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {
        "Service": "ec2.amazonaws.com"
      },
      "Action": "sts:AssumeRole"
    }
  ]
}
EOF

aws iam create-role \
  --role-name OmniInfraProviderRole \
  --assume-role-policy-document file://trust-policy.json

# Attach policy to role
ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text)
aws iam attach-role-policy \
  --role-name OmniInfraProviderRole \
  --policy-arn arn:aws:iam::${ACCOUNT_ID}:policy/OmniInfraProviderPolicy

# Create instance profile
aws iam create-instance-profile \
  --instance-profile-name OmniInfraProviderProfile

aws iam add-role-to-instance-profile \
  --instance-profile-name OmniInfraProviderProfile \
  --role-name OmniInfraProviderRole

# Cleanup policy files
rm omni-provider-policy.json trust-policy.json
```

**Create EC2 Instance**

```bash
# Create or use existing SSH key pair (optional, for troubleshooting)
KEY_NAME="omni-provider-key"
aws ec2 create-key-pair --key-name $KEY_NAME --query 'KeyMaterial' --output text > ~/.ssh/$KEY_NAME.pem
chmod 400 ~/.ssh/$KEY_NAME.pem

# Find latest Flatcar AMI
AMI_ID=$(aws ec2 describe-images \
  --owners 075585003325 \
  --filters "Name=name,Values=Flatcar-stable-*-hvm" "Name=architecture,Values=x86_64" \
  --query 'sort_by(Images, &CreationDate)[-1].ImageId' \
  --output text)

# Create EC2 instance with user-data
INSTANCE_ID=$(aws ec2 run-instances \
  --image-id $AMI_ID \
  --instance-type t3.micro \
  --subnet-id $SUBNET_1 \
  --security-group-ids $SG_ID \
  --key-name $KEY_NAME \
  --iam-instance-profile Name=OmniInfraProviderProfile \
  --user-data "$(cat <<EOF
#!/bin/bash
set -e

# Get AWS region from instance metadata
TOKEN=\$(curl -s -X PUT "http://169.254.169.254/latest/api/token" -H "X-aws-ec2-metadata-token-ttl-seconds: 21600")
AWS_REGION=\$(curl -s -H "X-aws-ec2-metadata-token: \$TOKEN" http://169.254.169.254/latest/meta-data/placement/region)

docker run -d \
  --name omni-infra-provider-aws \
  --restart unless-stopped \
  -e OMNI_ENDPOINT=$OMNI_ENDPOINT \
  -e OMNI_SERVICE_ACCOUNT_KEY=$OMNI_SERVICE_ACCOUNT_KEY \
  -e AWS_REGION=\$AWS_REGION \
  ghcr.io/rothgar/omni-infra-provider-aws:latest
EOF
)" \
  --tag-specifications "ResourceType=instance,Tags=[{Key=Name,Value=omni-infra-provider-aws}]" \
  --query 'Instances[0].InstanceId' \
  --output text)

echo "Instance created: $INSTANCE_ID"
```

**View Container Logs**

To view logs from the provider container:

```bash
# Get the instance's public IP
INSTANCE_IP=$(aws ec2 describe-instances \
  --instance-ids $INSTANCE_ID \
  --query 'Reservations[0].Instances[0].PublicIpAddress' \
  --output text)

# SSH into the instance (default user is 'core' for Flatcar)
ssh -i ~/.ssh/$KEY_NAME.pem core@$INSTANCE_IP
```
Read logs

```bash
```
```
# Once connected, view container logs:
docker logs omni-infra-provider-aws

# Follow logs in real-time:
docker logs -f omni-infra-provider-aws

# View last 100 lines:
docker logs --tail 100 omni-infra-provider-aws
```

</details>

### 3. Create the Node IAM Roles

Every EC2 instance the provider launches gets an IAM instance profile
attached so in-cluster workloads (VPC CNI, EBS CSI driver, AWS CCM,
cluster-autoscaler, etc.) can call AWS APIs. The provider defaults the
instance profile name to `AmazonEKSNodeRole` — AWS's documented naming
convention for EKS worker roles — but you can override it per machine
class via `iam_instance_profile_name` in `providerdata`.

The provider cannot distinguish a control-plane machine from a worker
at provisioning time, so per-role IAM has to be done with **two
machine classes** — one per role — each carrying its own
`iam_instance_profile_name`. The cluster template then references the
CP machine class from `kind: ControlPlane` and the worker one from
`kind: Workers`.

The most useful split is:

* **`TalosControlPlane`** — everything a worker needs *plus* the
  controller-only perms (Elastic Load Balancing for the AWS LB
  Controller, Route53 for external-dns, Auto Scaling for
  cluster-autoscaler). Attach this to the CP machine class if you
  schedule cluster infrastructure controllers on the control-plane node.
* **`TalosWorker`** — the same four managed policies EKS attaches to
  its own node groups. Every DaemonSet that ships with an EKS-like
  cluster (VPC-CNI, EBS-CSI node driver, kube-proxy) runs on workers
  too, so workers need CNI ENI/IP-assignment perms and EBS
  attach/detach perms — not just ECR pull.

#### Create the `TalosControlPlane` role

```bash
cat > node-trust-policy.json <<'EOF'
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": { "Service": "ec2.amazonaws.com" },
      "Action": "sts:AssumeRole"
    }
  ]
}
EOF

aws iam create-role \
  --role-name TalosControlPlane \
  --assume-role-policy-document file://node-trust-policy.json

# Broad perms — the CP hosts every AWS-integrating controller
for POL in \
  AmazonEKSWorkerNodePolicy \
  AmazonEKS_CNI_Policy \
  AmazonEC2ContainerRegistryReadOnly \
  AmazonEBSCSIDriverPolicy \
  ElasticLoadBalancingFullAccess \
  AmazonRoute53FullAccess \
  AutoScalingFullAccess \
; do
  aws iam attach-role-policy \
    --role-name TalosControlPlane \
    --policy-arn arn:aws:iam::aws:policy/$POL
done

aws iam create-instance-profile \
  --instance-profile-name TalosControlPlane

aws iam add-role-to-instance-profile \
  --instance-profile-name TalosControlPlane \
  --role-name TalosControlPlane
```

#### Create the `TalosWorker` role

```bash
aws iam create-role \
  --role-name TalosWorker \
  --assume-role-policy-document file://node-trust-policy.json

# Same four policies EKS attaches to its worker node groups. WorkerNodePolicy
# provides the ec2:Describe* perms needed by kubelet/CCM/VPC-CNI to introspect
# the instance; CNI_Policy is required for aws-node to assign pod IPs;
# ECRReadOnly lets kubelet pull container images; EBSCSIDriverPolicy lets the
# ebs-csi-node DaemonSet attach/detach volumes.
for POL in \
  AmazonEKSWorkerNodePolicy \
  AmazonEKS_CNI_Policy \
  AmazonEC2ContainerRegistryReadOnly \
  AmazonEBSCSIDriverPolicy \
; do
  aws iam attach-role-policy \
    --role-name TalosWorker \
    --policy-arn arn:aws:iam::aws:policy/$POL
done

aws iam create-instance-profile \
  --instance-profile-name TalosWorker

aws iam add-role-to-instance-profile \
  --instance-profile-name TalosWorker \
  --role-name TalosWorker

rm node-trust-policy.json
```

> If you're using the `AmazonEKSNodeRole` default (unified role, no
> per-role split), create just that one role with the four EKS-managed
> policies (`AmazonEKSWorkerNodePolicy`, `AmazonEKS_CNI_Policy`,
> `AmazonEC2ContainerRegistryReadOnly`, `AmazonEBSCSIDriverPolicy`) —
> that matches AWS's standard node role and works without any machine
> class overrides.

#### Broaden `iam:PassRole` if you renamed the role(s)

The provider IAM policy's `PassNodeRoleToEC2` statement scopes
`iam:PassRole` to the resource `role/AmazonEKSNodeRole`. If you're
using `TalosControlPlane` and `TalosWorker`, update the `Resource`
field to include both:

```json
"Resource": [
  "arn:aws:iam::*:role/TalosControlPlane",
  "arn:aws:iam::*:role/TalosWorker"
]
```

Additional workload-specific policies (external-dns Route53 writes,
cluster-autoscaler ASG modifications) are best delivered via IRSA once
the cluster is up, so those controllers can each have their own
tightly-scoped role. The `TalosControlPlane` role above is intended as
a fast-start default; production setups should trim it down.

### 4. Create Infrastructure Provider and Machine Class(es)

If you're using the unified `AmazonEKSNodeRole` default, one machine
class is enough:

```bash
cat <<EOF > machine-class.yaml
metadata:
  namespace: default
  type: MachineClasses.omni.sidero.dev
  id: aws
spec:
  autoprovision:
    providerid: aws
    grpctunnel: 0
    providerdata: '{"volume_size":20,"instance_type":"t3.medium","security_group_ids":["$SG_ID"],"arch":"amd64","subnet_ids":["$SUBNET_1","$SUBNET_2","$SUBNET_3"]}'
EOF
```

For the split `TalosControlPlane` / `TalosWorker` pattern from
step 3, create **two** machine classes so each role picks up its own
IAM instance profile. Reference them from the cluster template's
`kind: ControlPlane` and `kind: Workers` blocks.

```bash
cat <<EOF > machine-class-controlplane.yaml
metadata:
  namespace: default
  type: MachineClasses.omni.sidero.dev
  id: aws-controlplane
spec:
  autoprovision:
    providerid: aws
    grpctunnel: 0
    providerdata: '{"volume_size":20,"instance_type":"t3.medium","security_group_ids":["$SG_ID"],"arch":"amd64","subnet_ids":["$SUBNET_1","$SUBNET_2","$SUBNET_3"],"iam_instance_profile_name":"TalosControlPlane"}'
EOF

cat <<EOF > machine-class-worker.yaml
metadata:
  namespace: default
  type: MachineClasses.omni.sidero.dev
  id: aws-worker
spec:
  autoprovision:
    providerid: aws
    grpctunnel: 0
    providerdata: '{"volume_size":20,"instance_type":"t3.medium","security_group_ids":["$SG_ID"],"arch":"amd64","subnet_ids":["$SUBNET_1","$SUBNET_2","$SUBNET_3"],"iam_instance_profile_name":"TalosWorker"}'
EOF
```

**Note:** The `providerdata` field must be a JSON-encoded string, not a YAML object.

Apply the machine class(es). Make sure you run this from your user's Omni credentials and not with the `OMNI_SERVICE_ACCOUNT_KEY`.

```bash
omnictl apply -f machine-class.yaml
# or for the split pattern:
omnictl apply -f machine-class-controlplane.yaml
omnictl apply -f machine-class-worker.yaml
```

### 5. Create a Cluster

Create a cluster template file or use the provided example:

```bash
cat <<EOF > cluster-template.yaml
kind: Cluster
name: aws
kubernetes:
  version: v1.34.2
talos:
  version: v1.12.3
---
kind: ControlPlane
machineClass:
  name: aws
  size: 1
---
kind: Workers
machineClass:
  name: aws
  size: 3
EOF
```

For the split-role pattern from step 3+4 above (`TalosControlPlane` /
`TalosWorker` IAM), reference the two machine classes:

```bash
cat <<EOF > cluster-template.yaml
kind: Cluster
name: aws
kubernetes:
  version: v1.34.2
talos:
  version: v1.12.3
---
kind: ControlPlane
machineClass:
  name: aws-controlplane
  size: 1
---
kind: Workers
machineClass:
  name: aws-worker
  size: 3
EOF
```

Apply the cluster template to create your cluster:

```bash
omnictl cluster template sync -f cluster-template.yaml
```

This will create a cluster named "aws" with 1 control plane node and 3 worker nodes using the machine class you created.

## Available Parameters

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `instance_type` | string | ✅ Yes | EC2 instance type (e.g., t3.medium) |
| `subnet_id` | string | No | Single subnet ID |
| `subnet_ids` | array | No | Multiple subnet IDs for HA |
| `security_group_ids` | array | Conditional* | Security group IDs |
| `volume_size` | integer | No | Root volume size in GB (default: 8 in AMI mode, `--ipxe-root-volume-size` in iPXE mode) |
| `arch` | string | No | Architecture: `amd64` or `arm64` (default: amd64) |
| `iam_instance_profile_arn` | string | No | Full ARN of the IAM instance profile to attach. Takes precedence over `iam_instance_profile_name`. |
| `iam_instance_profile_name` | string | No | Name of the IAM instance profile to attach (default: `AmazonEKSNodeRole` — see [Create the Node IAM Role](#3-create-the-node-iam-role)). |
| `boot_mode` | string | No | `ami` or `ipxe` (default: the provider's `--boot-mode`). See [iPXE boot mode](#ipxe-boot-mode). |

## iPXE boot mode

> **Partly boot-tested.** Booted on GovCloud (`us-gov-west-1`, amd64
> BIOS, `t3.medium`) with Omni 1.14.1, Talos 1.14.7 and the Image Factory
> Enterprise (download token in the URL): nodes booted iPXE, joined Omni
> through SideroLink with the embedded join config, installed to the root
> EBS volume, rebooted into the installed Talos, and reconnected. Still to
> check:
>
> * arm64 (UEFI) and `--ipxe-imds-http-tokens=required`;
> * Talos older than 1.12 (join config as kernel args);
> * `grpctunnel`, and the retry loop while the factory builds assets.

The default `ami` mode boots the stock Talos AMI for the region and
passes the Omni join config as user data. The `ipxe` mode instead boots
a small iPXE AMI, which chainloads Talos from the PXE endpoint of the
Image Factory that Omni uses. Use it where no Talos AMI is published (for example GovCloud),
or when machine requests need extensions, kernel args, meta values or
overlays, which `ami` mode ignores.

iPXE mode requires Omni 1.8 or newer. With a factory that authenticates
downloads, it requires Omni 1.11 or newer, which resolves the media and
issues download tokens; Omni 1.12 or newer if Omni authenticates to the
factory with an API token file. On Omni 1.8 to 1.10 the URL is built from
Omni's factory settings directly, which only works with a factory without
authentication; the provider refuses a URL that carries credentials. The
provider is built against the Omni 1.14.1 client.

### How it works

1. **lookupAMI** takes the iPXE AMI for the arch from `--ipxe-ami-amd64`
   or `--ipxe-ami-arm64`, and fails if none is set for that arch. It
   doesn't contact Omni or the factory: that happens in runInstance,
   right before launch, so each instance gets one fresh download token.
2. **runInstance** asks Omni for the PXE media (`metal`, the machine
   class arch). Omni uploads the schematic to the image factory it is
   configured with and returns the URL of the factory's iPXE script,
   with a download token in the URL if the factory authenticates
   downloads. The schematic includes the machine request's extensions,
   kernel args, meta and overlay plus the machine request's join config,
   the kernel args of Talos's `aws` platform (`console=tty1
   console=ttyS0 net.ifnames=0 nvme_core.io_timeout=4294967295`) and the
   `--ipxe-time-servers` as META. See [What the provider sets for
   you](#what-the-provider-sets-for-you).

   The join config has to be in the schematic, since the user data is the
   iPXE script. From Talos 1.12 on it is embedded machine configuration;
   older Talos gets Omni's connection kernel args (`siderolink.api=...`,
   `talos.events.sink=...`, `talos.logging.kernel=...`) instead. When Omni
   installs Talos it writes the machine's own join config into the install
   image (Omni 1.13+), so the installed system reconnects. Because the join
   config carries the machine request's join token, **every machine gets
   its own schematic and the join token is stored in whichever image
   factory Omni uses**. Configure Omni with a self-hosted factory if that
   isn't acceptable.

   The provider then renders a `#!ipxe` script into user data that
   chains the media URL. The script makes up to 19 attempts, 15s apart,
   because the factory may build the assets on demand, and then reboots
   the instance. The URL is never logged or stored in the Machine
   resource; the provider logs the schematic ID and token expiry instead.
   It is in the instance's user data, though, readable through IMDS and
   `ec2:DescribeInstanceAttribute`. On an authenticated factory the
   download token in it is an image-read token for Omni's whole factory
   account (every schematic, including other machines', which carry
   their join tokens), it can't be revoked, and it lasts the full
   TTL. Keep the TTL short and use `--ipxe-imds-http-tokens=required`
   where the AMI supports it.
   The instance is launched with IMDS enabled (hop limit
   `--ipxe-imds-hop-limit`, 2 by default) and a gp3 root
   volume on the AMI's root device, set to delete on termination.
3. The iPXE AMI's built-in script runs DHCP, reads the user data from
   IMDS and runs it. The factory's iPXE script loads the kernel (with the
   schematic's cmdline) and initramfs. Talos boots with `talos.platform=metal`, reaches
   maintenance mode, and connects to Omni through SideroLink. Omni then
   installs Talos onto a disk (overwriting the iPXE root volume) and
   applies the machine config.

If any of this fails (no AMI configured for the arch, Omni or factory
errors, wrong image architecture, a media URL that isn't a single iPXE
argument, or media that needs request headers), the step returns an error and
Omni retries. The provider never falls back to `ami` mode, because the
two modes produce different platform metadata and installers.

### Flags

Each flag can also be set with the environment variable in brackets.

| Flag | Default | Description |
|------|---------|-------------|
| `--boot-mode` (`BOOT_MODE`) | `ami` | Default boot mode, `ami` or `ipxe`. Machine classes can override it with `boot_mode`. |
| `--ipxe-ami-amd64` (`IPXE_AMI_AMD64`) | | iPXE AMI ID for amd64. Required to boot amd64 machines in iPXE mode. |
| `--ipxe-ami-arm64` (`IPXE_AMI_ARM64`) | | iPXE AMI ID for arm64. Required to boot arm64 machines in iPXE mode. |
| `--ipxe-imds-http-tokens` (`IPXE_IMDS_HTTP_TOKENS`) | `optional` | IMDS `HttpTokens` for iPXE instances: `optional` or `required`. |
| `--ipxe-imds-hop-limit` (`IPXE_IMDS_HOP_LIMIT`) | `2` | IMDS hop limit for iPXE instances, 1 to 64. See [IMDS tokens](#imds-tokens). |
| `--ipxe-root-volume-size` (`IPXE_ROOT_VOLUME_SIZE`) | `20` | Root volume size in GiB when the machine class has no `volume_size`. Minimum 6, maximum 65536. |
| `--ipxe-download-token-ttl` (`IPXE_DOWNLOAD_TOKEN_TTL`) | `4h` | Lifetime of the download token in the media URL, on factories that authenticate downloads. Must be positive and within the factory's ephemeral token bounds. |
| `--ipxe-time-servers` (`IPXE_TIME_SERVERS`) | `169.254.169.123` | Comma-separated time servers for iPXE instances, set through META. Empty sets none. |

The provider has no image factory settings: it uses whichever factory
Omni is configured with.

The download token has to last through the boot retries and any reboot
before Omni installs Talos, because each boot fetches the media again
with the same URL. Once installed, the node boots from its disk and no
longer needs the token. A node that reboots in maintenance mode after the
token expired can't boot; deprovision it and let Omni create a new one.
The default of 4h is longer than Omni's own 2h PXE default but within
the image factory's default maximum for ephemeral tokens (8h,
`authentication.tokens.ttl.ephemeral.max`). A TTL above the factory's
maximum makes every iPXE launch fail with an invalid-argument error, so
don't raise it past what your factory allows.

With `--boot-mode=ipxe` the provider won't start unless at least one of
`--ipxe-ami-amd64` and `--ipxe-ami-arm64` is set. You only need the
flags for the arches you boot. A machine class whose arch has no iPXE
AMI fails in lookupAMI.

### Using an authenticated or self-hosted image factory

This covers the Image Factory Enterprise (`factory.siderolabs.com`)
and self-hosted factories. Configure the factory on Omni as its primary
factory, under `registries.factories.primary` in the config file or
with these flags:

* `--primary-factory-url` and `--primary-factory-pxe-url` (by default
  the PXE URL is the factory URL's host prefixed with `pxe.`);
* `--primary-factory-token-file`, a file with the factory API token
  (Omni re-reads it when it changes), or `--primary-factory-username`
  with the password in `OMNI_PRIMARY_FACTORY_PASSWORD`.

There's nothing to configure on the provider, and it never holds the
factory credentials. Omni requests a short-lived download token for each
instance and puts it in the media URL. The instances need network access
to the factory's PXE host, and to the hosts its iPXE script downloads
the kernel and initramfs from.

If Omni or the factory use certificates from a private CA, Omni 1.14's
`--trusted-roots-file` adds the CA to the schematic of each iPXE machine
(Talos 1.12 or newer), so Talos trusts it from the first boot. That flag
doesn't make Omni itself trust the CA: with a private-CA factory, also add
the CA to the Omni container's trust store (for example by mounting the
PEM as a single file into `/etc/ssl/certs/`), or Omni's schematic upload
and download-token requests fail. iPXE doesn't get the CA either: build
the iPXE AMI with it as described under [GovCloud](#govcloud).

### Machine class

Enable iPXE for a single machine class, so you can roll it out gradually:

```bash
providerdata: '{"instance_type":"t3.medium","boot_mode":"ipxe","security_group_ids":["$SG_ID"],"subnet_ids":["$SUBNET_1"]}'
```

### What the provider sets for you

The node boots with `talos.platform=metal`, not `aws`, so the provider
adds some of what the `aws` platform would. Both are in the schematic and
survive the install:

* The `aws` platform's kernel args: `console=tty1 console=ttyS0` for the
  EC2 serial console, `net.ifnames=0`, and
  `nvme_core.io_timeout=4294967295`, the NVMe timeout AWS recommends for
  EBS. Because of `net.ifnames=0` the interfaces are named `eth0`,
  `eth1` and so on; use those names in network config patches.
* The Amazon Time Sync Service (`169.254.169.123`, or
  `--ipxe-time-servers`) as the metal platform's network config in META
  key `0x0a`. Talos applies it at the platform layer, so NTP servers from
  the VPC's DHCP option set (`ntp-servers`) or a time server config patch
  (`TimeSyncConfig` or `machine.time`) override it. A
  machine class META value with key `0x0a` is replaced by the provider's;
  set `--ipxe-time-servers=""` to keep it. The address is link-local, so
  instances need no NACL or security group rule for NTP.

Both only reach machines provisioned with them: existing machines keep the
schematic they were provisioned with until they're reprovisioned.

The hostname comes from EC2's DHCP and matches the instance's private DNS
name (`ip-10-0-1-2...`) on subnets that use IP-based names.
Resource-based names haven't been tested.

Still missing compared to the `aws` platform:

* There's no region, zone, instance type or providerID platform metadata,
  so Omni's region, zone and instance type machine labels are empty. The
  AWS cloud controller manager needs the providerID, so set it with config
  patches or don't use the AWS CCM.
* ExternalIPs aren't reported.
* Subnets that are IPv6-only don't work.
* Omni shows the platform as `metal`, and the node gets the metal
  installer.

### IMDS tokens

`--ipxe-imds-http-tokens=optional` is the default. iPXE only supports
IMDSv2 from commit `345abfba` onward, and it isn't confirmed that the
public AMIs include that commit. Set `required` only for AMIs you know
were built after it, such as AMIs you built yourself. Keep in mind that
`optional` gives less protection against SSRF, and that the download
token in the user data can be read by anything that can reach IMDS, as
the join config can in `ami` mode.

`--ipxe-imds-hop-limit=2` is the default, as on Talos AMIs, so
extensions and pods can get IMDSv2 tokens and use the instance role (for
example the ECR credential provider). The trade-off is that pods, not
only host network ones, can read the user data and the download token in
it, until the token expires (`--ipxe-download-token-ttl`). Set it to 1 to
limit IMDSv2 to the host. The hop limit only applies to IMDSv2: with
`--ipxe-imds-http-tokens=optional`, pods can use IMDSv1 whatever the
limit.

Some CNIs add a forwarding hop on the node. For example, Cilium in tunnel
mode with iptables masquerade needs `--ipxe-imds-hop-limit=3` for pods
to get IMDSv2 tokens.

### Instance store caveat

Omni installs Talos onto the smallest eligible disk (not read-only,
larger than 5 GB). On instance types with NVMe instance store (`m5d`,
`c6id`, `i3`, and so on), that can be the ephemeral disk. Talos would
then be lost on stop/start, and the instance would PXE boot again from
the EBS root. Prefer instance types without instance store. Otherwise
try an install disk config patch, for example
`machine.install.diskSelector` with `type: ssd` and a size match.
Whether Omni applies that patch to the install has not been checked.

### GovCloud

There are no public iPXE or Talos AMIs in GovCloud, so build and import
your own iPXE AMI.

1. Build the iPXE EC2 disk image from a current source tree, so the build
   has IMDSv2. The generic `ipxe.usb` from the iPXE releases page won't
   work: it doesn't embed the EC2 script that boots from user data.

   ```bash
   git clone https://github.com/ipxe/ipxe
   cd ipxe/src

   # GITVERSION is needed because only src/ is mounted, so the build can't see .git
   docker run --rm --platform linux/amd64 -v "$PWD":/src -w /src ghcr.io/ipxe/ipxe-builder-x86_64 \
     make -j8 GITVERSION=$(git rev-parse --short HEAD) CONFIG=cloud EMBED=config/cloud/aws.ipxe bin-x86_64-pcbios/ipxe.usb

   # record the commit, then print the full path of the image to upload
   git rev-parse --short HEAD
   echo "$PWD/bin-x86_64-pcbios/ipxe.usb"
   ```

   This is a legacy BIOS image for x86_64. For arm64 (Graviton), build
   `bin-arm64-efi/ipxe.usb` with `ghcr.io/ipxe/ipxe-builder-arm64`.

   If your factory uses a private CA, add `TRUST=/path/to/ca.crt` to the
   `make` command. You can't change iPXE's trusted CAs from user data.

   A default build trusts only the iPXE root CA. For a public CA it
   downloads a cross-signed certificate from `http://ca.ipxe.org/auto` at
   boot, and it may also query the CA's OCSP responder. In a VPC without
   internet access those requests fail, so HTTPS fails even with a
   public CA certificate. Embed the factory's root CA with `TRUST=` (and
   any missing intermediates with `CERT=`) whatever CA issued it, and
   allow egress to its OCSP responder or build with `OCSP_CHECK`
   undefined in `src/config/local/crypto.h`.
2. Upload `ipxe.usb` to an S3 bucket in GovCloud, import it as a raw
   snapshot, and register an AMI from it.

   ```bash
   aws s3 cp bin-x86_64-pcbios/ipxe.usb s3://$BUCKET/ipxe/ipxe.usb
   aws ec2 import-snapshot --region us-gov-west-1 \
     --disk-container "Format=raw,UserBucket={S3Bucket=$BUCKET,S3Key=ipxe/ipxe.usb}"
   # wait for describe-import-snapshot-tasks to report completed, then:
   aws ec2 register-image --region us-gov-west-1 \
     --name "iPXE ($(date +%F)) (x86_64)" \
     --architecture x86_64 --virtualization-type hvm --ena-support \
     --root-device-name /dev/sda1 \
     --block-device-mappings "DeviceName=/dev/sda1,Ebs={SnapshotId=$SNAPSHOT_ID}"
   ```

   Leave the boot mode unset (or `legacy-bios`), because the x86_64 image
   doesn't support UEFI. `import-snapshot` needs the `vmimport` service
   role. Instead, iPXE's `contrib/cloud/aws-import` can write the image
   straight to an EBS snapshot without S3. It needs `mtools`; leave out
   `--public`.

   Pass the AMI ID to `--ipxe-ami-amd64` (or `--ipxe-ami-arm64`).
3. Give the instances HTTPS egress to Omni's factory, such as the Image
   Factory Enterprise (see [Using an authenticated or self-hosted image
   factory](#using-an-authenticated-or-self-hosted-image-factory)). If
   they can't reach the internet, run a self-hosted Image Factory with
   `IF_HTTP_EXTERNALPXEURL` set and TLS 1.2 available, since iPXE needs
   it, and configure it as Omni's primary factory. The provider uses the
   factory through Omni and has no factory flags.
4. If iPXE can't use HTTPS, you can configure an `http://` PXE URL on
   Omni (`--primary-factory-pxe-url`) and reach it inside the VPC. The
   kernel and initramfs, and any download token in the URL, then travel
   without transport security.

## Cleanup

To remove all AWS resources created in this guide:

```bash
# Stop and remove the provider container (if running locally)
docker stop omni-infra-provider-aws
docker rm omni-infra-provider-aws

# Find and terminate all EC2 instances created by the provider
PROVIDER_INSTANCES=$(aws ec2 describe-instances \
  --filters "Name=tag-key,Values=omni-request-id" "Name=instance-state-name,Values=running,stopped,pending" \
  --query 'Reservations[*].Instances[*].InstanceId' --output text)

if [ -n "$PROVIDER_INSTANCES" ]; then
  echo "Terminating provider-managed instances: $PROVIDER_INSTANCES"
  aws ec2 terminate-instances --instance-ids $PROVIDER_INSTANCES
  aws ec2 wait instance-terminated --instance-ids $PROVIDER_INSTANCES
fi

# Find and terminate the provider EC2 instance (if deployed to EC2)
PROVIDER_HOST=$(aws ec2 describe-instances \
  --filters "Name=tag:Name,Values=omni-infra-provider-aws" "Name=instance-state-name,Values=running,stopped,pending" \
  --query 'Reservations[*].Instances[*].InstanceId' --output text)

if [ -n "$PROVIDER_HOST" ]; then
  echo "Terminating provider host instance: $PROVIDER_HOST"
  aws ec2 terminate-instances --instance-ids $PROVIDER_HOST
  aws ec2 wait instance-terminated --instance-ids $PROVIDER_HOST
fi

# Delete security group
if [ -n "$SG_ID" ]; then
  aws ec2 delete-security-group --group-id $SG_ID
fi

# Delete subnets
for subnet in $SUBNET_1 $SUBNET_2 $SUBNET_3; do
  if [ -n "$subnet" ]; then
    aws ec2 delete-subnet --subnet-id $subnet
  fi
done

# Detach and delete internet gateway
if [ -n "$IGW_ID" ] && [ -n "$VPC_ID" ]; then
  aws ec2 detach-internet-gateway --internet-gateway-id $IGW_ID --vpc-id $VPC_ID
  aws ec2 delete-internet-gateway --internet-gateway-id $IGW_ID
fi

# Delete VPC
if [ -n "$VPC_ID" ]; then
  aws ec2 delete-vpc --vpc-id $VPC_ID
fi

# Delete IAM resources (if created)
aws iam remove-role-from-instance-profile \
  --instance-profile-name OmniInfraProviderProfile \
  --role-name OmniInfraProviderRole 2>/dev/null || true

aws iam delete-instance-profile \
  --instance-profile-name OmniInfraProviderProfile 2>/dev/null || true

ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text)
aws iam detach-role-policy \
  --role-name OmniInfraProviderRole \
  --policy-arn arn:aws:iam::${ACCOUNT_ID}:policy/OmniInfraProviderPolicy 2>/dev/null || true

aws iam delete-role \
  --role-name OmniInfraProviderRole 2>/dev/null || true

aws iam delete-policy \
  --policy-arn arn:aws:iam::${ACCOUNT_ID}:policy/OmniInfraProviderPolicy 2>/dev/null || true

# Node IAM role (skip if you plan to reuse it for another cluster)
for POL in \
  AmazonEKSWorkerNodePolicy \
  AmazonEKS_CNI_Policy \
  AmazonEC2ContainerRegistryReadOnly \
  AmazonEBSCSIDriverPolicy \
; do
  aws iam detach-role-policy \
    --role-name AmazonEKSNodeRole \
    --policy-arn arn:aws:iam::aws:policy/$POL 2>/dev/null || true
done

aws iam remove-role-from-instance-profile \
  --instance-profile-name AmazonEKSNodeRole \
  --role-name AmazonEKSNodeRole 2>/dev/null || true

aws iam delete-instance-profile \
  --instance-profile-name AmazonEKSNodeRole 2>/dev/null || true

aws iam delete-role --role-name AmazonEKSNodeRole 2>/dev/null || true

echo "Cleanup complete"
```

**Note:** This assumes you still have the environment variables from the setup section. If you don't, you can find the resources by their Name tags or manually through the AWS console.

## Releases

Container images are automatically built and pushed to GitHub Container Registry when a new tag is created.

### Available Tags

- `ghcr.io/rothgar/omni-infra-provider-aws:latest` - Latest release
- `ghcr.io/rothgar/omni-infra-provider-aws:v1.2.3` - Specific version
- `ghcr.io/rothgar/omni-infra-provider-aws:1.2` - Major.minor version
- `ghcr.io/rothgar/omni-infra-provider-aws:1` - Major version
- `ghcr.io/rothgar/omni-infra-provider-aws:sha-<commit>` - Specific commit SHA

### Creating a Release

To create a new release:

```bash
git tag -a v1.0.0 -m "Release v1.0.0"
git push origin v1.0.0
```

The GitHub Action will automatically build multi-arch images (amd64 and arm64) and push them to GHCR.

## Support

- GitHub Issues: https://github.com/siderolabs/omni-infra-provider-aws/issues
- Omni Documentation: https://www.siderolabs.com/platform/saas-for-kubernetes/
- Talos Documentation: https://www.talos.dev/

