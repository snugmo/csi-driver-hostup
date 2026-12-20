BIN     := bin/csi-hostupplugin
RECONCILE_BIN := bin/csi-hostup-reconcile
PKG     := ./cmd/csi-hostupplugin
RECONCILE_PKG := ./cmd/csi-hostup-reconcile
VERSION ?= dev
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

.PHONY: all build test lint fmt fmt-check vet image clean

all: lint test build

build:
	go build $(LDFLAGS) -o $(BIN) $(PKG)
	go build $(LDFLAGS) -o $(RECONCILE_BIN) $(RECONCILE_PKG)

test:
	go test ./...

fmt:
	gofmt -s -w .

fmt-check:
	@out=$$(gofmt -s -l .); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet:
	go vet ./...

lint: fmt-check vet

IMAGE ?= ghcr.io/snugmo/csi-driver-hostup
IMAGE_TAG ?= $(VERSION)
CONTAINER_ENGINE ?= $(shell command -v docker 2>/dev/null || command -v podman 2>/dev/null)

image:
	@test -n "$(CONTAINER_ENGINE)" || { echo "no container engine (docker/podman) found"; exit 1; }
	$(CONTAINER_ENGINE) build --build-arg VERSION=$(VERSION) -t $(IMAGE):$(IMAGE_TAG) -f Containerfile .

clean:
	rm -rf bin