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

image:
	@echo "image: container image build not implemented yet (Phase 7)"

clean:
	rm -rf bin