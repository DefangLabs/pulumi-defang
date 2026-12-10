package aws

import (
	"fmt"

	"github.com/DefangLabs/pulumi-defang/provider/common"
	"github.com/DefangLabs/pulumi-defang/provider/compose"
	"github.com/pulumi/pulumi-aws/sdk/v7/go/aws/cloudfront"
	"github.com/pulumi/pulumi-aws/sdk/v7/go/aws/lb"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

// Without a delegated project domain there is no ACM certificate, so the ALB
// only has a plain-HTTP listener and a *.elb.amazonaws.com hostname. To give
// every ingress port an https:// URL out of the box, we put a CloudFront
// distribution (with its default *.cloudfront.net certificate) in front of the
// ALB.
//
// CloudFront gives all services on the ALB the same origin, and it cannot
// rewrite the Host header, so the ALB cannot tell the services apart by host.
// Instead, each distribution adds a custom origin header that identifies the
// ingress port; CloudFront overwrites a viewer-supplied header of the same
// name, so the value cannot be spoofed through the distribution.

const (
	// cloudFrontRouteHeader is the origin header that routes a request to a service port.
	cloudFrontRouteHeader = "X-Defang-Route"

	// AWS managed policies, see
	// https://docs.aws.amazon.com/AmazonCloudFront/latest/DeveloperGuide/using-managed-cache-policies.html
	cloudFrontCachingDisabledPolicyID = "4135ea2d-6df8-44a3-9df3-4b5a84be39ad"
	// https://docs.aws.amazon.com/AmazonCloudFront/latest/DeveloperGuide/using-managed-origin-request-policies.html
	cloudFrontAllViewerPolicyID = "216adef5-5c7f-47e3-b3d6-1ad3e1f7ee6c"

	// Longest origin read timeout allowed without a quota increase.
	cloudFrontOriginReadTimeout = 60
)

// cloudFrontRouteKey identifies a service's ingress port in the route header.
func cloudFrontRouteKey(serviceName string, port compose.ServicePortConfig) string {
	return fmt.Sprintf("%s--%d", common.ServiceLabel(serviceName), port.Target)
}

// cloudFrontSupportsPort reports whether a service port can be fronted by CloudFront.
// gRPC needs an HTTPS origin (HTTP/2 end to end), which the ALB doesn't have without a certificate.
func cloudFrontSupportsPort(port compose.ServicePortConfig) bool {
	if !port.IsIngress() {
		return false
	}
	appProto := port.GetAppProtocol()
	return appProto == compose.PortAppProtocolHTTP || appProto == compose.PortAppProtocolHTTP2
}

// createCloudFrontForPort creates a listener rule that forwards requests carrying the port's
// route header to the target group, and a CloudFront distribution that adds that header and
// uses the ALB as its origin. It returns the distribution's *.cloudfront.net domain name.
func createCloudFrontForPort(
	ctx *pulumi.Context,
	serviceName string,
	port compose.ServicePortConfig,
	httpListenerArn pulumi.StringInput,
	tg *lb.TargetGroup,
	albDnsName pulumi.StringInput,
	opt pulumi.ResourceOption,
) (pulumi.StringOutput, error) {
	routeKey := cloudFrontRouteKey(serviceName, port)

	rule, err := lb.NewListenerRule(ctx, fmt.Sprintf("%s-%d-cdn-rule", serviceName, port.Target), &lb.ListenerRuleArgs{
		ListenerArn: httpListenerArn,
		Actions: lb.ListenerRuleActionArray{
			&lb.ListenerRuleActionArgs{
				Type:           pulumi.String("forward"),
				TargetGroupArn: tg.Arn,
			},
		},
		Conditions: lb.ListenerRuleConditionArray{
			&lb.ListenerRuleConditionArgs{
				HttpHeader: &lb.ListenerRuleConditionHttpHeaderArgs{
					HttpHeaderName: pulumi.String(cloudFrontRouteHeader),
					Values:         pulumi.StringArray{pulumi.String(routeKey)},
				},
			},
		},
	}, opt, pulumi.DeleteBeforeReplace(true))
	if err != nil {
		return pulumi.StringOutput{}, fmt.Errorf("creating CloudFront listener rule: %w", err)
	}

	distName := fmt.Sprintf("%s-%d-cdn", serviceName, port.Target)
	dist, err := cloudfront.NewDistribution(ctx, distName, &cloudfront.DistributionArgs{
		Comment:    pulumi.String("Defang " + routeKey),
		Enabled:    pulumi.Bool(true),
		PriceClass: pulumi.String("PriceClass_100"), // cheapest
		Origins: cloudfront.DistributionOriginArray{
			&cloudfront.DistributionOriginArgs{
				DomainName: albDnsName,
				OriginId:   pulumi.String("alb"),
				CustomHeaders: cloudfront.DistributionOriginCustomHeaderArray{
					&cloudfront.DistributionOriginCustomHeaderArgs{
						Name:  pulumi.String(cloudFrontRouteHeader),
						Value: pulumi.String(routeKey),
					},
				},
				CustomOriginConfig: &cloudfront.DistributionOriginCustomOriginConfigArgs{
					HttpPort:             pulumi.Int(80),
					HttpsPort:            pulumi.Int(443), // unused with http-only
					OriginProtocolPolicy: pulumi.String("http-only"),
					OriginReadTimeout:    pulumi.Int(cloudFrontOriginReadTimeout),
					OriginSslProtocols:   pulumi.StringArray{pulumi.String("TLSv1.2")},
				},
			},
		},
		DefaultCacheBehavior: &cloudfront.DistributionDefaultCacheBehaviorArgs{
			AllowedMethods: pulumi.StringArray{
				pulumi.String("GET"), pulumi.String("HEAD"), pulumi.String("OPTIONS"),
				pulumi.String("PUT"), pulumi.String("POST"), pulumi.String("PATCH"), pulumi.String("DELETE"),
			},
			CachedMethods: pulumi.StringArray{pulumi.String("GET"), pulumi.String("HEAD"), pulumi.String("OPTIONS")},
			// behave like the plain ALB
			CachePolicyId: pulumi.String(cloudFrontCachingDisabledPolicyID),
			// forward all viewer headers, cookies and query strings
			OriginRequestPolicyId: pulumi.String(cloudFrontAllViewerPolicyID),
			TargetOriginId:        pulumi.String("alb"),
			ViewerProtocolPolicy:  pulumi.String("redirect-to-https"),
		},
		Restrictions: &cloudfront.DistributionRestrictionsArgs{
			GeoRestriction: &cloudfront.DistributionRestrictionsGeoRestrictionArgs{
				RestrictionType: pulumi.String("none"),
			},
		},
		ViewerCertificate: &cloudfront.DistributionViewerCertificateArgs{
			CloudfrontDefaultCertificate: pulumi.Bool(true),
		},
		Tags: pulumi.StringMap{
			"defang:service": pulumi.String(serviceName),
		},
	}, opt, pulumi.DependsOn([]pulumi.Resource{rule}))
	if err != nil {
		return pulumi.StringOutput{}, fmt.Errorf("creating CloudFront distribution: %w", err)
	}
	return dist.DomainName, nil
}
