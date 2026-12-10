package azure

// Managed models on Azure, end to end through the Project component: the
// Compose payload a CLI uploads, the recipe in stack config, the
// ModelSelection resolved against the AI Foundry account's model list, the
// Foundry deployments created from it, and the literal model names the
// Container Apps receive.

import (
	"context"
	"maps"
	"slices"
	"sync"
	"testing"

	p "github.com/pulumi/pulumi-go-provider"
	"github.com/pulumi/pulumi-go-provider/integration"
	"github.com/pulumi/pulumi/sdk/v3/go/property"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DefangLabs/pulumi-defang/provider/common"
	azureprov "github.com/DefangLabs/pulumi-defang/provider/defangazure/azure"
	"github.com/DefangLabs/pulumi-defang/provider/modelselect"
	"github.com/DefangLabs/pulumi-defang/tests/testutil"
)

const foundryAccountID = "/subscriptions/sub-1/resourceGroups/rg-1/providers/" +
	"Microsoft.CognitiveServices/accounts/acct-1"

const (
	generallyAvailable = "GenerallyAvailable"
	foundryAccountType = "azure-native:cognitiveservices:Account"
)

var foundryCatalog = []azureprov.AvailableModel{
	{Name: "gpt-4o", Format: "OpenAI", Version: "2024-11-20", LifecycleStatus: "Deprecating", SKUs: []string{"Standard"}},
	{Name: "gpt-4.1", Format: "OpenAI", Version: "2025-04-14", LifecycleStatus: generallyAvailable,
		SKUs: []string{"Standard"}, Capabilities: map[string]string{"chatCompletion": "true"}},
	{Name: "gpt-5.1", Format: "OpenAI", Version: "2025-11-13", LifecycleStatus: "Preview",
		SKUs: []string{"GlobalStandard"}, Capabilities: map[string]string{"chatCompletion": "true"}},
	{Name: "Phi-4", Format: "Microsoft", Version: "9", LifecycleStatus: generallyAvailable,
		SKUs: []string{"GlobalStandard"}},
	{Name: "Phi-4", Format: "Microsoft", Version: "10", LifecycleStatus: generallyAvailable,
		SKUs: []string{"GlobalStandard"}},
	{Name: "text-embedding-3-small", Format: "OpenAI", Version: "1", LifecycleStatus: generallyAvailable,
		SKUs: []string{"Standard"}, Capabilities: map[string]string{"embeddings": "true"}},
}

// foundryList serves foundryCatalog for the test account.
func foundryList(t *testing.T) func(context.Context, string, string, string) ([]azureprov.AvailableModel, error) {
	t.Helper()
	return func(_ context.Context, sub, rg, acct string) ([]azureprov.AvailableModel, error) {
		assert.Equal(t, []string{"sub-1", "rg-1", "acct-1"}, []string{sub, rg, acct})
		return foundryCatalog, nil
	}
}

// deployment is the model of a Foundry deployment.
type deployment struct{ model, version, format, sku string }

type azureModelRun struct {
	selections  *testutil.ModelSelections
	deployments map[string]property.Map // deployment name → inputs
	registered  int                     // Deployment registrations, repeats included
	listed      int                     // account catalog listings
	apps        map[string]property.Map // container app → inputs
}

func (r *azureModelRun) deployed(t *testing.T, name string) deployment {
	t.Helper()
	d, ok := r.deployments[name]
	require.True(t, ok, "no Foundry deployment %q", name)
	m := d.Get("properties").AsMap().Get("model").AsMap()
	return deployment{
		model:   m.Get("name").AsString(),
		version: m.Get("version").AsString(),
		format:  m.Get("format").AsString(),
		sku:     d.Get("sku").AsMap().Get("name").AsString(),
	}
}

func (r *azureModelRun) env(t *testing.T, app string) map[string]string {
	t.Helper()
	inputs, ok := r.apps[app]
	require.True(t, ok, "no container app %q", app)
	out := map[string]string{}
	containers := inputs.Get("template").AsMap().Get("containers").AsArray()
	for _, e := range containers.Get(0).AsMap().Get("env").AsArray().All() {
		m := e.AsMap()
		if v := m.Get("value"); v.IsString() {
			out[m.Get("name").AsString()] = v.AsString()
		}
	}
	return out
}

func constructAzureModels(t *testing.T, payload, recipe string) *azureModelRun {
	t.Helper()
	return redeployAzureModels(t, payload, recipe, foundryCatalog, nil)
}

// redeployAzureModels constructs payload against catalog; selections in
// prior, the state of an earlier deployment, are updated instead of created.
func redeployAzureModels(
	t *testing.T, payload, recipe string, catalog []azureprov.AvailableModel,
	prior map[string]common.ModelSelectionState,
) *azureModelRun {
	t.Helper()
	run, err := deployAzureModels(t, testutil.ComposeInputs(t, payload), recipe, catalog, prior)
	require.NoError(t, err)
	return run
}

// deployAzureModels constructs the project inputs against catalog and returns
// the construction error.
func deployAzureModels(
	t *testing.T, inputs property.Map, recipe string, catalog []azureprov.AvailableModel,
	prior map[string]common.ModelSelectionState,
) (*azureModelRun, error) {
	t.Helper()

	run := &azureModelRun{deployments: map[string]property.Map{}, apps: map[string]property.Map{}}
	run.selections = &testutil.ModelSelections{Prior: prior, Selector: modelselect.ModelSelector{
		Cloud: azureprov.ModelCloud,
		Resolver: &azureprov.FoundryResolver{
			List: func(_ context.Context, sub, rg, acct string) ([]azureprov.AvailableModel, error) {
				assert.Equal(t, []string{"sub-1", "rg-1", "acct-1"}, []string{sub, rg, acct})
				run.listed++
				return catalog, nil
			},
		},
		ScopeRequired: true,
	}}
	var mu sync.Mutex
	mock := &integration.MockResourceMonitor{
		NewResourceF: func(args integration.MockResourceArgs) (string, property.Map, error) {
			if out, ok, err := run.selections.Handle(args); ok {
				return args.Name, out, err
			}
			mu.Lock()
			defer mu.Unlock()
			if args.TypeToken == foundryAccountType {
				return foundryAccountID, args.Inputs, nil
			}
			if args.TypeToken == "azure-native:cognitiveservices:Deployment" {
				run.deployments[args.Inputs.Get("deploymentName").AsString()] = args.Inputs
				run.registered++
			}
			if args.TypeToken == "azure-native:app:ContainerApp" {
				run.apps[args.Name] = args.Inputs
			}
			return args.Name, args.Inputs, nil
		},
	}
	config := testutil.StackConfig()
	if recipe != "" {
		config = testutil.StackConfig("defang-azure:models", recipe)
	}
	server := testutil.MakeAzureTestServer(integration.WithMocks(mock))
	_, err := server.Construct(p.ConstructRequest{
		Urn:    testutil.AzureURN("Project"),
		Config: config,
		Inputs: inputs,
	})
	return run, err
}

func TestAzureModelRequestsFromCLIPayload(t *testing.T) {
	// The shared payload's "exact" service asks for a Bedrock ID; on Azure a
	// recipe key of that name maps it to a model the account offers.
	run := constructAzureModels(t, testutil.ModelFixture(t, "azure.yaml"), `{
		"chat-large": [{"model": "Phi-4"}],
		"embedding-default": [{"model": "text-embedding-3-small", "format": "OpenAI", "version": "1"}],
		"us.amazon.nova-2-lite-v1:0": [{"model": "gpt-4.1", "role": "chat"}]
	}`)

	// chat-default: the compatibility list, skipping the deprecating gpt-4o;
	// a preview gpt-5.1 is still eligible for the built-in default as before.
	assert.Equal(t, deployment{"gpt-5.1", "2025-11-13", "OpenAI", "GlobalStandard"}, run.deployed(t, "chat-default"))

	// chat-large has its own recipe entry; revision 10 is newer than 9.
	assert.Equal(t, deployment{"Phi-4", "10", "Microsoft", "GlobalStandard"}, run.deployed(t, "chat-large"))

	// A pinned version is deployed exactly.
	assert.Equal(t, deployment{"text-embedding-3-small", "1", "OpenAI", "Standard"}, run.deployed(t, "embedding-default"))
	assert.Equal(t, common.ModelRoleEmbedding, run.selections.Selected["embedding-default"].SelectedRole)

	// The literal model name applications send is the deployment name.
	app := run.env(t, "app")
	assert.Equal(t, "chat-default", app["CHAT_MODEL"])
	assert.Equal(t, "embedding-default", app["EMBED_MODEL_NAME"])
	assert.Equal(t, "https://proxy.example/v1/", app["CHAT_URL"], "explicit endpoint override kept")
	worker := run.env(t, "worker")
	assert.Equal(t, "chat-default", worker["WORKER_CHAT_MODEL"])
	assert.Equal(t, "my-pinned-name", worker["LARGE_MODEL"], "explicit model override kept")
	assert.Equal(t, "us.amazon.nova-2-lite-v1:0", worker["EXACT_MODEL"])
	assert.Equal(t, "gpt-4.1", run.deployed(t, "us.amazon.nova-2-lite-v1:0").model)
}

func TestAzureUnavailableModelNamesTheFix(t *testing.T) {
	server := testutil.MakeAzureTestServer(integration.WithMocks(&integration.MockResourceMonitor{
		NewResourceF: func(args integration.MockResourceArgs) (string, property.Map, error) {
			selections := &testutil.ModelSelections{Selector: modelselect.ModelSelector{
				Cloud: azureprov.ModelCloud, ScopeRequired: true,
				Resolver: &azureprov.FoundryResolver{List: foundryList(t)},
			}}
			if out, ok, err := selections.Handle(args); ok {
				return args.Name, out, err
			}
			if args.TypeToken == foundryAccountType {
				return foundryAccountID, args.Inputs, nil
			}
			return args.Name, args.Inputs, nil
		},
	}))
	_, err := server.Construct(p.ConstructRequest{
		Urn:    testutil.AzureURN("Project"),
		Inputs: testutil.ComposeInputs(t, testutil.ModelFixture(t, "azure.yaml")),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "us.amazon.nova-2-lite-v1:0 is not offered by this account")
	assert.Contains(t, err.Error(), "defang-azure:models.us.amazon.nova-2-lite-v1:0")
}

func TestAzureNativeModelNameIsHonored(t *testing.T) {
	// A Compose model name is deployed as that model, never replaced by a
	// role default chosen from a substring of the name.
	payload := `
services:
  app:
    image: app
    ports: [{mode: ingress, target: 8080}]
    environment: {PHI_MODEL: Phi-4, PHI_URL: "http://phi:4000/v1/"}
    models: {phi: {model_var: PHI_MODEL, endpoint_var: PHI_URL}}
  phi:
    image: litellm/litellm:v1.92.0
    ports: [{mode: host, target: 4000, protocol: tcp}]
    x-defang-llm: true
models:
  phi:
    model: Phi-4
`
	run := constructAzureModels(t, payload, "")
	assert.Equal(t, deployment{"Phi-4", "10", "Microsoft", "GlobalStandard"}, run.deployed(t, "Phi-4"))
	assert.Equal(t, "Phi-4", run.env(t, "app")["PHI_MODEL"])
	assert.Equal(t, common.ModelSourceNative, run.selections.Inputs["Phi-4"].Source)
}

func TestAzureRepeatedRequestSharesADeployment(t *testing.T) {
	// Two Compose models with the same request: applications of both send
	// "chat-default", so one deployment and one selection serve them.
	payload := `
services:
  app:
    image: app
    ports: [{mode: ingress, target: 8080}]
    environment: {A_MODEL: chat-default, A_URL: "http://primary:4000/v1/", B_MODEL: chat-default}
    models:
      primary: {model_var: A_MODEL, endpoint_var: A_URL}
      secondary: {model_var: B_MODEL}
  primary:
    image: litellm/litellm:v1.92.0
    ports: [{mode: host, target: 4000, protocol: tcp}]
    x-defang-llm: true
  secondary:
    image: litellm/litellm:v1.92.0
    ports: [{mode: host, target: 4000, protocol: tcp}]
    x-defang-llm: true
models:
  primary:
    model: ai/chat-default
  secondary:
    model: chat-default
`
	// Before "primary" existed, "secondary" alone had the same selection: an
	// earlier-sorting service joining it does not replace the selection.
	alone := `
services:
  app:
    image: app
    ports: [{mode: ingress, target: 8080}]
    environment: {B_MODEL: chat-default}
    models: {secondary: {model_var: B_MODEL}}
  secondary:
    image: litellm/litellm:v1.92.0
    ports: [{mode: host, target: 4000, protocol: tcp}]
    x-defang-llm: true
models:
  secondary:
    model: chat-default
`
	before := constructAzureModels(t, alone, "")
	assert.Equal(t, []string{"chat-default"}, slices.Collect(maps.Keys(before.selections.Selected)))
	assert.Equal(t, "2025-11-13", before.deployed(t, "chat-default").version)

	// A newer revision appears, then "primary", which sorts first, joins: the
	// shared selection is the same resource and keeps its target unread.
	newer := append(slices.Clone(foundryCatalog), azureprov.AvailableModel{
		Name: "gpt-5.1", Format: "OpenAI", Version: "2026-02-01", LifecycleStatus: generallyAvailable,
		SKUs: []string{"GlobalStandard"}, Capabilities: map[string]string{"chatCompletion": "true"},
	})
	run := redeployAzureModels(t, payload, "", newer, before.selections.State)
	assert.Equal(t, 0, run.listed, "unchanged selection inputs never list the catalog")
	assert.Equal(t, 1, run.registered, "one Foundry deployment for a repeated request")
	assert.Equal(t, deployment{"gpt-5.1", "2025-11-13", "OpenAI", "GlobalStandard"}, run.deployed(t, "chat-default"))

	// Without the earlier state the new revision would be chosen.
	fresh := redeployAzureModels(t, payload, "", newer, nil)
	assert.Equal(t, "2026-02-01", fresh.deployed(t, "chat-default").version)
	// One selection, named after the deployment rather than a service, decides
	// the model, so adding or removing a service sharing it never replaces it.
	assert.Equal(t, []string{"chat-default"}, slices.Collect(maps.Keys(run.selections.Selected)))
}

func TestAzureLegacyCLIPayload(t *testing.T) {
	// Older CLIs sent the bare alias; the alias is recovered and resolved
	// through the recipe, and the deployment name is unchanged.
	run := constructAzureModels(t, testutil.ModelFixture(t, "legacy-azure.yaml"),
		`{"chat-default": [{"model": "gpt-4.1", "format": "OpenAI"}]}`)
	assert.Equal(t, "gpt-4.1", run.deployed(t, "chat-default").model)
	assert.Equal(t, "text-embedding-3-small", run.deployed(t, "embedding-default").model,
		"embedding is never guessed from a substring")
	assert.Equal(t, "chat-default", run.env(t, "app")["CHAT_MODEL"])
}

// withSeed gives Compose model name the seed the CD sends for a model whose
// request changed: a deployed model with no known target.
func withSeed(inputs property.Map, name string) property.Map {
	models := inputs.Get("models").AsMap()
	model := models.Get(name).AsMap().Set("seed",
		property.New(property.NewMap(map[string]property.Value{"existed": property.New(true)})))
	return inputs.Set("models", property.New(models.Set(name, property.New(model))))
}

func TestAzureRequestChangeOntoASharedDeployment(t *testing.T) {
	// "primary" deploys the unpinned embedding request "shared"; "secondary"
	// then changes its request to "shared" and joins that existing selection.
	payload := func(secondary string) string {
		return `
services:
  app:
    image: app
    ports: [{mode: ingress, target: 8080}]
    environment: {A_MODEL: shared, B_MODEL: ` + secondary + `}
    models:
      primary: {model_var: A_MODEL}
      secondary: {model_var: B_MODEL}
  primary:
    image: litellm/litellm:v1.92.0
    ports: [{mode: host, target: 4000, protocol: tcp}]
    x-defang-llm: true
  secondary:
    image: litellm/litellm:v1.92.0
    ports: [{mode: host, target: 4000, protocol: tcp}]
    x-defang-llm: true
models:
  primary:
    model: shared
  secondary:
    model: ` + secondary + `
`
	}
	const floating = `{"shared": [{"model": "text-embedding-3-small", "format": "OpenAI"}],
		"embed-old": [{"model": "text-embedding-3-small", "format": "OpenAI", "version": "1"}]}`
	before := redeployAzureModels(t, payload("embed-old"), floating, foundryCatalog, nil)
	require.Contains(t, before.selections.Selected, "shared")
	prior := before.selections.State

	t.Run("unpinned-request-is-refused", func(t *testing.T) {
		_, err := deployAzureModels(t, withSeed(testutil.ComposeInputs(t, payload("shared")), "secondary"),
			floating, foundryCatalog, prior)
		require.ErrorContains(t, err, common.ErrEmbeddingMigration.Error())
	})
	t.Run("unchanged-requests-deploy", func(t *testing.T) {
		// Without the CD's seed, nothing changed request: "secondary" has used
		// "shared" before.
		_, err := deployAzureModels(t, testutil.ComposeInputs(t, payload("shared")), floating, foundryCatalog, prior)
		require.NoError(t, err)
	})
	t.Run("exact-request-switches", func(t *testing.T) {
		const pinned = `{"shared": [{"model": "text-embedding-3-small", "format": "OpenAI", "version": "1"}],
			"embed-old": [{"model": "text-embedding-3-small", "format": "OpenAI", "version": "1"}]}`
		_, err := deployAzureModels(t, withSeed(testutil.ComposeInputs(t, payload("shared")), "secondary"),
			pinned, foundryCatalog, prior)
		require.NoError(t, err)
	})
}
