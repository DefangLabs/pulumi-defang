package aws

import (
	"errors"
	"fmt"

	"github.com/DefangLabs/pulumi-defang/provider/common"
	"github.com/DefangLabs/pulumi-defang/provider/compose"
	"github.com/pulumi/pulumi-aws/sdk/v7/go/aws"
	"github.com/pulumi/pulumi-aws/sdk/v7/go/aws/ec2"
	"github.com/pulumi/pulumi-aws/sdk/v7/go/aws/route53"
	awsxec2 "github.com/pulumi/pulumi-awsx/sdk/v3/go/awsx/ec2"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

var errMissingPublicSubnets = errors.New("aws.publicSubnetIDs is required when adopting an existing VPC via aws.vpcID")

var errInvalidNatStrategy = errors.New("invalid recipe nat-gateway-strategy")

type NetworkingResult struct {
	VpcID            pulumi.StringOutput
	PublicSubnetIDs  pulumi.StringArrayOutput
	PrivateSubnetIDs pulumi.StringArrayOutput
	PrivateDomain    string
	PrivateZone      *route53.Zone            // optional Route53 private hosted zone ID for the VPC
	PublicNatIPs     pulumi.StringArrayOutput // only populated if UseNatGW is true and strategy is OnePerAz
	UseNatGW         bool                     // whether to use NAT Gateways (vs. public subnets for outbound)
}

// ResolveNetworking creates a new VPC using awsx, or adopts the VPC/subnets
// provided via AWSConfig. In both cases the project's private hosted zone is
// created and attached to the VPC.
func ResolveNetworking(
	ctx *pulumi.Context,
	projectName string,
	cfg *AWSConfig,
	networks compose.Networks,
	services compose.Services,
	opt pulumi.ResourceOrInvokeOption,
) (*NetworkingResult, error) {
	privateDomain := common.SafeLabel(projectName) + ".internal"

	if cfg != nil && cfg.VpcID != nil {
		return adoptVpc(ctx, privateDomain, cfg, opt)
	}

	strategy, err := resolveNatGatewayStrategy(NatGatewayStrategy.Get(ctx), networks, services)
	if err != nil {
		return nil, err
	}
	numberOfAZs := NumberOfAvailabilityZones.Get(ctx)

	region, err := aws.GetRegion(ctx, nil, opt)
	if err != nil {
		return nil, fmt.Errorf("getting AWS region: %w", err)
	}

	// Probe the AZs available to this account in this region. If fewer are accessible than the
	// recipe asks for, awsx would fail with "does not have at least N Availability Zones"; instead
	// pin the explicit list and warn so the user can lower the recipe value or change region.
	azs, err := aws.GetAvailabilityZones(ctx, &aws.GetAvailabilityZonesArgs{State: common.Ptr("available")}, opt)
	if err != nil {
		return nil, fmt.Errorf("getting AWS availability zones: %w", err)
	}

	if len(azs.Names) < numberOfAZs {
		// slices.Sort(azs.Names) // deterministic order: AWS does not guarantee response ordering
		_ = ctx.Log.Warn(fmt.Sprintf("region %s only has %d availability zone(s) (%v); recipe %q requested %d",
			region.Region, len(azs.Names), azs.Names, "number-of-availability-zones", numberOfAZs), nil)
		numberOfAZs = len(azs.Names)
	}

	// Create a new VPC with public and private subnets.
	vpcName := common.AutonamingPrefix(ctx, "shared-vpc")

	vpcArgs := &awsxec2.VpcArgs{
		EnableDnsHostnames: pulumi.Bool(true),
		// EnableDnsSupport:   pulumi.Bool(true),
		NatGateways: &awsxec2.NatGatewayConfigurationArgs{
			Strategy: strategy,
		},
		NumberOfAvailabilityZones: &numberOfAZs,
		VpcEndpointSpecs: []awsxec2.VpcEndpointSpecArgs{
			{
				ServiceName:     fmt.Sprintf("com.amazonaws.%s.s3", region.Region),
				VpcEndpointType: pulumi.String("Gateway"), // Gateway is free
				// Tags: pulumi.StringMap{
				// 	"Name": pulumi.String(fmt.Sprintf("%s-s3-endpoint", vpcName)),
				// },
			},
		},
		Tags: pulumi.StringMap{
			"Name": pulumi.String(vpcName),
		},
	}

	vpc, err := awsxec2.NewVpc(ctx, "shared-vpc", vpcArgs, opt)
	if err != nil {
		return nil, err
	}

	privateZone, err := createPrivateZone(ctx, privateDomain, vpc.VpcId, opt)
	if err != nil {
		return nil, err
	}

	options, err := ec2.NewVpcDhcpOptions(ctx, "dhcp-options", &ec2.VpcDhcpOptionsArgs{
		DomainName:        pulumi.String(privateDomain),
		DomainNameServers: pulumi.StringArray{pulumi.String("AmazonProvidedDNS")},
	}, opt)
	if err != nil {
		return nil, fmt.Errorf("creating VPC DHCP options: %w", err)
	}

	_, err = ec2.NewVpcDhcpOptionsAssociation(ctx, "dhcp-options-association", &ec2.VpcDhcpOptionsAssociationArgs{
		DhcpOptionsId: options.ID(),
		VpcId:         vpc.VpcId,
	}, opt)
	if err != nil {
		return nil, fmt.Errorf("creating VPC DHCP options association: %w", err)
	}

	publicNatIps := vpc.NatGateways.ApplyT(func(ngws []*ec2.NatGateway) (pulumi.StringArray, error) {
		ips := make(pulumi.StringArray, len(ngws))
		for i, ngw := range ngws {
			ips[i] = ngw.PublicIp
		}
		return ips, nil
	}).(pulumi.StringArrayOutput)

	return &NetworkingResult{
		VpcID:            vpc.VpcId,
		PublicSubnetIDs:  vpc.PublicSubnetIds,
		PrivateSubnetIDs: vpc.PrivateSubnetIds,
		PrivateDomain:    privateDomain,
		PrivateZone:      privateZone,
		PublicNatIPs:     publicNatIps,
		UseNatGW:         strategy != awsxec2.NatGatewayStrategyNone,
	}, nil
}

// resolveNatGatewayStrategy maps the "nat-gateway-strategy" recipe value to an awsx strategy.
// "Auto" picks Single when any service needs outbound access from a private subnet, else None.
func resolveNatGatewayStrategy(
	value string, networks compose.Networks, services compose.Services,
) (awsxec2.NatGatewayStrategy, error) {
	switch value {
	case "Auto":
		for _, svc := range services {
			// Object stores are S3 buckets and sidecars share their parent's task: neither needs its own route.
			if svc.ObjectStore != nil || svc.SidecarParent() != "" {
				continue
			}
			if common.NeedNATGateway(networks, svc) {
				return awsxec2.NatGatewayStrategySingle, nil
			}
		}
		return awsxec2.NatGatewayStrategyNone, nil
	case string(awsxec2.NatGatewayStrategyNone),
		string(awsxec2.NatGatewayStrategySingle),
		string(awsxec2.NatGatewayStrategyOnePerAz):
		return awsxec2.NatGatewayStrategy(value), nil
	}
	return "", fmt.Errorf("%w %q: want Auto, None, Single or OnePerAz", errInvalidNatStrategy, value)
}

// adoptVpc uses the caller-provided VPC and subnets instead of creating a VPC.
// The project's private hosted zone is still created (managed Redis/Postgres
// CNAMEs live there) and attached to the adopted VPC, but the VPC itself —
// DHCP options, route tables, NAT — is left untouched. Private subnets, when
// provided, are assumed to have outbound connectivity (NAT or equivalent);
// when omitted, all workloads run in the public subnets with public IPs.
func adoptVpc(
	ctx *pulumi.Context, privateDomain string, cfg *AWSConfig, opt pulumi.ResourceOrInvokeOption,
) (*NetworkingResult, error) {
	if cfg.PublicSubnetIDs == nil {
		return nil, errMissingPublicSubnets
	}

	privateZone, err := createPrivateZone(ctx, privateDomain, cfg.VpcID, opt)
	if err != nil {
		return nil, err
	}

	privateSubnetIDs := cfg.PrivateSubnetIDs
	useNatGW := privateSubnetIDs != nil
	if privateSubnetIDs == nil {
		privateSubnetIDs = cfg.PublicSubnetIDs
	}

	return &NetworkingResult{
		VpcID:            cfg.VpcID.ToStringOutput(),
		PublicSubnetIDs:  cfg.PublicSubnetIDs.ToStringArrayOutput(),
		PrivateSubnetIDs: privateSubnetIDs.ToStringArrayOutput(),
		PrivateDomain:    privateDomain,
		PrivateZone:      privateZone,
		PublicNatIPs:     pulumi.StringArray{}.ToStringArrayOutput(),
		UseNatGW:         useNatGW,
	}, nil
}

// createPrivateZone creates the project's Route53 private hosted zone attached
// to the given VPC, with a low negative-caching TTL.
func createPrivateZone(
	ctx *pulumi.Context, privateDomain string, vpcID pulumi.StringInput, opt pulumi.ResourceOrInvokeOption,
) (*route53.Zone, error) {
	// TODO: make this optional, so we can save $$
	privateZone, err := route53.NewZone(ctx, privateDomain, &route53.ZoneArgs{
		Comment:      pulumi.String(common.DefangComment),
		Name:         pulumi.String(privateDomain),
		ForceDestroy: pulumi.Bool(ForceDestroyHostedzone.Get(ctx)),
		Vpcs: route53.ZoneVpcArray{
			route53.ZoneVpcArgs{VpcId: vpcID},
		},
	}, opt)
	if err != nil {
		return nil, fmt.Errorf("creating Route53 private hosted zone: %w", err)
	}

	// Lower the negative caching TTL to 15 seconds
	_, err = createSoaRecord(ctx, privateDomain, privateZone.ToZoneOutput(), SoaRecordArgs{
		Serial:  pulumi.Int(2023022101),
		Minimum: pulumi.Int(15),
	}, opt)
	if err != nil {
		return nil, fmt.Errorf("creating SOA record: %w", err)
	}

	return privateZone, nil
}
