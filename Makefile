# agent-workspace monorepo. Run from code/.
SHELL := /bin/bash
GO ?= go
BACKEND := backend
BIN := $(CURDIR)/bin
# SEED=<n> replays a property-test failure; otherwise a random seed is used and printed.
ifndef SEED
SEED := $(shell od -An -N6 -tu8 /dev/urandom | tr -d ' ')
endif

.PHONY: all build build-linux install deploy-t490 test test-short test-t490 vet fmt-check bench vectors clean

all: vet fmt-check test build

build:
	cd $(BACKEND) && $(GO) build -o $(BIN)/agent-workspace ./cmd/agent-workspace

# Static Linux binary for the T490 (Debian, amd64).
build-linux:
	cd $(BACKEND) && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 $(GO) build -o $(BIN)/linux-amd64/agent-workspace ./cmd/agent-workspace

# Property tests (packages that import pgregory.net/rapid) get the seed; the rest run normally.
test:
	@echo "rapid seed: $(SEED)"
	@cd $(BACKEND) && \
	prop=$$($(GO) list -f '{{.ImportPath}} {{join .TestImports " "}} {{join .XTestImports " "}}' ./... | awk '/pgregory.net\/rapid/ {print $$1}'); \
	rest=$$($(GO) list ./... | grep -v -x -F -f <(printf '%s\n' $$prop)); \
	status=0; \
	if [ -n "$$prop" ]; then $(GO) test -race -count=1 -timeout 10m $$prop -args -rapid.seed=$(SEED) || status=1; fi; \
	if [ -n "$$rest" ]; then $(GO) test -race -count=1 -timeout 10m $$rest || status=1; fi; \
	echo "rapid seed: $(SEED) (replay with: make test SEED=$(SEED))"; \
	exit $$status

# Install or upgrade the daemon on this Mac (asks for your password the first time).
install: build
	$(BIN)/agent-workspace install $(INSTALL_FLAGS)

# Build for the T490, copy it over SSH and install it there (design 4.2).
T490_HOST ?= t490-agent
OWNER ?= dhewarya@gmail.com
deploy-t490: build-linux
	scp -q $(BIN)/linux-amd64/agent-workspace $(T490_HOST):.agent-workspace-new
	ssh $(T490_HOST) 'mkdir -p ~/.agent-workspace/bin && chmod 700 ~/.agent-workspace ~/.agent-workspace/bin && mv ~/.agent-workspace-new ~/.agent-workspace/bin/agent-workspace.new && chmod 755 ~/.agent-workspace/bin/agent-workspace.new && ~/.agent-workspace/bin/agent-workspace.new install --owner $(OWNER) && rm -f ~/.agent-workspace/bin/agent-workspace.new'

# Run the tests on the T490 over SSH (no Go needed there). T490_HOST=<ssh host> to change the target.
test-t490:
	SEED=$(SEED) ./scripts/test-remote.sh

test-short:
	cd $(BACKEND) && $(GO) test -short -count=1 ./...

vet:
	cd $(BACKEND) && $(GO) vet ./...

fmt-check:
	@out=$$(cd $(BACKEND) && gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

bench:
	cd $(BACKEND) && $(GO) test -timeout 5m -run '^$$' -bench . -benchtime 3s ./internal/host/... ./internal/daemon/

# Regenerate the protocol test vectors used by the web-ui codec.
vectors:
	cd $(BACKEND) && $(GO) test ./internal/protocol -run TestVectors -update

clean:
	rm -rf $(BIN)
