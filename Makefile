# Universal GPU Operator
#
# Two targets matter: `verify` (the gate — run this before trusting anything here)
# and `image` (what a release runs). Everything else is convenience.

VERSION        ?= v0.4
GIT_COMMIT     ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_DATE     ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
IMAGE_REGISTRY ?= harbor.isuanova.com/hybrid-gpu
OPERATOR_IMAGE ?= $(IMAGE_REGISTRY)/universal-gpu-operator
AGENT_IMAGE    ?= $(IMAGE_REGISTRY)/accelerator-agent

PKG := github.com/liqcui/universal-gpu-operator

LDFLAGS := -s -w \
	-X $(PKG)/internal/version.Version=$(VERSION) \
	-X $(PKG)/internal/version.Commit=$(GIT_COMMIT) \
	-X $(PKG)/internal/version.BuildDate=$(BUILD_DATE)

.PHONY: all
all: verify build

## verify: the gate. fmt + vet + test + build + the layering assertion.
.PHONY: verify
verify: fmt vet test build vendor-coverage verify-scripts
	@echo "verify: ok"

# The shell scripts are the delivery mechanism for the e2e suite, and they are the
# one thing Go tooling cannot check. A committed script that cannot be parsed (or a
# blob that arrives with NUL padding from a partial write on a shared filesystem)
# fails in a way that looks like a broken product, so check both here:
#   - bash -n          : the script parses at all;
#   - no NUL bytes     : the file on disk is the file we think it is.
.PHONY: verify-scripts
verify-scripts:
	@for f in $$(git ls-files '*.sh'); do \
		bash -n "$$f" || { echo "syntax error in $$f"; exit 1; }; \
		if [ "$$(wc -c < "$$f")" != "$$(tr -d '\000' < "$$f" | wc -c)" ]; then \
			echo "$$f contains NUL bytes (partial write?)"; exit 1; \
		fi; \
	done; \
	echo "verify-scripts: ok ($$(git ls-files '*.sh' | wc -l) scripts parse, no NUL)"

.PHONY: fmt
fmt:
	@gofmt -l -w .
	@test -z "$$(gofmt -l .)" || (echo "gofmt found unformatted files" && exit 1)

.PHONY: vet
vet:
	go vet ./...

# test is deliberately race-free: -race needs cgo and a host C toolchain, which
# makes the documented gate ("run make verify before trusting anything") fail on a
# plain golang image. The race build is a separate target.
.PHONY: test
test:
	go test ./... -count=1

.PHONY: test-race
test-race:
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

# CRDs are checked in and hand-written, because the delivery environment has no
# controller-gen. Output goes to .crd-gen/ instead of deploy/crd/ so that running
# this can never silently drop the schema comments that make the YAML readable.
#
# To prove they still match the types: generate, then compare property paths (not
# text — descriptions are supposed to differ):
#   make manifests && diff -u .crd-gen/*.yaml deploy/crd/*.yaml | head -50
.PHONY: manifests
manifests:
	@rm -rf .crd-gen && mkdir -p .crd-gen
	controller-gen crd paths=./api/v1alpha1/... output:crd:dir=.crd-gen
	@echo "generated into .crd-gen/ — diff against deploy/crd/ before committing"

# RBAC is NOT generated. deploy/rbac/rbac.yaml defines four service accounts with
# deliberately different privilege levels, which controller-gen cannot express; a
# generated role would silently replace them with one over-privileged role.
.PHONY: manifests-rbac
manifests-rbac:
	@echo "deploy/rbac/rbac.yaml is hand-maintained on purpose; see the comment at its top." >&2
	@exit 1

## vendor-coverage: proves that adding a vendor did not leak into core code.
# The core packages may import the contract (pkg/vendors) but never an adapter.
.PHONY: vendor-coverage
vendor-coverage:
	@bad=$$(go list -deps ./pkg/agent ./internal/controller ./pkg/deviceplugin ./pkg/labeler ./pkg/metrics ./pkg/topology \
		| grep -E 'pkg/vendors/(all|amd|ascend|metax|nvidia|theader)$$' || true); \
	if [ -n "$$bad" ]; then echo "vendor package imported by core code:"; echo "$$bad"; exit 1; fi; \
	echo "vendor-coverage: ok (adapters only reachable via pkg/vendors/all)"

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
