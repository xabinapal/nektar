.DEFAULT_GOAL := help

export GOWORK := off

GO_PACKAGES := ./...
GO_SOURCE_DIRS := api cmd internal tests
CONTROLLER_GEN := sigs.k8s.io/controller-tools/cmd/controller-gen@v0.21.0
SETUP_ENVTEST := sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.3
GOLANGCI_LINT := github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
OSV_SCANNER := github.com/google/osv-scanner/v2/cmd/osv-scanner@v2.7.1
ACTIONLINT := github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
GORELEASER := github.com/goreleaser/goreleaser/v2@v2.20.1
SYFT := github.com/anchore/syft/cmd/syft@v1.57.1

COMMANDS := controller agent
BINARIES := $(addprefix bin/nektar-,$(COMMANDS))

BUILD_DATE ?= unknown
COMMIT ?= unknown
IMAGE_PLATFORMS ?= linux/amd64
IMAGE_BUILD := --target source
VERSION ?= dev

BUILDINFO_PACKAGE := github.com/dvzrio/nektar/internal/buildinfo
BUILD_LDFLAGS := -X $(BUILDINFO_PACKAGE).version=$(VERSION) \
	-X $(BUILDINFO_PACKAGE).commit=$(COMMIT) \
	-X $(BUILDINFO_PACKAGE).buildDate=$(BUILD_DATE)
SHA256 := $(shell command -v sha256sum 2>/dev/null || printf 'shasum -a 256')
RELEASE_DIR := dist/app
RELEASE_BINARIES := $(foreach cmd,$(COMMANDS),$(addprefix $(RELEASE_DIR)/nektar-$(cmd)_$(VERSION)_linux_,amd64 arm64))
RELEASE_ARTIFACTS := $(RELEASE_BINARIES) $(addsuffix .sbom.json,$(RELEASE_BINARIES))

.PHONY: help bootstrap generate generate-check fmt fmt-check lint security module-check
.PHONY: test test-unit test-integration build build-controller build-agent verify ci clean
.PHONY: image image-controller image-agent image-check
.PHONY: chart release-check release-binaries release-snapshot release-checksums release-image-check
.PHONY: dev-up dev-status dev-down test-kind test-reliability

help: ## Show the canonical repository commands.
	@awk 'BEGIN {FS = ":.*## "; print "Nektar development commands:"} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-22s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

bootstrap: ## Check Go and download the locked module dependencies.
	@expected="go$$(awk '/^go / {print $$2}' go.mod)"; actual="$$(go env GOVERSION)"; \
	test "$$actual" = "$$expected" || { echo "$$expected is required (found $$actual)" >&2; exit 1; }
	@go mod download

generate: ## Regenerate Kubernetes deep copies and chart CRDs.
	@go run $(CONTROLLER_GEN) object crd paths=./api/... output:crd:artifacts:config=charts/nektar/crds
	@go tool goimports -w api/v1alpha1/zz_generated.deepcopy.go

generate-check: generate ## Fail when generated sources differ from the committed files.
	@git diff --exit-code HEAD -- api/v1alpha1/zz_generated.deepcopy.go charts/nektar/crds
	@test -z "$$(git ls-files --others --exclude-standard -- api/v1alpha1/zz_generated.deepcopy.go charts/nektar/crds)"

fmt: ## Format Go sources with goimports.
	@go tool goimports -w $(GO_SOURCE_DIRS)

fmt-check: ## Check formatting without modifying files.
	@unformatted="$$(go tool goimports -l $(GO_SOURCE_DIRS))" || exit $$?; \
	test -z "$$unformatted" || { printf 'Run make fmt for:\n%s\n' "$$unformatted" >&2; exit 1; }

lint: ## Run Go linters and workflow validation.
	@go run $(GOLANGCI_LINT) config verify
	@go run $(GOLANGCI_LINT) run $(GO_PACKAGES)
	@go run $(ACTIONLINT)

security: ## Scan Go and module dependencies against OSV.
	@go run $(OSV_SCANNER) scan source --config osv-scanner.toml --no-call-analysis=go --lockfile go.mod

module-check: ## Check module consistency and downloaded dependencies.
	@go mod tidy -diff
	@go mod verify

test: test-unit test-integration ## Run infrastructure-free tests.
test-unit: ## Run package tests with the race detector.
	@go test -race ./api/... ./cmd/... ./internal/...

test-integration: ## Test the API and Linux import boundaries.
	@assets="$$(go run $(SETUP_ENVTEST) use -p path 1.36.2)" && \
		KUBEBUILDER_ASSETS="$$assets" go test -race -count=1 ./tests/integration/...

build: $(addprefix build-,$(COMMANDS)) ## Build Controller and Agent binaries with checksums.

build-controller: bin/nektar-controller.sha256 ## Build the Controller.
build-agent: bin/nektar-agent.sha256 ## Build the Agent.

# Let Go's build cache account for source, target and metadata changes.
.PHONY: $(BINARIES)
$(BINARIES): bin/nektar-%:
	@mkdir -p bin
	@CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false \
		-ldflags "$(BUILD_LDFLAGS)" -o "$@" ./cmd/$*

%.sha256: %
	@cd "$(@D)" && checksum="$$($(SHA256) -- "$(<F)")" && printf '%s\n' "$$checksum" > "$(@F)"

image: $(addprefix image-,$(COMMANDS)) ## Build and load the Controller and Agent images.
image-controller: ## Build the Controller image.
image-agent: ## Build the Agent image.

$(addprefix image-,$(COMMANDS)): image-%:
	@docker buildx build $(IMAGE_BUILD) --platform "$(IMAGE_PLATFORMS)" \
		--build-arg COMMAND="$*" --build-arg VERSION="$(VERSION)" \
		--build-arg COMMIT="$(COMMIT)" --build-arg BUILD_DATE="$(BUILD_DATE)" \
		--load -t "nektar-$*:$(VERSION)" .

image-check: image ## Run the Controller and Agent images and verify their build identities.
	@set -eu; for command in $(COMMANDS); do \
		name="nektar-$$command"; \
		actual="$$(docker run --rm --network none --read-only --platform "$(IMAGE_PLATFORMS)" "$$name:$(VERSION)" --version)"; \
		test "$$actual" = "$$name $(VERSION) commit=$(COMMIT) build_date=$(BUILD_DATE)" || \
			{ echo "Unexpected metadata for $$name: $$actual" >&2; exit 1; }; \
		echo "$$actual"; \
	done

chart: ## Check chart release metadata, lint, render and package the Helm chart.
	@helm lint --strict charts/nektar
	@jq -e '.packages["charts/nektar"]["release-type"] == "helm"' charts/release-please-config.json >/dev/null
	@set -e; version="$$(jq -er '.["charts/nektar"]' charts/release-please-manifest.json)"; \
		metadata="$$(helm show chart charts/nektar)"; \
		echo "$$metadata" | grep -Fxq "version: $$version" || \
			{ echo "Chart version does not match the release manifest" >&2; exit 1; }; \
		if [ "$$version" != 0.0.0 ]; then \
			echo "$$metadata" | awk '/^appVersion: / { ok = $$2 != "" && $$2 != "0.0.0" } END { exit !ok }' || \
				{ echo "Select a compatible appVersion before releasing the chart" >&2; exit 1; }; \
		fi
	@helm template nektar charts/nektar >/dev/null
	@helm package charts/nektar --destination dist/charts

release-check: ## Validate the application release configuration without publishing.
	@go run $(GORELEASER) check
	@jq -e '.packages["."]["release-type"] == "go"' release-please-config.json >/dev/null
	@jq -e '.["."] | type == "string"' release-please-manifest.json >/dev/null

release-binaries: release-check ## Build tagged Linux binaries, SPDX SBOMs and checksums without publishing.
release-snapshot: release-check ## Rehearse the same build without a release tag.

release-binaries release-snapshot:
	@GOBIN="$(CURDIR)/.cache/tools" go install $(SYFT)
	@GORELEASER_CURRENT_TAG="v$$(jq -er '.["."]' release-please-manifest.json)" \
		PATH="$(CURDIR)/.cache/tools:$$PATH" go run $(GORELEASER) release \
		$(if $(filter release-snapshot,$@),--snapshot) --clean --skip=archive,publish
	@jq -es 'length == $(words $(RELEASE_BINARIES)) and all(.[]; .spdxVersion and (.packages | length > 0))' \
		$(RELEASE_DIR)/*.sbom.json >/dev/null
	@$(MAKE) release-checksums VERSION="$$(jq -er .version $(RELEASE_DIR)/metadata.json)"
	@cd $(RELEASE_DIR) && $(SHA256) -c *.sha256

release-checksums: $(addsuffix .sha256,$(RELEASE_ARTIFACTS)) ## Write SHA-256 files for VERSION.

release-image-check: release-snapshot ## Package and run the snapshot binaries without pushing.
	@$(MAKE) image-check IMAGE_BUILD="--target release --build-context binaries=$(RELEASE_DIR)" \
		VERSION="$$(jq -er .version $(RELEASE_DIR)/metadata.json)" COMMIT="$$(git rev-parse HEAD)" \
		BUILD_DATE="$$(TZ=UTC git show -s --date=format-local:%Y-%m-%dT%H:%M:%SZ --format=%cd HEAD)"

verify: fmt-check module-check lint test build ## Check sources, dependencies, tests and builds.

ci: verify security generate-check ## Verify, scan dependencies and check generated files.

clean: ## Remove local binaries and checksums.
	@rm -f $(BINARIES) $(addsuffix .sha256,$(BINARIES))

dev-up: ## Start the local Kind environment.
	@sh dev/cluster.sh up

dev-status: ## Inspect the local Kind environment.
	@sh dev/cluster.sh status

dev-down: ## Remove the local Kind environment.
	@sh dev/cluster.sh down

test-kind: ## Test operator reconciliation and multipath forwarding in Kind.
	@sh dev/cluster.sh test

test-reliability: ## Exercise failure and recovery in a disposable ten-node Kind lab.
	@sh dev/cluster.sh reliability

ACCEPTANCE_TARGETS := acceptance acceptance-up acceptance-status acceptance-deploy acceptance-test \
	acceptance-renew acceptance-down acceptance-list
.PHONY: acceptance-check $(ACCEPTANCE_TARGETS)

acceptance-check: ## Check the AWS harness offline.
	@cd tests/acceptance && uv run --locked ruff format --check .
	@cd tests/acceptance && uv run --locked ruff check .
	@cd tests/acceptance && uv run --locked python -m unittest

acceptance: ## Run and tear down an AWS lab (PLATFORM=kubeadm or eks).
acceptance-up: ## Provision a temporary AWS lab and install the checkout.
acceptance-status: ## Inspect the AWS lab.
acceptance-deploy: ## Rebuild and upgrade Nektar in the running lab.
acceptance-test: ## Verify TGW routes, GRE forwarding and Connect failover.
acceptance-renew: ## Refresh the controller AWS session and roll its pods.
acceptance-down: ## Remove the AWS lab.
acceptance-list: ## Show the AWS lab in the selected account and region.

$(ACCEPTANCE_TARGETS):
	@cd tests/acceptance && uv run --locked python main.py $(patsubst acceptance-%,%,$@)
