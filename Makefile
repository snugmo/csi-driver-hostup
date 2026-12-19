BIN     := bin/csi-hostupplugin
PKG     := ./cmd/csi-hostupplugin
VERSION ?= dev
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

.PHONY: all build test lint fmt fmt-check vet image clean

all: lint test build

build:
	go build $(LDFLAGS) -o $(BIN) $(PKG)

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