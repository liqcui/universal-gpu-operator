# Universal GPU Operator
#
# Two targets matter: `verify` (the gate — run this before trusting anything here)
# and `image` (what a release runs). Everything else is convenience.

VERSION        ?= v0.1.0
GIT_COMMIT     ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_DATE     ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
IMAGE_REGISTRY ?= harbor.isuanova.com/suanova
OPERATOR_IMAGE ?= $(IMAGE_REGISTRY)/universal-gpu-operator
AGENT_IMAGE    ?= $(IMAGE_REGISTRY)/accelerator-agent

PKG := github.com/liqcui/universal-gpu-operator

LDFLAGS := -s -w \
	-X $(PKG)/internal/version.Version=$(VERSION) \
	-X $(PKG)/internal/version.Commit=$(GIT_COMMIT) \
	-X $(PKG)/internal/version.BuildDate=$(BUILD_DATE)

GOFILES := $(shell find . -name '*.go' -not -path './vendor/*')

.PHONY: all
all: verify build

## verify: the gate. Fails loudly on the three things that actually break builds.
.PHONY: verify
verify: fmt vet test build
	@echo "verify: ok"

.PHONY: fmt
fmt:
	@gofmt -l -w $(GOFILES)
	@test -z "$$(gofmt -l $(GOFILES))" || (echo "gofmt found unformatted files" && exit 1)

.PHONY: vet
vet:
	go vet ./...

.PHONY: test
test:
	go test ./... -race -count=1

.PHONY: build
build:
	CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags '$(LDFLAGS)' \
		-o bin/universal-gpu-operator ./cmd/manager
	CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags '$(LDFLAGS)' \
		-o bin/accelerator-agent ./cmd/agent

.PHONY: tidy
tidy:
	go mod tidy

# CRDs and RBAC are checked in. Regenerate only when the API types or the
# kubebuilder markers change, then diff the result — an unexplained diff means a
# marker was edited by hand and the checked-in YAML no longer matches the types.
.PHONY: manifests
manifests:
	controller-gen crd paths=./api/... output:crd:dir=deploy/crd
	controller-gen rbac:roleName=accelerator-operator paths=./internal/controller/... \
		output:rbac:dir=deploy/rbac

## vendor-coverage: proves that adding a vendor did not leak into core code.
# The core packages must not import any adapter package; only pkg/vendor/all may.
.PHONY: vendor-coverage
vendor-coverage:
	@bad=$$(go list -deps ./pkg/agent ./internal/controller ./pkg/deviceplugin \
		| grep 'pkg/vendor/vendors/' || true); \
	if [ -n "$$bad" ]; then echo "vendor package imported by core code:"; echo "$$bad"; exit 1; fi; \
	echo "vendor-coverage: ok (adapters only reachable via pkg/vendor/all)"

.PHONY: image
image: build
	docker build -f Dockerfile.operator -t $(OPERATOR_IMAGE):$(VERSION) .
	docker build -f Dockerfile.agent    -t $(AGENT_IMAGE):$(VERSION) .

.PHONY: push
push:
	docker push $(OPERATOR_IMAGE):$(VERSION)
	docker push $(AGENT_IMAGE):$(VERSION)

# Offline packaging: one tarball with both images. The cluster side needs a single
# transfer, and the digests make "did the right image arrive" answerable.
.PHONY: offline-bundle
offline-bundle: image
	mkdir -p dist
	docker save $(OPERATOR_IMAGE):$(VERSION) $(AGENT_IMAGE):$(VERSION) \
		-o dist/universal-gpu-operator_$(VERSION).tar
	sha256sum dist/universal-gpu-operator_$(VERSION).tar \
		> dist/universal-gpu-operator_$(VERSION).tar.sha256

.PHONY: clean
clean:
	rm -rf bin dist
