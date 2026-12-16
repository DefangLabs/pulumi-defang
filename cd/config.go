package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"go.yaml.in/yaml/v4"
)

func stackConfigJson(recipePulumiConfig string) (string, error) {
	config := configMap{}
	if len(recipePulumiConfig) != 0 {
		// Parse all stack config from the recipe's PulumiConfig field
		if err := unmarshalRecipe(recipePulumiConfig, config); err != nil {
			return "", err
		}
		// Recipes only carry overrides; the default autonaming rules live here.
		if err := mergeDefaultAutonaming(config); err != nil {
			return "", err
		}
	} else {
		// Legacy path: init stack config
		prefix := getenv("DEFANG_PREFIX", "Defang")
		setDefaultStackConfig(prefix, config)
	}
	// For compat, apply any config from env vars on top of the recipe's PulumiConfig.
	// Eventually the CLI can provide all config through the recipe JSON/YAML.
	err := addStackConfigFromEnv(config)
	if err != nil {
		return "", err
	}
	configJson, err := json.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("failed to marshal stack config: %w", err)
	}
	return string(configJson), nil
}

// unmarshalRecipe returns stack config from the recipe's PulumiConfig.
// It accepts either a Pulumi stack settings YAML (everything nested under a
// top-level "config:" key) or the flat JSON emitted by `pulumi config --json`
// (a map of "namespace:key" to a {value: "<string>"} wrapper). Objects and
// arrays are serialized to their compact JSON string form, matching how Pulumi
// stores structured config.
func unmarshalRecipe(recipePulumiConfig string, config configMap) error {
	// JSON is a subset of YAML, so a single YAML decoder handles both formats.
	var root map[string]any
	if err := yaml.Unmarshal([]byte(recipePulumiConfig), &root); err != nil {
		return err
	}

	// Stack settings nest config under "config:"; `pulumi config --json` is flat
	// and wraps each value in a {value: "<string>"} object. We only unwrap in the
	// flat case so a genuine object literal named "value" in stack settings is
	// preserved rather than mistaken for a wrapper.
	section, flat := root, true
	if cfg, ok := root["config"].(map[string]any); ok {
		section, flat = cfg, false
	}

	for key, val := range section {
		if flat {
			if wrapper, ok := val.(map[string]any); ok {
				if v, ok := wrapper["objectValue"]; ok { // pulumi checks objectValue first
					val = v
				} else if v, ok := wrapper["value"]; ok { // pulumi emits "value" for scalar config
					val = v
				}
			}
		}
		config[key] = configValue{Value: val}
	}
	return nil
}

// defaultAutonamingSuffix is the "${project}-${stack}-${name}-${hex(7)}" tail
// shared by most autonaming pattern overrides below; a prefix (bare, or
// lowercased) is prepended where one is still wanted.
const defaultAutonamingSuffix = "${project}-${stack}-${name}-${hex(7)}"

var errAutonamingObject = errors.New("autonaming config entry must be an object")

const scalewayProvider = "scaleway"
const autonamingResourcesKey = "resources"
const scalewayRegistryType = "scaleway:registry/namespace:Namespace"
const scalewayRegistryPattern = "defang-${name}-${hex(7)}"
const shortAutonamingPattern = "${name}-${hex(7)}"

func setDefaultStackConfig(prefix string, config configMap) {
	// defang:prefix holds the bare prefix (e.g. "Defang"); its consumers
	// (common.Prefix, e.g. ProjectResourceGroupName) append their own "-"
	// separator. Store it before we append the hyphen used for the autonaming
	// patterns below, otherwise the separator is doubled (e.g. "Defang--proj").
	config["defang:prefix"] = configValue{Value: prefix}
	config["pulumi:autonaming"] = configValue{Value: defaultAutonaming(prefix)}
}

// defaultAutonaming returns the built-in pulumi:autonaming rules for the bare
// prefix (e.g. "Defang"): the default pattern plus the per-provider and
// per-resource-type overrides for name-length and lowercase limits. They live
// here, next to the code that creates the resources, so a new resource type
// adds its rule without a CLI release; recipes only carry overrides, which
// mergeDefaultAutonaming layers on top of these.
func defaultAutonaming(prefix string) map[string]any {
	if prefix != "" {
		prefix += "-"
	}
	lowerPrefix := strings.ToLower(prefix)
	// Types that reject an uppercase physical name all share this pattern.
	lowercased := map[string]string{"pattern": lowerPrefix + defaultAutonamingSuffix}
	return map[string]any{
		"pattern": prefix + defaultAutonamingSuffix,
		"providers": map[string]any{
			scalewayProvider: map[string]any{
				autonamingResourcesKey: map[string]any{
					scalewayRegistryType: map[string]string{"pattern": scalewayRegistryPattern},
				},
			},
			"aws": map[string]any{
				autonamingResourcesKey: map[string]any{
					"aws:lb/loadBalancer:LoadBalancer": map[string]string{"pattern": "${project}-${stack}-${hex(4)}"},
					"aws:lb/targetGroup:TargetGroup":   map[string]string{"pattern": "${name}-${hex(4)}"},
					// ecs.Service is always scoped to an ecs.Cluster, so the cluster's
					// full prefix already disambiguates it; no need to repeat it here.
					"aws:ecs/service:Service": map[string]string{"pattern": shortAutonamingPattern},
					// Every type below rejects an uppercase physical name, so the
					// prefix is lowercased for them. The databases matter as much
					// as the groups they sit in: a managed Postgres deploy failed
					// with `only lowercase alphanumeric characters and hyphens
					// allowed in "identifier"` because rds/instance was missing
					// here and fell back to the capitalised default pattern.
					"aws:ecr/repository:Repository":                     lowercased,
					"aws:elasticache/replicationGroup:ReplicationGroup": lowercased,
					"aws:elasticache/subnetGroup:SubnetGroup":           lowercased,
					"aws:memorydb/cluster:Cluster":                      lowercased,
					"aws:memorydb/parameterGroup:ParameterGroup":        lowercased,
					"aws:memorydb/subnetGroup:SubnetGroup":              lowercased,
					"aws:rds/instance:Instance":                         lowercased,
					"aws:rds/subnetGroup:SubnetGroup":                   lowercased,
				},
			},
			"azure-native": map[string]any{
				autonamingResourcesKey: map[string]any{
					// ACR registry names must be alphanumeric only (^[a-zA-Z0-9]*$, 5–50 chars).
					// The default pattern includes hyphens from project/stack names, so override it.
					// ${name} is already sanitized to alphanumeric by sanitizeRegistryName() in image.go.
					// ${stack} is safe to include: stacks are lowercase with no hyphens.
					"azure-native:containerregistry:Registry": map[string]string{"pattern": "${name}${stack}${hex(7)}"}, // name = sanitized project name
					// https://learn.microsoft.com/en-us/azure/azure-resource-manager/management/resource-name-rules#microsoftcontainerregistry
					// 5-50	Alphanumerics, hyphens, and underscores
					"azure-native:containerregistry:Task": map[string]string{"pattern": shortAutonamingPattern},
					// Requirements for Container App Environment resource names:
					// Between 2 and 60 characters long.
					// This resource name is not case-sensitive even though it is written as lowercase only in the docs.
					// Numbers and hyphens are also allowed.
					// https://azure.github.io/PSRule.Rules.Azure/en/rules/Azure.ContainerApp.EnvNaming
					"azure-native:app:ManagedEnvironment": map[string]string{"pattern": prefix + "${project}-${stack}-${hex(7)}"},
					// Log Analytics workspace names must be 4–63 chars. The workspace's
					// logical ${name} is the project name, so the default pattern repeats
					// the project twice and overflows on longer names; drop ${name}.
					// https://learn.microsoft.com/en-us/azure/templates/microsoft.operationalinsights/workspaces?pivots=deployment-language-bicep#microsoftoperationalinsightsworkspaces
					"azure-native:operationalinsights:Workspace": map[string]string{"pattern": prefix + "${project}-${stack}-${hex(7)}"},
					// Container Apps Job names must be 2-32 chars, lowercase alphanumeric
					// and hyphens only. ${project}-${stack} overflowed that on a real deploy,
					// so drop them; ${name} is the only Job's fixed 21-char logical name
					// today, so ${name}-${hex(7)} fits -- revisit if a longer-named Job shows up.
					// https://learn.microsoft.com/en-us/rest/api/containerapps/jobs/create-or-update
					"azure-native:app:Job": map[string]string{"pattern": shortAutonamingPattern},
				},
			},
			// Most GCP resources require names matching ^[a-z][-a-z0-9]{0,61}[a-z0-9]$
			// (lowercase only, max 63 chars). The default prefix may contain capitals
			// (e.g. "Defang-"), so force the entire pattern to use the lowercased prefix.
			"gcp": map[string]any{
				"pattern": lowerPrefix + defaultAutonamingSuffix, // TODO: sanitize project name
				autonamingResourcesKey: map[string]any{
					// Service account ID must be between 6 and 30 characters.
					// Service account ID must start with a lower case letter, followed by one or more lower case alphanumerical characters that can be separated by hyphens.
					"gcp:serviceaccount/account:Account": map[string]string{"pattern": "${name}-${hex(4)}"},
					// Cloud Run service name max 49 chars (^[a-z][a-z0-9-]{0,47}[a-z0-9]$).
					// Default prefix-project-stack pattern overflows on longer inputs;
					// drop the prefix to mirror old cloudrunServiceName (49 char budget).
					"gcp:cloudrunv2/service:Service": map[string]string{"pattern": defaultAutonamingSuffix}, // TODO: sanitize project name
					// Memorystore Redis instance ID max 40 chars (^[a-z][a-z0-9-]{0,38}[a-z0-9]$).
					// Drop the prefix to mirror old redisInstanceName (40 char budget).
					"gcp:redis/instance:Instance": map[string]string{"pattern": "${project}-${name}-${hex(7)}"}, // TODO: sanitize project name
					// Compute Engine resource names (health check, firewall, MIG, instance
					// template) are capped at 63 chars, same regex as above. Their logical
					// ${name} already includes the compose service name (and for the health
					// check/firewall, the probed port), so the full default pattern
					// (prefix-project-stack-name-hex7) overflows well before
					// arbitrary-length service names would on their own -- surfaced live via
					// defang-mvp#3181 against pulumi-defang#358. Drop just the prefix, same
					// rationale as CloudRunService above.
					"gcp:compute/healthCheck:HealthCheck": map[string]string{
						"pattern": defaultAutonamingSuffix,
					},
					"gcp:compute/firewall:Firewall": map[string]string{
						"pattern": defaultAutonamingSuffix,
					},
					"gcp:compute/regionInstanceGroupManager:RegionInstanceGroupManager": map[string]string{
						"pattern": defaultAutonamingSuffix,
					},
					"gcp:compute/instanceTemplate:InstanceTemplate": map[string]string{
						"pattern": defaultAutonamingSuffix,
					},
					"gcp:compute/regionBackendService:RegionBackendService": map[string]string{
						"pattern": defaultAutonamingSuffix,
					},
					"gcp:compute/forwardingRule:ForwardingRule": map[string]string{
						"pattern": defaultAutonamingSuffix,
					},
				},
			},
		},
	}
}

// autonamingEntryDepth is how deep a resource-type entry sits in the
// pulumi:autonaming object (root > providers > <provider> > resources >
// <type>). Entries are replaced wholesale, never merged field by field, so a
// user's pattern for a type does not inherit a default's other settings.
const autonamingEntryDepth = 4

// mergeAutonaming layers override on top of base and returns the result.
// Objects merge per key down to autonamingEntryDepth; anything else in
// override replaces what base has.
func mergeAutonaming(base, override map[string]any, depth int) map[string]any {
	merged := make(map[string]any, len(base)+len(override))
	for k, v := range base {
		merged[k] = v
	}
	// Pulumi rejects an autonaming object that has both mode and pattern/enforce
	// ("cannot specify both mode and pattern/enforce"), so a recipe's mode at
	// this scope must not inherit a default pattern.
	if _, hasMode := override["mode"]; hasMode {
		delete(merged, "pattern")
		delete(merged, "enforce")
	}
	for k, v := range override {
		if o, ok := v.(map[string]any); ok && depth+1 < autonamingEntryDepth {
			if b, ok := merged[k].(map[string]any); ok {
				merged[k] = mergeAutonaming(b, o, depth+1)
				continue
			}
		}
		merged[k] = v
	}
	return merged
}

// mergeDefaultAutonaming fills in config["pulumi:autonaming"] from the built-in
// defaults: per provider and per resource type, the recipe's entries win. A
// recipe with no pulumi:autonaming gets the defaults as they are. The prefix is
// the recipe's defang:prefix, else DEFANG_PREFIX, else "Defang".
func mergeDefaultAutonaming(config configMap) error {
	prefix := getenv("DEFANG_PREFIX", "Defang")
	if p, ok := config["defang:prefix"].Value.(string); ok {
		prefix = p
	}
	defaults := defaultAutonaming(prefix)

	value, present := config["pulumi:autonaming"]
	if !present || value.Value == nil {
		config["pulumi:autonaming"] = configValue{Value: defaults}
		return nil
	}
	var override map[string]any
	switch v := value.Value.(type) {
	case map[string]any:
		override = v
	case string: // structured config is also stored as a JSON string
		if err := json.Unmarshal([]byte(v), &override); err != nil {
			return fmt.Errorf("reading autonaming config: %w", err)
		}
	default:
		return fmt.Errorf("autonaming config: %w", errAutonamingObject)
	}
	for _, key := range []string{"providers"} {
		if child, exists := override[key]; exists {
			if _, ok := child.(map[string]any); !ok {
				return fmt.Errorf("autonaming config %q: %w", key, errAutonamingObject)
			}
		}
	}
	value.Value = mergeAutonaming(defaults, override, 0)
	config["pulumi:autonaming"] = value
	return nil
}

// addStackConfigFromEnv adds any stack config from legacy environment variables.
func addStackConfigFromEnv(config configMap) error {
	region := os.Getenv("REGION")
	awsProfile := os.Getenv("AWS_PROFILE") // AWS only
	// AWS only. No fallback to the generic `region`: real AWS builds always
	// have AWS_REGION set (CodeBuild injects it automatically), so falling
	// back here only causes false-positive AWS detection on GCP/Azure builds
	// that pass the generic REGION var for their own region fallback below —
	// this is exactly what "conflicting cloud providers configured" fired on.
	awsRegion := os.Getenv("AWS_REGION")
	scwProject := os.Getenv("SCW_DEFAULT_PROJECT_ID")
	scwRegion := getenv("SCW_DEFAULT_REGION", "fr-par")
	azureLocation := getenv("AZURE_LOCATION", region)         // Azure only
	azureSubscriptionId := os.Getenv("AZURE_SUBSCRIPTION_ID") // Azure only; the project RG and Key Vault names are derived from (project, stack, location) and (subscription, RG) respectively — see provider/defangazure/azure/azure.go
	cdImage := os.Getenv("DEFANG_CD_IMAGE")                   // GCP only; for cleanup
	delegationSetId := os.Getenv("DELEGATION_SET_ID")         // AWS only
	domain := os.Getenv("DOMAIN")
	org := getenv("DEFANG_ORG", "defang")
	etag := getenv("DEFANG_ETAG", org)
	gcpProject := getenv("GCLOUD_PROJECT", os.Getenv("GCP_PROJECT")) // GCP only; keep GCP_PROJECT for old CLI compat
	gcpRegion := getenv("GCLOUD_REGION", region)                     // GCP only
	privateDomain := os.Getenv("PRIVATE_DOMAIN")                     // AWS only
	registryCredsArn := os.Getenv("CI_REGISTRY_CREDENTIALS_ARN")     // AWS only
	stateUrl := getenv("DEFANG_STATE_URL", os.Getenv("PULUMI_BACKEND_URL"))

	// Defang program config
	config["defang:cdImage"] = configValue{Value: cdImage}
	config["defang:etag"] = configValue{Value: etag} // deployment ID; recorded in state, surfaced in tags/env
	config["defang:org"] = configValue{Value: org}
	config["defang:stateUrl"] = configValue{Value: stateUrl}
	config["defang:version"] = configValue{Value: version}

	// Cloud provider config read by the explicit providers in the program
	var providers []string
	// Scaleway sets AWS_REGION for its S3-compatible state backend.
	if scwProject != "" {
		providers = append(providers, scalewayProvider)
		config["scaleway:projectId"] = configValue{Value: scwProject}
		if zone := os.Getenv("SCW_DEFAULT_ZONE"); zone != "" {
			config["scaleway:zone"] = configValue{Value: zone}
		}
		// An explicit zone implies its region unless the region is set too.
		if _, ok := os.LookupEnv("SCW_DEFAULT_REGION"); !ok {
			if zone, _ := config["scaleway:zone"].Value.(string); zone != "" {
				if i := strings.LastIndex(zone, "-"); i > 0 {
					scwRegion = zone[:i]
				}
			}
		}
		config["scaleway:region"] = configValue{Value: scwRegion}
		if _, configured := config["scaleway:zone"]; !configured {
			config["scaleway:zone"] = configValue{Value: scwRegion + "-1"}
		}
	} else if awsRegion != "" {
		providers = append(providers, "aws")
		config["aws:region"] = configValue{Value: awsRegion}
		if awsProfile != "" {
			config["aws:profile"] = configValue{Value: awsProfile}
		}
		if privateDomain != "" {
			config["defang-aws:privateDomain"] = configValue{Value: privateDomain}
		}
		if delegationSetId != "" {
			config["defang-aws:delegationSetId"] = configValue{Value: delegationSetId}
		}
		if registryCredsArn != "" {
			config["defang-aws:ciRegistryCredentialsArn"] = configValue{Value: registryCredsArn}
		}
	}

	if gcpProject != "" {
		providers = append(providers, "gcp")
		config["gcp:project"] = configValue{Value: gcpProject}
		if gcpRegion != "" {
			config["gcp:region"] = configValue{Value: gcpRegion}
		}
		// TODO: configure label-logger
	}

	if azureSubscriptionId != "" {
		providers = append(providers, "azure")
		config["azure-native:subscriptionId"] = configValue{Value: azureSubscriptionId}
		if azureLocation != "" {
			config["azure-native:location"] = configValue{Value: azureLocation}
		}
		config["azure-native:useMsi"] = configValue{Value: "true"}
		// The project RG name and Key Vault name are derived deterministically
		// from (project, stack, location) and (subscription, RG) respectively
		// inside the provider — matching the CLI's conventions. No need to
		// pass them through as stack config or env vars.
	}

	if len(providers) == 0 {
		return &usageError{msg: "no cloud provider configured: set AWS_REGION, GCLOUD_PROJECT, " +
			"AZURE_SUBSCRIPTION_ID, or SCW_DEFAULT_PROJECT_ID environment variable"}
	} else if len(providers) > 1 {
		return &usageError{msg: fmt.Sprintf("conflicting cloud providers configured: %v", providers)}
	}
	config["defang:provider"] = configValue{Value: providers[0]}

	// Defang recipe config
	if domain != "" {
		config["defang:domain"] = configValue{Value: domain}
	}
	// Self-destruct TTL: the deployment schedules its own `down` at
	// deploy time + TTL. Set per stack (stack file or `--ttl`), never in the
	// compose file. Parsed and enforced by the program (see program.parseTTL).
	if ttl := os.Getenv("DEFANG_TTL"); ttl != "" {
		config["defang:ttl"] = configValue{Value: ttl}
	}
	return nil
}

// configMap is like auto.ConfigMap but with our own `configValue` struct type.
type configMap map[string]configValue

// configValue wraps any config value and implements custom JSON marshaling to
// match how Pulumi's CLI emits config in `pulumi config --json`, which writes
// a "value" field (string) for scalar values and an optional "objectValue"
// field (JSON object) for structured values like objects and arrays.
type configValue struct {
	Value any
}

func (c configValue) MarshalJSON() ([]byte, error) {
	switch v := c.Value.(type) {
	case string, float32, float64, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64:
		// scalar values are stored as strings in Pulumi config
		return json.Marshal(map[string]any{"value": fmt.Sprint(v)})
	default:
		// objects and arrays are stored as JSON strings in Pulumi config, but also include the original value
		value, err := json.Marshal(c.Value)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"value": string(value), "objectValue": json.RawMessage(value)})
	}
}
