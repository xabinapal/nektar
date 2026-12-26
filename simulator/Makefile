.DEFAULT_GOAL := help

export GOWORK := off

BUILD_DATE ?= unknown
COMMIT ?= unknown
IMAGE_PLATFORMS ?= linux/amd64
VERSION ?= dev

NAME := nektar-tgw-simulator

.PHONY: help build image clean

help: ## Show simulator commands.
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-12s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build the TGW Simulator.
	@mkdir -p bin
	@CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false \
		-ldflags "-X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(BUILD_DATE)" \
		-o bin/$(NAME) .

image: ## Build and load the local simulator image.
	@docker buildx build --platform "$(IMAGE_PLATFORMS)" \
		--build-arg VERSION="$(VERSION)" --build-arg COMMIT="$(COMMIT)" \
		--build-arg BUILD_DATE="$(BUILD_DATE)" --load -t "$(NAME):$(VERSION)" .

clean: ## Remove the local binary.
	@rm -f bin/$(NAME)
