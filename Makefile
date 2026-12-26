.DEFAULT_GOAL := help

export GOWORK := off

COMMANDS := controller agent
BINARIES := $(addprefix bin/nektar-,$(COMMANDS))

BUILD_DATE ?= unknown
COMMIT ?= unknown
VERSION ?= dev

BUILDINFO_PACKAGE := github.com/dvzrio/nektar/internal/buildinfo
BUILD_LDFLAGS := -X $(BUILDINFO_PACKAGE).version=$(VERSION) \
	-X $(BUILDINFO_PACKAGE).commit=$(COMMIT) \
	-X $(BUILDINFO_PACKAGE).buildDate=$(BUILD_DATE)
SHA256 := $(shell command -v sha256sum 2>/dev/null || printf 'shasum -a 256')

.PHONY: help build build-controller build-agent clean

help: ## Show the canonical repository commands.
	@awk 'BEGIN {FS = ":.*## "; print "Nektar development commands:"} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-22s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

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

clean: ## Remove local binaries and checksums.
	@rm -f $(BINARIES) $(addsuffix .sha256,$(BINARIES))
