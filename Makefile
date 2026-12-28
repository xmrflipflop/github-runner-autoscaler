# github-runner-autoscaler development Makefile.
#
# Deployment consumers do not need Go or make: they pull published images.

BINARY := github-runner-autoscaler
VERSION ?= dev
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
IMAGE ?= ghcr.io/xmrflipflop/github-runner-autoscaler
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

export GOTOOLCHAIN := local

.PHONY: all build fmt vet lint tidy-check test test-race test-integration test-e2e security govulncheck clean image verify

all: fmt vet lint test build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY) ./cmd/$(BINARY)

fmt:
	gofmt -w cmd internal test

vet:
	go vet ./...

lint:
	golangci-lint run ./...

tidy-check:
	go mod tidy -diff

test:
	go test ./...

test-race:
	go test -race ./...

test-integration:
	go test -tags integration -count=1 -timeout 15m ./test/integration/...

test-e2e:
	go test -tags e2e -count=1 -timeout 60m ./test/e2e/...

security: govulncheck
	gosec ./... || true

govulncheck:
	govulncheck ./...

verify: fmt vet tidy-check test-race govulncheck
	go mod verify

image:
	docker buildx build \
		--platform linux/amd64,linux/arm64 \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--build-arg DATE=$(DATE) \
		-t $(IMAGE):$(VERSION) \
		.

clean:
	rm -rf bin dist coverage.out