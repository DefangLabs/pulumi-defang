package aws

// Without a project domain the ALB has no certificate, so each HTTP ingress port
// is fronted by a CloudFront distribution that routes to it with an origin header.

import (
	"sort"
	"sync"
	"testing"

	p "github.com/pulumi/pulumi-go-provider"
	"github.com/pulumi/pulumi-go-provider/integration"
	"github.com/pulumi/pulumi/sdk/v3/go/property"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DefangLabs/pulumi-defang/tests/testutil"
)

// constructAndCollect runs Construct with the given stack config and returns the
// inputs of every CloudFront distribution that was registered.
func constructAndCollect(t *testing.T, cfg map[string]string, services map[string]property.Value) []property.Map {
	t.Helper()
	var mu sync.Mutex // NewResourceF runs concurrently
	var dists []property.Map
	mock := &integration.MockResourceMonitor{
		NewResourceF: func(args integration.MockResourceArgs) (string, property.Map, error) {
			if string(args.TypeToken) == "aws:cloudfront/distribution:Distribution" {
				mu.Lock()
				dists = append(dists, args.Inputs)
				mu.Unlock()
			}
			return args.Name, args.Inputs, nil
		},
	}
	kv := []string{}
	for k, v := range cfg {
		kv = append(kv, k, v)
	}
	server := testutil.MakeAwsTestServer(integration.WithMocks(mock))
	_, err := server.Construct(p.ConstructRequest{
		Urn:    testutil.AwsURN("Project"),
		Config: testutil.StackConfig(kv...),
		Inputs: testutil.ServicesMap(services),
	})
	require.NoError(t, err)
	return dists
}

func routeHeaders(t *testing.T, dists []property.Map) []string {
	t.Helper()
	var routes []string
	for _, d := range dists {
		origins := d.Get("origins").AsArray().AsSlice()
		require.Len(t, origins, 1)
		headers := origins[0].AsMap().Get("customHeaders").AsArray().AsSlice()
		require.Len(t, headers, 1)
		assert.Equal(t, "X-Defang-Route", headers[0].AsMap().Get("name").AsString())
		routes = append(routes, headers[0].AsMap().Get("value").AsString())
	}
	sort.Strings(routes)
	return routes
}

func TestConstructAwsProjectCloudFrontWithoutDomain(t *testing.T) {
	dists := constructAndCollect(t, nil, map[string]property.Value{
		"app":    testutil.ServiceWithPorts("nginx:latest", testutil.IngressPort(8080)),
		"api":    testutil.ServiceWithPorts("nginx:latest", testutil.IngressPort(3000)),
		"worker": testutil.ServiceWithImage("myapp:worker"), // no ingress: no distribution
	})

	// One distribution per ingress port, each routed to its own target group.
	assert.Equal(t, []string{"api-3000", "app-8080"}, routeHeaders(t, dists))

	for _, d := range dists {
		behavior := d.Get("defaultCacheBehavior").AsMap()
		assert.Equal(t, "redirect-to-https", behavior.Get("viewerProtocolPolicy").AsString())
		assert.Equal(t, "4135ea2d-6df8-44a3-9df3-4b5a84be39ad", behavior.Get("cachePolicyId").AsString(),
			"caching must be disabled so the ALB behaves as before")
		// AWS managed Managed-AllViewer policy; a wrong ID is rejected by CloudFront at deploy time.
		assert.Equal(t, "216adef6-5c7f-47e4-b989-5492eafa07d3", behavior.Get("originRequestPolicyId").AsString())
		origin := d.Get("origins").AsArray().AsSlice()[0].AsMap()
		assert.Equal(t, "http-only", origin.Get("customOriginConfig").AsMap().Get("originProtocolPolicy").AsString())
	}
}

func TestConstructAwsProjectCloudFrontDisabled(t *testing.T) {
	dists := constructAndCollect(t, map[string]string{"defang-aws:cloudfront": "false"}, map[string]property.Value{
		"app": testutil.ServiceWithPorts("nginx:latest", testutil.IngressPort(8080)),
	})
	assert.Empty(t, dists)
}

func TestConstructAwsProjectCloudFrontSkipsServiceWithDomainName(t *testing.T) {
	svc := property.New(property.NewMap(map[string]property.Value{
		"image":      property.New("nginx:latest"),
		"domainName": property.New("app.example.com"),
		"ports":      property.New(property.NewArray([]property.Value{testutil.IngressPort(8080)})),
	}))
	dists := constructAndCollect(t, nil, map[string]property.Value{"app": svc})
	assert.Empty(t, dists, "a service with its own domainname is not fronted by CloudFront")
}

// Service names that map to the same DNS label must still get distinct routes.
func TestConstructAwsProjectCloudFrontDistinctRoutesForSimilarNames(t *testing.T) {
	dists := constructAndCollect(t, nil, map[string]property.Value{
		"foo_bar": testutil.ServiceWithPorts("nginx:latest", testutil.IngressPort(8080)),
		"foo-bar": testutil.ServiceWithPorts("nginx:latest", testutil.IngressPort(8080)),
	})
	assert.Equal(t, []string{"foo-bar-8080", "foo_bar-8080"}, routeHeaders(t, dists))
}

// The same target port declared for the default and the plain-HTTP listener needs two target groups,
// so it must get two distributions with distinct routes (and resource names).
func TestConstructAwsProjectCloudFrontDistinctRoutesPerListener(t *testing.T) {
	httpListenerPort := property.New(property.NewMap(map[string]property.Value{
		"target":   property.New(float64(8080)),
		"mode":     property.New("ingress"),
		"listener": property.New("http"),
	}))
	dists := constructAndCollect(t, nil, map[string]property.Value{
		"app": testutil.ServiceWithPorts("nginx:latest", testutil.IngressPort(8080), httpListenerPort),
	})
	assert.Equal(t, []string{"app-8080", "app-8080-http"}, routeHeaders(t, dists))
}

// The CLI cannot know a service's public URL until the deploy has finished, so the
// Project's `endpoints` output (exported as the stack output of the same name by the CD)
// must carry it. Without a project domain that is the CloudFront URL, not the raw ALB.
func TestConstructAwsProjectEndpointsOutputHasCloudFrontURL(t *testing.T) {
	const albDNS = "defang-alb-123.us-west-2.elb.amazonaws.com"
	mock := &integration.MockResourceMonitor{
		NewResourceF: func(args integration.MockResourceArgs) (string, property.Map, error) {
			out := args.Inputs.AsMap()
			switch string(args.TypeToken) {
			case "aws:lb/loadBalancer:LoadBalancer":
				out["dnsName"] = property.New(albDNS)
			case "aws:cloudfront/distribution:Distribution":
				// A distinct domain per distribution, derived from the (unique) resource name.
				out["domainName"] = property.New(args.Name + ".cloudfront.net")
			}
			return args.Name, property.NewMap(out), nil
		},
	}
	server := testutil.MakeAwsTestServer(integration.WithMocks(mock))
	resp, err := server.Construct(p.ConstructRequest{
		Urn: testutil.AwsURN("Project"),
		Inputs: testutil.ServicesMap(map[string]property.Value{
			"app":    testutil.ServiceWithPorts("nginx:latest", testutil.IngressPort(8080)),
			"worker": testutil.ServiceWithImage("myapp:worker"), // no ingress
			// gRPC cannot be fronted by CloudFront (the ALB has no certificate for HTTP/2 to the origin).
			"grpc": testutil.ServiceWithPorts("nginx:latest", property.New(property.NewMap(map[string]property.Value{
				"target":      property.New(float64(50051)),
				"mode":        property.New("ingress"),
				"appProtocol": property.New("grpc"),
			}))),
		}),
	})
	require.NoError(t, err)

	endpoints := resp.State.Get("endpoints").AsMap()
	get := func(name string) string {
		v, ok := endpoints.GetOk(name)
		require.True(t, ok, "no endpoint for %q", name)
		return v.AsString()
	}

	app := get("app")
	assert.Regexp(t, `^https://.+\.cloudfront\.net$`, app, "an HTTP ingress service is reached through CloudFront over https")
	assert.NotContains(t, app, albDNS, "the raw ALB name must not be advertised when CloudFront is in front")

	assert.Equal(t, "http://"+albDNS, get("grpc"), "a port CloudFront cannot front falls back to the ALB")
	assert.Equal(t, "worker", get("worker"), "a service without ingress has no public URL")
}
