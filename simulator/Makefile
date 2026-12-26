.DEFAULT_GOAL := help

export GOWORK := off

BUILD_DATE ?= unknown
COMMIT ?= unknown
VERSION ?= dev

NAME := nektar-tgw-simulator

.PHONY: help build clean

help: ## Show simulator commands.
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-12s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build the TGW Simulator.
	@mkdir -p bin
	@CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false \
		-ldflags "-X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(BUILD_DATE)" \
		-o bin/$(NAME) .

clean: ## Remove the local binary.
	@rm -f bin/$(NAME)
