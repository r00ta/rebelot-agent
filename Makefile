# rebelot-agent build targets.
BIN      ?= bin/rebelot-agent
GO       ?= go
IMAGE_GOARCH ?= amd64
LDFLAGS  := -s -w

.PHONY: all build build-image test test-race vet vulncheck fmt clean help

all: vet test build ## Vet, test and build agent

build: ## Build the agent
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/rebelot-agent
build-image: ## Build the agent for a Linux image (IMAGE_GOARCH=amd64|arm64)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(IMAGE_GOARCH) $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/rebelot-agent

test: ## Run unit and fake-controller integration tests
	$(GO) test ./...

test-race: ## Run tests with the race detector (needs a C compiler)
	CGO_ENABLED=1 $(GO) test -race ./...

vet: ## Static checks
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "run make fmt"; exit 1; }
	$(GO) vet ./...

vulncheck: ## Check for known vulnerabilities (downloads govulncheck)
	$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...

fmt: ## Format the code
	gofmt -w .

clean: ## Remove build outputs
	rm -rf bin

help:
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-10s %s\n", $$1, $$2}'
