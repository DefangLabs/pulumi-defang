SHELL=/bin/bash -o pipefail
PROJECT_NAME := Pulumi defang Resource Provider

PACKS           := defang-aws defang-gcp defang-azure defang-scaleway
PROJECT         := github.com/DefangLabs/pulumi-defang
PROVIDER_PATH   := provider

.PHONY: help
help: ## Show this help message
	@grep -hE '^[a-zA-Z0-9_%-]+:.*##' $(MAKEFILE_LIST) \
		| sort \
		| awk -F':|##' '{printf "  \033[36m%-22s\033[0m %s\n", $$1, $$3}'

WORKING_DIR     := $(shell pwd)
TESTPARALLELISM := 4

# Delegate to per-plugin Makefiles
define pack_rule
%_$(1):
	$$(MAKE) -f $(1).mk $$*
endef
$(foreach p,$(PACKS),$(eval $(call pack_rule,$(p))))

# Aggregate targets
.PHONY: provider
provider: $(foreach p,$(PACKS),provider_$(p)) ## Build all provider binaries

.PHONY: schema
schema: $(foreach p,$(PACKS),schema_$(p)) ## Generate OpenAPI schemas

.PHONY: go_sdk
go_sdk: $(foreach p,$(PACKS),go_sdk_$(p))
	@! egrep -r '^type .+Input\w*Input' sdk/v2 || (echo "Error: InputInput types found in Go SDK code" ; false)
	@! egrep -r '^type .+Output\w*Output' sdk/v2 || (echo "Error: OutputOutput types found in Go SDK code" ; false)

.PHONY: nodejs_sdk
nodejs_sdk: $(foreach p,$(PACKS),nodejs_sdk_$(p))

.PHONY: python_sdk
python_sdk: $(foreach p,$(PACKS),python_sdk_$(p))

.PHONY: dotnet_sdk
dotnet_sdk: $(foreach p,$(PACKS),dotnet_sdk_$(p))

.PHONY: sdks
sdks: go_sdk nodejs_sdk python_sdk dotnet_sdk ## Generate all language SDKs

.PHONY: build
build: provider schema sdks ## Full build: provider + schema + sdks

.PHONY: only_build
# Required for the codegen action that runs in pulumi/pulumi
only_build: build

.PHONY: ensure
ensure: ## Run go mod tidy
	find . -name 'go.mod' -execdir go mod tidy \;

# Default `go test` flags are cacheable (every flag is in Go's "cacheable" set:
# -v, -timeout, -parallel). COVER=1 layers in -count=1 -cover plus -coverprofile
# in the test_* recipes, which busts the cache — used by CI and `make coverage`.
COVER ?=
GO_TEST_COVER_FLAGS := $(if $(COVER),-count=1 -cover)
GO_TEST	:= go test -v $(GO_TEST_COVER_FLAGS) -timeout 5m -parallel ${TESTPARALLELISM}

.PHONY: test_provider
test_provider: provider ## Provider tests
	cd tests && ${GO_TEST} $(if $(COVER),-coverprofile=../coverage_tests.out -coverpkg=github.com/DefangLabs/pulumi-defang/provider/...) -short ./... | sed -e 's/\(--- FAIL.*\)/[0;31m\1[0m/g'

.PHONY: test_unit
test_unit: ## Unit tests only
	${GO_TEST} $(if $(COVER),-coverprofile=coverage_provider.out) ./provider/... | sed -e 's/\(--- FAIL.*\)/[0;31m\1[0m/g'

.PHONY: test_cd
test_cd: go_sdk
	cd cd && $(GO_TEST) -race ./... | sed -e 's/\(--- FAIL.*\)/[0;31m\1[0m/g'

.PHONY: integ
integ: ## Run CD integration tests
	cd cd && go test -v -tags=integration | sed -e 's/\(--- FAIL.*\)/[0;31m\1[0m/g'

.PHONY: test
test: test_unit test_provider test_cd ## Run all tests

.PHONY: coverage
coverage:
	$(MAKE) COVER=1 test
	cat coverage_provider.out <(tail -n +2 coverage_tests.out) > coverage.out
	go tool cover -html=coverage.out -o coverage.html
	open coverage.html

.PHONY: version
version: ## Print the current version based on Git tags
	@$(MAKE) --no-print-directory -f defang-aws.mk version

.PHONY: lint
lint: ## Run linter with --fix
	golangci-lint run --fix --timeout 5m ./provider/... ./tests/...

.PHONY: install
install: $(foreach p,$(PACKS),install_$(p)) ## Install providers to $GOPATH/bin

README_SOURCES := examples/aws-nodejs/index.ts examples/aws-python/__main__.py examples/aws-go/main.go examples/aws-dotnet/Program.cs examples/aws-yaml/Pulumi.yaml
README.md: $(README_SOURCES) scripts/check-readme-examples.sh ## Regenerate README.md code blocks from examples/
	scripts/check-readme-examples.sh --update

.PHONY: clean
clean: $(foreach p,$(PACKS),clean_$(p))

.PHONY: release
release: clean build

# Docker images
DOCKER_BUILDX  := docker buildx build
IMAGE_REPO     := defangio/cd-sandbox
CD_VERSION     := $(shell git describe --tags --always --dirty)
PROVIDER_VERSION := $(shell $(MAKE) -s -f defang-aws.mk version)

# The image's Go binaries, built on the host with the same flags as the
# Dockerfile's build-* stages, for `--build-arg BINARIES=prebuilt`. CI builds
# the image this way so the Go build cache survives between runs. Like the
# Dockerfile, cd builds before the providers: all five at once can exhaust a
# 16 GB runner's memory.
IMAGE_ARCH ?= $(shell go env GOARCH)
IMAGE_BIN  := $(WORKING_DIR)/bin/image/$(IMAGE_ARCH)
IMAGE_GO   := CGO_ENABLED=0 GOOS=linux GOARCH=$(IMAGE_ARCH) go build -trimpath -buildvcs=false

.PHONY: image_binaries
image_binaries:
	$(MAKE) image_binary_cd
	$(MAKE) image_binary_providers

.PHONY: image_binary_cd
image_binary_cd:
	cd cd && $(IMAGE_GO) -ldflags="-w -s -X main.version=$(CD_VERSION)" -o $(IMAGE_BIN)/cd .

IMAGE_PROVIDERS := aws gcp azure scaleway
IMAGE_LDFLAGS   := -w -s $(foreach p,$(IMAGE_PROVIDERS),-X github.com/DefangLabs/pulumi-defang/provider/defang$(p).Version=$(PROVIDER_VERSION))

.PHONY: image_binary_providers
image_binary_providers:
	$(IMAGE_GO) -o $(IMAGE_BIN)/ -ldflags="$(IMAGE_LDFLAGS)" $(foreach p,$(IMAGE_PROVIDERS),./provider/cmd/pulumi-resource-defang-$(p))

.PHONY: images
images: image_aws image_gcp image_azure image_scaleway image_all

# Same as image_%, from `make image_binaries` instead of compiling in Docker.
# Passes the same versions to both, so the binaries match their plugin paths.
.PHONY: image_prebuilt_%
image_prebuilt_%: go_sdk image_binaries
	$(DOCKER_BUILDX) $(PUSH) --target $* --build-arg BINARIES=prebuilt \
	  --build-arg CD_VERSION=$(CD_VERSION) --build-arg PROVIDER_VERSION=$(PROVIDER_VERSION) \
	  -t $(IMAGE_REPO):$(CD_VERSION)-$* .

.PHONY: image_%
image_%: go_sdk
	$(DOCKER_BUILDX) $(PUSH) --target $* \
	  --build-arg CD_VERSION=$(CD_VERSION) --build-arg PROVIDER_VERSION=$(PROVIDER_VERSION) \
	  -t $(IMAGE_REPO):$(CD_VERSION)-$* .

.PHONY: push_%
push_%:
	$(MAKE) image_$* PUSH="--push --platform linux/amd64"

.PHONY: install-git-hooks
install-git-hooks: node_modules ## Set up pre-commit and pre-push hooks
	printf "#!/bin/sh\nmake pre-commit" > .git/hooks/pre-commit
	chmod +x .git/hooks/pre-commit
	printf "#!/bin/sh\nmake pre-commit" > .git/hooks/pre-merge-commit
	chmod +x .git/hooks/pre-merge-commit
	printf "#!/bin/sh\nmake -j4 pre-push" > .git/hooks/pre-push
	chmod +x .git/hooks/pre-push

node_modules: package.json
	npm install

# Fast pre-commit: lint-staged runs golangci-lint + go test only for changed providers.
# Shared packages (provider/compose, provider/common) trigger all providers.
.PHONY: pre-commit
pre-commit: ensure node_modules
	npx --no lint-staged

.PHONY: pre-merge-commit
pre-merge-commit: ensure
	@if ! git diff --quiet -- '*go.mod' '*go.sum'; then \
		echo "error: 'make ensure' produced changes; commit the tidied go.mod/go.sum before merging." >&2; \
		git diff --stat -- '*go.mod' '*go.sum' >&2; \
		exit 1; \
	fi

# Full build + test run before push (or for CI).
.PHONY: pre-push
pre-push: provider test image_all
	@if ! git diff --quiet -- sdk/v2/ || ! git diff --cached --quiet -- sdk/v2/; then \
		echo "error: Go SDK has uncommitted changes. Commit sdk/v2/ before pushing." >&2; \
		exit 1; \
	fi

# Generate language examples from YAML sources
# Requires providers to be built first: make install
EXAMPLE_PROVIDERS  := aws gcp azure scaleway
EXAMPLE_LANGUAGES  := go nodejs python dotnet

# Install every provider before generating any example. pulumictl bakes a
# "+dirty" suffix into a provider's version if the git tree isn't clean at
# build time, and generating one provider's examples writes real diffs into
# the tracked examples/ tree — so building providers one-at-a-time,
# interleaved with generation, dirties the tree for every provider after the
# first (aws-then-gcp-then-azure: aws always came out clean, gcp and azure
# always came out "+dirty"). This barrier must be a real prerequisite of
# every generation target, not just a sibling of `examples`, so it also
# holds under `make -j`.
.PHONY: install_example_providers
install_example_providers: $(foreach p,$(EXAMPLE_PROVIDERS),install_defang-$(p))

.PHONY: examples
examples: $(foreach p,$(EXAMPLE_PROVIDERS),gen_examples_$(p)) ## Generate language examples from YAML
	$(MAKE) README.md

define example_target
.PHONY: example_$(1)_$(2)
example_$(1)_$(2): install_example_providers
	cd examples/$(1)-yaml && pulumi convert --language $(2) --generate-only --out ../$(1)-$(2)
endef

$(foreach p,$(EXAMPLE_PROVIDERS),$(foreach l,$(EXAMPLE_LANGUAGES),$(eval $(call example_target,$(p),$(l)))))

define gen_examples_provider_target
.PHONY: gen_examples_$(1)
gen_examples_$(1): $(foreach l,$(EXAMPLE_LANGUAGES),example_$(1)_$(l))
endef

$(foreach p,$(EXAMPLE_PROVIDERS),$(eval $(call gen_examples_provider_target,$(p))))
