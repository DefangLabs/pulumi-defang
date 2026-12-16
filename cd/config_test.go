package main

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/auto"
	"strings"

	"github.com/pulumi/pulumi/sdk/v3/go/auto/optdestroy"
	"github.com/pulumi/pulumi/sdk/v3/go/common/tokens"
	"github.com/pulumi/pulumi/sdk/v3/go/common/workspace"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
	"github.com/stretchr/testify/require"
)

func Test_setDefaultStackConfig(t *testing.T) {
	config := configMap{}
	setDefaultStackConfig("TestPrefix", config)

	autonaming, ok := config["pulumi:autonaming"]
	if !ok {
		t.Fatal("missing pulumi:autonaming config")
	}
	autonamingMap, ok := autonaming.Value.(map[string]any)
	if !ok {
		t.Fatal("autonaming value is not map[string]any")
	}
	pattern, ok := autonamingMap["pattern"].(string)
	if !ok {
		t.Fatal("pattern is not a string")
	}
	if pattern != "TestPrefix-"+defaultAutonamingSuffix {
		t.Errorf("unexpected pattern: %s", pattern)
	}

	// defang:prefix must be the bare prefix (no trailing "-"); consumers append
	// their own separator. A trailing hyphen here doubles it (e.g. "TestPrefix--proj").
	if got := config["defang:prefix"].Value; got != "TestPrefix" {
		t.Errorf("unexpected defang:prefix: %q, want %q", got, "TestPrefix")
	}
}

func Test_setDefaultStackConfigEmptyPrefix(t *testing.T) {
	config := configMap{}
	setDefaultStackConfig("", config)

	autonaming := config["pulumi:autonaming"]
	autonamingMap := autonaming.Value.(map[string]any)
	pattern := autonamingMap["pattern"].(string)
	// With empty prefix, pattern should not have a leading prefix-
	if pattern != defaultAutonamingSuffix {
		t.Errorf("unexpected pattern with empty prefix: %s", pattern)
	}
	if got := config["defang:prefix"].Value; got != "" {
		t.Errorf("unexpected defang:prefix with empty prefix: %q", got)
	}
}

// Test_setDefaultStackConfigGCPComputeOverrides guards against the health
// check naming bug surfaced live via defang-mvp#3181 against
// pulumi-defang#358: the default "gcp" pattern's lowerPrefix only applies to
// resources with no more specific override, and GCP Compute Engine resources
// (health check, firewall, MIG, instance template) need the "Defang-" prefix
// dropped entirely to stay within the 63-char limit -- see setDefaultStackConfig.
func Test_setDefaultStackConfigGCPComputeOverrides(t *testing.T) {
	config := configMap{}
	setDefaultStackConfig("Defang", config)

	autonamingMap := config["pulumi:autonaming"].Value.(map[string]any)
	providers := autonamingMap["providers"].(map[string]any)
	gcp := providers["gcp"].(map[string]any)
	resources := gcp["resources"].(map[string]any)

	for _, resourceType := range []string{
		"gcp:compute/healthCheck:HealthCheck",
		"gcp:compute/firewall:Firewall",
		"gcp:compute/regionInstanceGroupManager:RegionInstanceGroupManager",
		"gcp:compute/instanceTemplate:InstanceTemplate",
		"gcp:compute/regionBackendService:RegionBackendService",
		"gcp:compute/forwardingRule:ForwardingRule",
	} {
		override, ok := resources[resourceType].(map[string]string)
		if !ok {
			t.Fatalf("missing override for %s", resourceType)
		}
		if override["pattern"] != defaultAutonamingSuffix {
			t.Errorf("%s: pattern = %q, want %q", resourceType, override["pattern"], defaultAutonamingSuffix)
		}
	}
}

// TestStackConfigAzureJobNameFitsLengthLimit guards against
// ContainerAppInvalidName (Container Apps Job names are capped at 32 chars):
// no ${project}/${stack}, and ${name} expands to the one real Job's fixed
// logical name, not an arbitrary/worst-case string.
func TestStackConfigAzureJobNameFitsLengthLimit(t *testing.T) {
	config := configMap{}
	setDefaultStackConfig("Defang", config)

	autonamingMap := config["pulumi:autonaming"].Value.(map[string]any)
	providers := autonamingMap["providers"].(map[string]any)
	azureNative := providers["azure-native"].(map[string]any)
	resources := azureNative["resources"].(map[string]any)

	override, ok := resources["azure-native:app:Job"].(map[string]string)
	if !ok {
		t.Fatal("missing override for azure-native:app:Job")
	}
	pattern := override["pattern"]

	if strings.Contains(pattern, "${project}") || strings.Contains(pattern, "${stack}") {
		t.Errorf("pattern %q must not depend on project/stack length", pattern)
	}
	// Exact match, not just "doesn't contain ${project}/${stack}": guards
	// against ${name} regressing to a literal string, which the length/
	// lowercase checks below wouldn't catch on their own.
	if want := "${name}-${hex(7)}"; pattern != want {
		t.Errorf("pattern = %q, want %q", pattern, want)
	}

	// selfDestructName in cd/program/selfdestruct_azure.go: the only logical
	// name this pattern is ever applied to today. Not importable here (cd's
	// "main" package vs. "program"), so kept in sync by hand.
	const selfDestructName = "defang-self-destruct"
	const hexLen = 7 // matches ${hex(7)} in the pattern; keep in sync if it changes
	hexPlaceholder := strings.Repeat("a", hexLen)

	expanded := strings.NewReplacer(
		"${name}", selfDestructName,
		"${hex(7)}", hexPlaceholder,
	).Replace(pattern)

	if len(expanded) > 32 {
		t.Errorf("pattern %q expands to %q (%d chars), want <= 32", pattern, expanded, len(expanded))
	}
	if expanded != strings.ToLower(expanded) {
		t.Errorf("pattern %q expands to %q, want all-lowercase: Container Apps Job names reject uppercase", pattern, expanded)
	}
}

func TestStackConfigFromEnvAWS(t *testing.T) {
	// Clear ambient env that could pick a second provider or override fallbacks.
	unsetenv(t, "REGION", "GCP_PROJECT", "GCLOUD_PROJECT", "AZURE_SUBSCRIPTION_ID", "PULUMI_BACKEND_URL")

	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_PROFILE", "myprofile")
	t.Setenv("DEFANG_ORG", "testorg")
	t.Setenv("DOMAIN", "example.com")
	t.Setenv("PRIVATE_DOMAIN", "internal.example.com")
	t.Setenv("DELEGATION_SET_ID", "DELEGSET123")
	t.Setenv("CI_REGISTRY_CREDENTIALS_ARN", "arn:aws:secretsmanager:us-east-1:123456789:secret:creds")
	t.Setenv("DEFANG_STATE_URL", "http://example.com/state")

	config := configMap{}
	setDefaultStackConfig("", config)
	err := addStackConfigFromEnv(config)
	if err != nil {
		t.Fatalf("stackConfig() error: %v", err)
	}

	if config["defang:provider"].Value != "aws" {
		t.Errorf("expected provider aws, got %q", config["defang:provider"].Value)
	}
	if config["defang:stateUrl"].Value != "http://example.com/state" {
		t.Errorf("expected stateUrl http://example.com/state, got %q", config["defang:stateUrl"].Value)
	}
	if config["aws:region"].Value != "us-east-1" {
		t.Errorf("expected region us-east-1, got %q", config["aws:region"].Value)
	}
	if config["aws:profile"].Value != "myprofile" {
		t.Errorf("expected profile myprofile, got %q", config["aws:profile"].Value)
	}
	if config["defang:org"].Value != "testorg" {
		t.Errorf("expected org testorg, got %q", config["defang:org"].Value)
	}
	if config["defang:domain"].Value != "example.com" {
		t.Errorf("expected domain example.com, got %q", config["defang:domain"].Value)
	}
	if config["defang-aws:privateDomain"].Value != "internal.example.com" {
		t.Errorf("expected privateDomain, got %q", config["defang-aws:privateDomain"].Value)
	}
	if config["defang-aws:delegationSetId"].Value != "DELEGSET123" {
		t.Errorf("expected delegationSetId, got %q", config["defang-aws:delegationSetId"].Value)
	}
	const wantArn = "arn:aws:secretsmanager:us-east-1:123456789:secret:creds"
	if config["defang-aws:ciRegistryCredentialsArn"].Value != wantArn {
		t.Errorf("expected ciRegistryCredentialsArn, got %q", config["defang-aws:ciRegistryCredentialsArn"].Value)
	}
}

func TestStackConfigFromEnvGCP(t *testing.T) {
	// Clear ambient env that could pick a second provider or override fallbacks.
	unsetenv(t, "REGION", "AWS_REGION", "AZURE_SUBSCRIPTION_ID", "GCLOUD_PROJECT")

	t.Setenv("GCLOUD_PROJECT", "my-gcp-project")
	t.Setenv("GCLOUD_REGION", "us-central1")
	t.Setenv("DEFANG_ORG", "testorg")
	t.Setenv("DOMAIN", "")
	t.Setenv("PRIVATE_DOMAIN", "")
	t.Setenv("DELEGATION_SET_ID", "")
	t.Setenv("CI_REGISTRY_CREDENTIALS_ARN", "")

	config := configMap{}
	setDefaultStackConfig("", config)
	err := addStackConfigFromEnv(config)
	if err != nil {
		t.Fatalf("stackConfig() error: %v", err)
	}

	if config["defang:provider"].Value != "gcp" {
		t.Errorf("expected provider gcp, got %q", config["defang:provider"].Value)
	}
	if config["gcp:project"].Value != "my-gcp-project" {
		t.Errorf("expected gcp:project, got %q", config["gcp:project"].Value)
	}
	if config["gcp:region"].Value != "us-central1" {
		t.Errorf("expected gcp:region, got %q", config["gcp:region"].Value)
	}
	// Optional fields should not be present when empty
	if _, ok := config["defang:domain"]; ok {
		t.Error("defang:domain should not be set when empty")
	}
	if _, ok := config["defang-aws:privateDomain"]; ok {
		t.Error("defang-aws:privateDomain should not be set when empty")
	}
}

// Regression test for a real BYOC failure: Fabric sets the generic REGION env
// var (alongside GCLOUD_REGION) on every GCP build, intending it only as a
// fallback for gcp:region. Before the fix, awsRegion also fell back to that
// same generic `region`, so any GCP build with REGION set was wrongly
// detected as having AWS configured too, and addStackConfigFromEnv failed
// with "conflicting cloud providers configured: [aws gcp]" on every GCP
// deploy.
func TestStackConfigFromEnvGCPWithGenericRegion(t *testing.T) {
	unsetenv(t, "AWS_REGION", "AZURE_SUBSCRIPTION_ID")

	t.Setenv("REGION", "us-central1") // generic region var Fabric sets for GCP builds
	t.Setenv("GCLOUD_PROJECT", "my-gcp-project")
	t.Setenv("GCLOUD_REGION", "us-central1")
	t.Setenv("DEFANG_ORG", "testorg")

	config := configMap{}
	setDefaultStackConfig("", config)
	err := addStackConfigFromEnv(config)
	if err != nil {
		t.Fatalf("stackConfig() error: %v", err)
	}

	if config["defang:provider"].Value != "gcp" {
		t.Errorf("expected provider gcp, got %q", config["defang:provider"].Value)
	}
	if _, ok := config["aws:region"]; ok {
		t.Error("aws:region should not be set on a GCP-only build")
	}
}

func TestStackConfigFromEnvAzure(t *testing.T) {
	// Clear ambient env that could pick a second provider or override fallbacks.
	unsetenv(t, "REGION", "AWS_REGION", "GCP_PROJECT", "GCLOUD_PROJECT")

	t.Setenv("AZURE_SUBSCRIPTION_ID", "sub-123")
	t.Setenv("AZURE_LOCATION", "westus2")
	t.Setenv("DEFANG_ORG", "testorg")
	t.Setenv("DOMAIN", "")
	t.Setenv("PRIVATE_DOMAIN", "")
	t.Setenv("DELEGATION_SET_ID", "")
	t.Setenv("CI_REGISTRY_CREDENTIALS_ARN", "")

	config := configMap{}
	setDefaultStackConfig("", config)
	err := addStackConfigFromEnv(config)
	if err != nil {
		t.Fatalf("stackConfig() error: %v", err)
	}

	if config["defang:provider"].Value != "azure" {
		t.Errorf("expected provider azure, got %q", config["defang:provider"].Value)
	}
	if config["azure-native:location"].Value != "westus2" {
		t.Errorf("expected location westus2, got %q", config["azure-native:location"].Value)
	}
	if config["azure-native:useMsi"].Value != "true" {
		t.Errorf("expected useMsi true, got %q", config["azure-native:useMsi"].Value)
	}
	if config["azure-native:subscriptionId"].Value != "sub-123" {
		t.Errorf("expected subscriptionId, got %q", config["azure-native:subscriptionId"].Value)
	}
}

func Test_parseRecipePulumiConfig(t *testing.T) {
	// Pulumi config from --json export always stringifies integers and booleans
	expectedJson := configMap{
		"defang:string":  configValue{Value: "foo"},
		"defang:string2": configValue{Value: map[string]any{"value": "bar"}},
		"defang:null":    configValue{Value: ""},
		"defang:number":  configValue{Value: "42"},
		"defang:bool":    configValue{Value: "true"},
		"defang:array":   configValue{Value: []any{"a", "b", "c"}},
		"defang:object":  configValue{Value: map[string]any{"nestedString": "nested"}},
		"defang:object2": configValue{Value: map[string]any{"nestedObject": map[string]any{"nested": "nested"}}},
	}

	tests := []struct {
		name         string
		pulumiConfig string
		expected     any
	}{
		{
			name: "from Pulumi stack config YAML",
			pulumiConfig: `# Comments are ignored
config:
  defang:array: ["a", "b", "c"]
  defang:bool: true
  defang:null:
  defang:number: 42
  defang:object:
    nestedString: "nested"
  defang:object2:
    nestedObject:
      nested: "nested"
  defang:string: "foo"
  defang:string2:
    value: "bar"`,
			expected: configMap{
				"defang:string":  configValue{Value: "foo"},
				"defang:string2": configValue{Value: map[string]any{"value": "bar"}},
				"defang:null":    configValue{},
				"defang:number":  configValue{Value: 42},
				"defang:bool":    configValue{Value: true},
				"defang:array":   configValue{Value: []any{"a", "b", "c"}},
				"defang:object":  configValue{Value: map[string]any{"nestedString": "nested"}},
				"defang:object2": configValue{Value: map[string]any{"nestedObject": map[string]any{"nested": "nested"}}},
			},
		},
		{
			name: "from Pulumi stack config JSON, objectValue overrides value",
			pulumiConfig: `{
    "defang:array":{"value":"overridden","objectValue":["a","b","c"],"secret":false},
    "defang:bool":{"value":"true","secret":false},
    "defang:null":{"value":"","secret":false},
    "defang:number":{"value":"42","secret":false},
    "defang:object":{"value":"overridden","objectValue":{"nestedString":"nested"},"secret":false},
    "defang:object2":{"value":"overridden","objectValue":{"nestedObject":{"nested":"nested"}},"secret":false},
    "defang:string":{"value":"foo","secret":false},
    "defang:string2":{"value":"overridden","objectValue":{"value":"bar"},"secret":false}
}`,
			expected: expectedJson,
		},
		{
			name: "from Pulumi stack config JSON with objectValue",
			pulumiConfig: `{
    "defang:array":{"objectValue":["a","b","c"],"secret":false},
    "defang:bool":{"value":"true","secret":false},
    "defang:null":{"value":"","secret":false},
    "defang:number":{"value":"42","secret":false},
    "defang:object":{"objectValue":{"nestedString":"nested"},"secret":false},
    "defang:object2":{"objectValue":{"nestedObject":{"nested":"nested"}},"secret":false},
    "defang:string":{"value":"foo","secret":false},
    "defang:string2":{"objectValue":{"value":"bar"},"secret":false}
}`,
			expected: expectedJson,
		},
		{
			name: "from Pulumi stack config JSON with only value",
			pulumiConfig: `{
    "defang:array":{"value":"[\"a\",\"b\",\"c\"]"},
    "defang:bool":{"value":"true","secret":false},
    "defang:null":{"value":"","secret":false},
    "defang:number":{"value":"42","secret":false},
    "defang:object":{"value":"{\"nestedString\":\"nested\"}"},
    "defang:object2":{"value":"{\"nestedObject\":{\"nested\":\"nested\"}}"},
    "defang:string":{"value":"foo","secret":false},
    "defang:string2":{"value":"{\"value\":\"bar\"}"}
}`,
			expected: configMap{
				"defang:string":  configValue{Value: "foo"},
				"defang:string2": configValue{Value: `{"value":"bar"}`},
				"defang:null":    configValue{Value: ""},
				"defang:number":  configValue{Value: "42"},
				"defang:bool":    configValue{Value: "true"},
				"defang:array":   configValue{Value: `["a","b","c"]`},
				"defang:object":  configValue{Value: `{"nestedString":"nested"}`},
				"defang:object2": configValue{Value: `{"nestedObject":{"nested":"nested"}}`},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := configMap{}
			err := unmarshalRecipe(tt.pulumiConfig, config)
			if err != nil {
				t.Fatalf("unmarshalRecipe() error: %v", err)
			}

			require.Equal(t, tt.expected, config)
		})
	}
}

// TestStackConfigJsonAutonaming guards against the
// "getting autonaming config: ... cannot unmarshal string into Go value of type
// autonaming.autonamingSectionJSON" error. The autonaming engine runs
// ParseAutonamingConfig at the start of every preview/up and requires
// pulumi:autonaming to be stored as a structured object (so v.ToObject()
// returns a map). `pulumi config set-all --json` only stores an object when the
// JSON carries a non-nil "objectValue"; a scalar "value" string fails to parse.
// We deliberately let Pulumi's engine do the unmarshalling so a regression in
// configValue marshaling reproduces that exact error here.
func TestStackConfigJsonAutonaming(t *testing.T) {
	// Clear ambient env that could pick a second provider or override fallbacks.
	unsetenv(t, "REGION", "GCP_PROJECT", "GCLOUD_PROJECT", "AZURE_SUBSCRIPTION_ID", "PULUMI_BACKEND_URL")
	t.Setenv("AWS_REGION", "us-west-2")

	ctx := t.Context()
	workDir := t.TempDir()
	env := map[string]string{
		"PULUMI_BACKEND_URL":       "file://" + workDir, // local backend, no cloud login
		"PULUMI_CONFIG_PASSPHRASE": "test-passphrase",   // for the local secrets provider
	}

	// No-op program: ParseAutonamingConfig runs before any resource, so we don't
	// need to create one to exercise the engine's autonaming parse path.
	program := func(pctx *pulumi.Context) error { return nil }

	ws, err := auto.NewLocalWorkspace(ctx,
		auto.WorkDir(workDir),
		auto.Program(program),
		auto.EnvVars(env),
		auto.Project(workspace.Project{
			Name:    tokens.PackageName(TEST_PROJECT),
			Runtime: workspace.NewProjectRuntimeInfo("go", nil),
		}),
	)
	require.NoError(t, err)

	stack, err := auto.UpsertStack(ctx, "dev", ws)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = stack.Destroy(ctx, optdestroy.Remove()) })

	// Marshal the recipe config exactly as cd does in production...
	recipe := "config:\n  pulumi:autonaming:\n    pattern: \"lio-${name}-${hex(7)}\""
	configJson, err := stackConfigJson(recipe)
	require.NoError(t, err)
	require.NoError(t, stack.SetAllConfigJson(ctx, configJson, nil))

	// ...then let Pulumi's engine parse it. Preview triggers ParseAutonamingConfig;
	// a scalar (string) autonaming value would fail here with the production error.
	_, err = stack.Preview(ctx)
	require.NoError(t, err)
}

func Test_configMap(t *testing.T) {
	config := configMap{
		"defang:array":   configValue{Value: []string{"a", "b", "c"}},
		"defang:bool":    configValue{Value: true},
		"defang:null":    configValue{},
		"defang:number":  configValue{Value: 42},
		"defang:object":  configValue{Value: map[string]string{"nestedString": "nested"}},
		"defang:object2": configValue{Value: map[string]any{"nestedObject": map[string]any{"nested": "nested"}}},
		"defang:string":  configValue{Value: "foo"},
		"defang:string2": configValue{Value: map[string]string{"value": "bar"}},
	}

	const expected = `{
  "defang:array": {
    "objectValue": ["a", "b", "c"],
    "value": "[\"a\",\"b\",\"c\"]"
  },
  "defang:bool": {
    "value": "true"
  },
  "defang:null": {
    "objectValue": null,
    "value": "null"
  },
  "defang:number": {
    "value": "42"
  },
  "defang:object": {
    "objectValue": {
      "nestedString": "nested"
    },
    "value": "{\"nestedString\":\"nested\"}"
  },
  "defang:object2": {
    "objectValue": {
      "nestedObject": {
        "nested": "nested"
      }
    },
    "value": "{\"nestedObject\":{\"nested\":\"nested\"}}"
  },
  "defang:string": {
    "value": "foo"
  },
  "defang:string2": {
    "objectValue": {
      "value": "bar"
    },
    "value": "{\"value\":\"bar\"}"
  }
}`

	configJson, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	require.JSONEq(t, expected, string(configJson))
}

func TestPulumiConfig(t *testing.T) {
	// This test verifies that Pulumi config values can be read from a stack's config and that stack-level config
	// overrides project-level config. This is important because recipes will typically set stack-level config based on
	// the recipe's PulumiConfig, which should override any defaults set at the project level (e.g. by a shared VPC component).
	ctx := t.Context()
	workDir := t.TempDir()
	env := map[string]string{
		"PULUMI_BACKEND_URL":       "file://" + workDir, // local backend, no cloud login
		"PULUMI_CONFIG_PASSPHRASE": "test-passphrase",   // for the local secrets provider
	}

	// Inline program: read the (merged) pulumi:autonaming pattern and export it.
	program := func(pctx *pulumi.Context) error {
		var autonaming struct {
			Pattern string `json:"pattern"`
		}
		if err := config.New(pctx, "pulumi").TryObject("autonaming", &autonaming); err != nil {
			return fmt.Errorf("reading pulumi:autonaming: %w", err)
		}
		pctx.Export("pattern", pulumi.String(autonaming.Pattern))
		return nil
	}

	ws, err := auto.NewLocalWorkspace(ctx,
		auto.WorkDir(workDir),
		auto.Program(program),
		auto.EnvVars(env),
		auto.Project(workspace.Project{
			Name:    tokens.PackageName(TEST_PROJECT),
			Runtime: workspace.NewProjectRuntimeInfo("go", nil),
			// Project-level autonaming: the default a recipe would inherit.
			Config: map[string]workspace.ProjectConfigType{
				"pulumi:autonaming": {Value: map[string]any{"pattern": "PROJECT-${name}"}},
			},
		}),
	)
	require.NoError(t, err)

	const stackName = "dev"
	stack, err := auto.UpsertStack(ctx, stackName, ws)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = stack.Destroy(ctx, optdestroy.Remove()) })

	// Stack-level autonaming: should override the project-level pattern.
	config := configMap{
		"pulumi:autonaming": configValue{
			Value: map[string]any{"pattern": "STACK-${name}"},
		},
	}
	configJson, err := json.Marshal(config)
	require.NoError(t, err)

	err = stack.SetAllConfigJson(ctx, string(configJson), nil)
	require.NoError(t, err)

	res, err := stack.Up(ctx)
	require.NoError(t, err)

	require.Equal(t, "STACK-${name}", res.Outputs["pattern"].Value,
		"stack-level pulumi:autonaming should override the project-level pattern")
}

func unsetenv(t *testing.T, keys ...string) {
	for _, key := range keys {
		if _, ok := os.LookupEnv(key); ok {
			t.Setenv(key, "") // sets up restoration and checks for parallel test interference
			os.Unsetenv(key)
		}
	}
}

// AWS rejects an uppercase physical name for these types. rds/instance was
// missing from the recipe, so it fell back to the capitalised default pattern
// and a real managed-Postgres deploy died with `only lowercase alphanumeric
// characters and hyphens allowed in "identifier"` before any database existed.
func Test_setDefaultStackConfigLowercasesAwsDatabaseNames(t *testing.T) {
	config := configMap{}
	setDefaultStackConfig("Defang", config)

	autonamingMap := config["pulumi:autonaming"].Value.(map[string]any)
	providers := autonamingMap["providers"].(map[string]any)
	resources := providers["aws"].(map[string]any)["resources"].(map[string]any)

	for _, typeToken := range []string{
		"aws:ecr/repository:Repository",
		"aws:elasticache/replicationGroup:ReplicationGroup",
		"aws:elasticache/subnetGroup:SubnetGroup",
		"aws:memorydb/cluster:Cluster",
		"aws:memorydb/parameterGroup:ParameterGroup",
		"aws:memorydb/subnetGroup:SubnetGroup",
		"aws:rds/instance:Instance",
		"aws:rds/subnetGroup:SubnetGroup",
	} {
		entry, ok := resources[typeToken]
		require.True(t, ok, "%s has no autonaming pattern, so it inherits the capitalised default", typeToken)
		pattern := entry.(map[string]string)["pattern"]
		require.Equal(t, strings.ToLower(pattern), pattern,
			"%s must be named in lowercase; AWS rejects the name otherwise", typeToken)
	}
}

func TestScalewayRegistryAutonaming(t *testing.T) {
	config := configMap{}
	setDefaultStackConfig("Defang", config)
	autonaming := config["pulumi:autonaming"].Value.(map[string]any)
	providers := autonaming["providers"].(map[string]any)
	scaleway := providers["scaleway"].(map[string]any)
	resources := scaleway["resources"].(map[string]any)
	registry := resources["scaleway:registry/namespace:Namespace"].(map[string]string)
	require.Equal(t, "defang-${name}-${hex(7)}", registry["pattern"])
}

func TestScalewayStackConfigWithS3Region(t *testing.T) {
	for _, region := range []string{"", "nl-ams"} {
		t.Run("region="+region, func(t *testing.T) {
			unsetenv(t, "REGION", "GCLOUD_PROJECT", "GCP_PROJECT", "AZURE_SUBSCRIPTION_ID",
				"SCW_DEFAULT_REGION", "SCW_DEFAULT_ZONE")
			t.Setenv("AWS_REGION", "fr-par") // The CLI also sets this for Scaleway Object Storage.
			t.Setenv("SCW_DEFAULT_PROJECT_ID", "scaleway-project")
			if region != "" {
				t.Setenv("SCW_DEFAULT_REGION", region)
			}
			cfg := configMap{}
			require.NoError(t, addStackConfigFromEnv(cfg))
			require.Equal(t, "scaleway", cfg["defang:provider"].Value)
			require.Equal(t, "scaleway-project", cfg["scaleway:projectId"].Value)
			wantRegion := region
			if wantRegion == "" {
				wantRegion = "fr-par"
			}
			require.Equal(t, wantRegion, cfg["scaleway:region"].Value)
			require.Equal(t, wantRegion+"-1", cfg["scaleway:zone"].Value)
			require.NotContains(t, cfg, "aws:region")
		})
	}
}

func TestScalewayStackConfigZonePrecedence(t *testing.T) {
	const (
		defaultZone = "nl-ams-1"
		recipeZone  = "nl-ams-2"
	)
	for _, tt := range []struct{ name, recipeZone, envZone, want string }{
		{"default", "", "", defaultZone},
		{"recipe", recipeZone, "", recipeZone},
		{"environment", "", recipeZone, recipeZone},
		{"environment overrides recipe", recipeZone, defaultZone, defaultZone},
	} {
		t.Run(tt.name, func(t *testing.T) {
			unsetenv(t, "GCLOUD_PROJECT", "GCP_PROJECT", "AZURE_SUBSCRIPTION_ID")
			t.Setenv("SCW_DEFAULT_PROJECT_ID", "scaleway-project")
			t.Setenv("SCW_DEFAULT_REGION", "nl-ams")
			t.Setenv("SCW_DEFAULT_ZONE", tt.envZone)
			cfg := configMap{}
			if tt.recipeZone != "" {
				require.NoError(t, unmarshalRecipe("config:\n  scaleway:zone: "+tt.recipeZone, cfg))
			}
			require.NoError(t, addStackConfigFromEnv(cfg))
			require.Equal(t, tt.want, cfg["scaleway:zone"].Value)
		})
	}
}

func TestScalewayStackConfigRegionFromZone(t *testing.T) {
	unsetenv(t, "GCLOUD_PROJECT", "GCP_PROJECT", "AZURE_SUBSCRIPTION_ID", "SCW_DEFAULT_REGION", "SCW_DEFAULT_ZONE")
	t.Setenv("SCW_DEFAULT_PROJECT_ID", "scaleway-project")
	cfg := configMap{}
	require.NoError(t, unmarshalRecipe("config:\n  scaleway:zone: nl-ams-2", cfg))
	require.NoError(t, addStackConfigFromEnv(cfg))
	require.Equal(t, "nl-ams", cfg["scaleway:region"].Value)
	require.Equal(t, "nl-ams-2", cfg["scaleway:zone"].Value)
}

func TestScalewayRecipeRegistryAutonaming(t *testing.T) {
	const globalPattern = "Custom-${name}"
	t.Setenv("SCW_DEFAULT_PROJECT_ID", "test-project")
	for _, tt := range []struct {
		name, recipe, global, registry string
		wantErr                        bool
	}{
		{"empty recipe config", "config: {}", "", scalewayRegistryPattern, false},
		{"legacy global pattern",
			"config:\n  pulumi:autonaming:\n    pattern: Custom-${name}",
			globalPattern, scalewayRegistryPattern, false},
		{"preserve explicit override", `config:
  pulumi:autonaming:
    pattern: Custom-${name}
    providers:
      scaleway:
        resources:
          scaleway:registry/namespace:Namespace:
            pattern: custom-${hex(7)}`, globalPattern, "custom-${hex(7)}", false},
		{"JSON encoded object",
			`{"pulumi:autonaming":{"value":"{\"pattern\":\"Custom-${name}\"}"}}`,
			globalPattern, scalewayRegistryPattern, false},
		{"invalid object", "config:\n  pulumi:autonaming:\n    providers: invalid", "", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			encoded, err := stackConfigJson(tt.recipe)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			var config configMap
			require.NoError(t, json.Unmarshal([]byte(encoded), &config))
			var autonaming map[string]any
			require.NoError(t, json.Unmarshal([]byte(config["pulumi:autonaming"].Value.(string)), &autonaming))
			if tt.global != "" {
				require.Equal(t, tt.global, autonaming["pattern"])
			}
			providers := autonaming["providers"].(map[string]any)
			scaleway := providers["scaleway"].(map[string]any)
			resources := scaleway[autonamingResourcesKey].(map[string]any)
			registry := resources[scalewayRegistryType].(map[string]any)
			require.Equal(t, tt.registry, registry["pattern"])
		})
	}
}

func TestMergeDefaultAutonaming(t *testing.T) {
	unsetenv(t, "DEFANG_PREFIX")
	decode := func(t *testing.T, recipe string) map[string]any {
		t.Helper()
		cfg := configMap{}
		require.NoError(t, unmarshalRecipe(recipe, cfg))
		require.NoError(t, mergeDefaultAutonaming(cfg))
		raw, err := json.Marshal(cfg["pulumi:autonaming"].Value)
		require.NoError(t, err)
		var out map[string]any
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}
	resource := func(a map[string]any, provider, typ string) map[string]any {
		t.Helper()
		return a["providers"].(map[string]any)[provider].(map[string]any)[autonamingResourcesKey].(map[string]any)[typ].(map[string]any)
	}

	t.Run("recipe without autonaming gets the defaults", func(t *testing.T) {
		a := decode(t, "config: {}")
		require.Equal(t, "Defang-"+defaultAutonamingSuffix, a["pattern"])
		require.Equal(t, "defang-${name}-${hex(7)}", resource(a, "scaleway", scalewayRegistryType)["pattern"])
		require.Equal(t, shortAutonamingPattern, resource(a, "azure-native", "azure-native:app:Job")["pattern"])
	})

	t.Run("recipe entries win per resource type, other defaults are kept", func(t *testing.T) {
		a := decode(t, `config:
  pulumi:autonaming:
    pattern: lio-${name}
    providers:
      aws:
        resources:
          aws:ecs/service:Service:
            pattern: custom-${hex(7)}
          aws:s3/bucket:Bucket:
            pattern: bkt-${hex(7)}`)
		require.Equal(t, "lio-${name}", a["pattern"])
		require.Equal(t, "custom-${hex(7)}", resource(a, "aws", "aws:ecs/service:Service")["pattern"])
		require.Equal(t, "bkt-${hex(7)}", resource(a, "aws", "aws:s3/bucket:Bucket")["pattern"])
		require.Equal(t, "${name}-${hex(4)}", resource(a, "aws", "aws:lb/targetGroup:TargetGroup")["pattern"])
		require.Equal(t, shortAutonamingPattern, resource(a, "azure-native", "azure-native:app:Job")["pattern"])
	})

	t.Run("a resource entry replaces the default entry wholesale", func(t *testing.T) {
		a := decode(t, `config:
  pulumi:autonaming:
    providers:
      aws:
        resources:
          aws:ecr/repository:Repository:
            maxLength: 20`)
		require.Equal(t, map[string]any{"maxLength": float64(20)}, resource(a, "aws", "aws:ecr/repository:Repository"))
	})

	t.Run("recipe mode does not inherit a default pattern", func(t *testing.T) {
		a := decode(t, `config:
  pulumi:autonaming:
    mode: verbatim
    providers:
      gcp:
        mode: default`)
		require.Equal(t, "verbatim", a["mode"])
		require.NotContains(t, a, "pattern")
		gcp := a["providers"].(map[string]any)["gcp"].(map[string]any)
		require.Equal(t, "default", gcp["mode"])
		require.NotContains(t, gcp, "pattern")
		// Other providers keep their defaults.
		require.Equal(t, "${name}-${hex(4)}", resource(a, "aws", "aws:lb/targetGroup:TargetGroup")["pattern"])
	})

	t.Run("JSON string value", func(t *testing.T) {
		a := decode(t, `{"pulumi:autonaming":{"value":"{\"pattern\":\"Custom-${name}\"}"}}`)
		require.Equal(t, "Custom-${name}", a["pattern"])
		require.Equal(t, scalewayRegistryPattern, resource(a, "scaleway", scalewayRegistryType)["pattern"])
	})

	t.Run("recipe prefix", func(t *testing.T) {
		a := decode(t, "config:\n  defang:prefix: Acme")
		require.Equal(t, "Acme-"+defaultAutonamingSuffix, a["pattern"])
	})

	t.Run("invalid", func(t *testing.T) {
		for _, recipe := range []string{
			"config:\n  pulumi:autonaming:\n    providers: invalid",
			"config:\n  pulumi:autonaming: 42",
		} {
			cfg := configMap{}
			require.NoError(t, unmarshalRecipe(recipe, cfg))
			require.ErrorIs(t, mergeDefaultAutonaming(cfg), errAutonamingObject)
		}
	})
}
