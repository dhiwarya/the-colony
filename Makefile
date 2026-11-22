# agent-workspace monorepo. Run from code/.
SHELL := /bin/bash
GO ?= go
BACKEND := backend
BIN := $(CURDIR)/bin
# SEED=<n> replays a property-test failure; otherwise a random seed is used and printed.
ifndef SEED
SEED := $(shell od -An -N6 -tu8 /dev/urandom | tr -d ' ')
endif

.PHONY: all build test test-short vet fmt-check bench vectors clean

all: vet fmt-check test build

build:
	cd $(BACKEND) && $(GO) build -o $(BIN)/agent-workspace ./cmd/agent-workspace

# Property tests (packages that import pgregory.net/rapid) get the seed; the rest run normally.
test:
	@echo "rapid seed: $(SEED)"
	@cd $(BACKEND) && \
	prop=$$($(GO) list -f '{{.ImportPath}} {{join .TestImports " "}} {{join .XTestImports " "}}' ./... | awk '/pgregory.net\/rapid/ {print $$1}'); \
	rest=$$($(GO) list ./... | grep -v -x -F -f <(printf '%s\n' $$prop)); \
	set -e; \
	if [ -n "$$prop" ]; then $(GO) test -race -count=1 -timeout 10m $$prop -args -rapid.seed=$(SEED); fi; \
	if [ -n "$$rest" ]; then $(GO) test -race -count=1 -timeout 10m $$rest; fi
	@echo "rapid seed: $(SEED) (replay with: make test SEED=$(SEED))"

test-short:
	cd $(BACKEND) && $(GO) test -short -count=1 ./...

vet:
	cd $(BACKEND) && $(GO) vet ./...

fmt-check:
	@out=$$(cd $(BACKEND) && gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

bench:
	cd $(BACKEND) && $(GO) test -timeout 5m -run '^$$' -bench . -benchtime 3s ./internal/host/...

# Regenerate the protocol test vectors used by the web-ui codec.
vectors:
	cd $(BACKEND) && $(GO) test ./internal/protocol -run TestVectors -update

clean:
	rm -rf $(BIN)
