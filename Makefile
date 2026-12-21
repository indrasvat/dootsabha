# दूतसभा Makefile
# Full target set per PRD §10.2

BINARY_NAME   := dootsabha
BIN_DIR       := bin
CMD_PATH      := ./cmd/dootsabha
MODULE        := github.com/indrasvat/dootsabha

VERSION       ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT        ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "none")
DATE          ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS       := -s -w \
                 -X $(MODULE)/internal/version.Version=$(VERSION) \
                 -X $(MODULE)/internal/version.Commit=$(COMMIT) \
                 -X $(MODULE)/internal/version.Date=$(DATE)

COLOR_RESET   := \033[0m
COLOR_BLUE    := \033[34m
COLOR_GREEN   := \033[32m
COLOR_YELLOW  := \033[33m
COLOR_RED     := \033[31m

COVERAGE_DIR  := coverage

.DEFAULT_GOAL := help

override GOTOOLCHAIN := go$(shell awk '/^go /{print $$2}' go.mod)
export GOTOOLCHAIN

TOOLS_BIN := .local/bin/$(GOTOOLCHAIN)
GOLANGCI_VERSION := v2.9.0
GOFUMPT_VERSION := v0.12.0
LEFTHOOK_VERSION := v1.13.6
GOLANGCI := $(TOOLS_BIN)/$(GOLANGCI_VERSION)/golangci-lint
GOFUMPT := $(TOOLS_BIN)/$(GOFUMPT_VERSION)/gofumpt
LEFTHOOK := $(TOOLS_BIN)/$(LEFTHOOK_VERSION)/lefthook

# ── Build ────────────────────────────────────────────────────────────────────

.PHONY: build
build: ## Build binary to bin/dootsabha (installs hooks when available)
	-@$(MAKE) --no-print-directory hooks
	@mkdir -p $(BIN_DIR)
	@printf "$(COLOR_BLUE)>> Building $(BINARY_NAME)...$(COLOR_RESET)\n"
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/$(BINARY_NAME) $(CMD_PATH)
	@printf "$(COLOR_GREEN)>> Built: $(BIN_DIR)/$(BINARY_NAME)$(COLOR_RESET)\n"

.PHONY: install
install: ## Install binary to GOPATH/bin
	go install -ldflags "$(LDFLAGS)" $(CMD_PATH)

.PHONY: clean
clean: ## Remove build artifacts
	@rm -rf $(BIN_DIR) $(COVERAGE_DIR)
	@printf "$(COLOR_GREEN)>> Cleaned$(COLOR_RESET)\n"

# ── Test ─────────────────────────────────────────────────────────────────────

.PHONY: test
test: build-mock-plugins ## Run unit tests (excludes _spikes)
	go test $(GO_DIRS)

.PHONY: test-race
test-race: ## Run unit tests with race detector (excludes _spikes)
	go test -race -shuffle=on $(GO_DIRS)

.PHONY: coverage
coverage: ## Generate coverage report
	@mkdir -p $(COVERAGE_DIR)
	go test -coverprofile=$(COVERAGE_DIR)/coverage.out $(GO_DIRS)
	go tool cover -html=$(COVERAGE_DIR)/coverage.out -o $(COVERAGE_DIR)/coverage.html
	@printf "$(COLOR_GREEN)>> Coverage report: $(COVERAGE_DIR)/coverage.html$(COLOR_RESET)\n"

.PHONY: test-integration
test-integration: ## Run integration tests
	go test -tags=integration ./...

.PHONY: test-binary
test-binary: build ## L3: Binary smoke tests (mock providers)
	@printf "$(COLOR_BLUE)>> Running L3 smoke tests...$(COLOR_RESET)\n"
	@bash scripts/test-binary.sh

.PHONY: test-install
test-install: build ## L3: Installer smoke tests (mock GitHub + npx)
	@printf "$(COLOR_BLUE)>> Running installer smoke tests...$(COLOR_RESET)\n"
	@bash scripts/test-install.sh

.PHONY: test-plugins
test-plugins: build-mock-plugins build-plugins ## L3: Plugin smoke tests (mock + provider plugins)
	@printf "$(COLOR_BLUE)>> Running plugin smoke tests...$(COLOR_RESET)\n"
	@bash scripts/test-plugin-smoke.sh


.PHONY: test-agent
test-agent: build ## L5: Agent workflow tests (mock providers — offline, deterministic)
	@printf "$(COLOR_BLUE)>> Running L5 agent workflow tests...$(COLOR_RESET)\n"
	@bash scripts/test-agent-workflow.sh
	@bash scripts/test-review-diff.sh

.PHONY: test-all
test-all: test test-race test-binary test-agent ## Run all test layers (L4 is shux — see .shux/scripts/)

# ── Lint & Format ─────────────────────────────────────────────────────────────

.PHONY: lint
lint: $(GOLANGCI) ## Run golangci-lint (excludes _spikes)
	"$(GOLANGCI)" run $(GO_DIRS)

.PHONY: lint-fix
lint-fix: $(GOLANGCI) ## Run golangci-lint with auto-fix (excludes _spikes)
	"$(GOLANGCI)" run --fix $(GO_DIRS)

# Directories to format/check (excludes _spikes — separate modules)
GO_DIRS := ./cmd/... ./internal/... ./proto/... ./plugins/...

.PHONY: fmt
fmt: $(GOFUMPT) ## Format code with gofumpt (excludes _spikes)
	dirs=$$(go list -f '{{.Dir}}' $(GO_DIRS)) && "$(GOFUMPT)" -w $$dirs

.PHONY: fmt-check
fmt-check: $(GOFUMPT) ## Check formatting (non-destructive, excludes _spikes)
	@dirs=$$(go list -f '{{.Dir}}' $(GO_DIRS)) && UNFORMATTED=$$("$(GOFUMPT)" -l $$dirs) || exit $$?; \
	if [ -n "$$UNFORMATTED" ]; then \
		printf "$(COLOR_RED)>> Formatting issues in:$(COLOR_RESET)\n$$UNFORMATTED\n"; \
		exit 1; \
	fi
	@printf "$(COLOR_GREEN)>> Formatting OK$(COLOR_RESET)\n"

.PHONY: vet
vet: ## Run go vet (excludes _spikes)
	go vet $(GO_DIRS)

.PHONY: fix
fix: ## Run go fix (applies API migrations, excludes _spikes)
	go fix $(GO_DIRS)

.PHONY: fix-check
fix-check: ## Run go fix and fail if any files changed (pre-commit check, excludes _spikes)
	@go fix $(GO_DIRS)
	@if ! git diff --quiet -- '*.go' 2>/dev/null; then \
		printf "$(COLOR_YELLOW)>> go fix changed files — re-stage and retry:$(COLOR_RESET)\n"; \
		git diff --name-only -- '*.go'; \
		exit 1; \
	fi
	@printf "$(COLOR_GREEN)>> go fix: no changes needed$(COLOR_RESET)\n"

# ── Dependencies ─────────────────────────────────────────────────────────────

.PHONY: tidy
tidy: ## Run go mod tidy
	go mod tidy

.PHONY: verify
verify: ## Run go mod verify
	go mod verify

# ── CI ───────────────────────────────────────────────────────────────────────

.PHONY: pre-commit
pre-commit: fmt-check vet fix-check ## Fast pre-commit checks (<3s): fmt+vet+fix-check

.PHONY: ci
ci: tools-pin-check lint vet test ## Full CI gate: lint+vet+test (<30s)

.PHONY: ci-fast
ci-fast: fmt vet test ## Fast CI: fmt+vet+test

.PHONY: check
check: tools-pin-check fmt-check fix-check lint vet test test-binary test-install ## Full quality suite: fmt+fix+lint+vet+test+smoke

# ── Extensions ───────────────────────────────────────────────────────────────

EXTENSION_DIR := examples/extensions
LOCAL_BIN     := $(HOME)/.local/bin

.PHONY: install-extensions
install-extensions: ## Symlink extensions from examples/ into ~/.local/bin
	@mkdir -p $(LOCAL_BIN)
	@for ext in $(EXTENSION_DIR)/dootsabha-*; do \
		name=$$(basename "$$ext"); \
		ln -sf "$$(pwd)/$$ext" "$(LOCAL_BIN)/$$name"; \
		printf "$(COLOR_GREEN)>> Linked: $(LOCAL_BIN)/$$name$(COLOR_RESET)\n"; \
	done

# ── Provider Plugins ─────────────────────────────────────────────────────────

PLUGIN_BIN := plugins/bin

.PHONY: build-plugins
build-plugins: ## Build plugin binaries (providers + strategy)
	@mkdir -p $(PLUGIN_BIN)
	@printf "$(COLOR_BLUE)>> Building plugins...$(COLOR_RESET)\n"
	go build -o $(PLUGIN_BIN)/claude-provider ./plugins/claude
	go build -o $(PLUGIN_BIN)/codex-provider ./plugins/codex
	go build -o $(PLUGIN_BIN)/agy-provider ./plugins/agy
	go build -o $(PLUGIN_BIN)/grok-provider ./plugins/grok
	go build -o $(PLUGIN_BIN)/council-strategy ./plugins/council-strategy
	@printf "$(COLOR_GREEN)>> Plugins built$(COLOR_RESET)\n"

# ── Mock Plugins ─────────────────────────────────────────────────────────────

MOCK_PLUGIN_DIR := testdata/mock-plugins
MOCK_PLUGIN_BIN := $(MOCK_PLUGIN_DIR)/bin

.PHONY: build-mock-plugins
build-mock-plugins: ## Build mock plugin binaries for integration tests
	@mkdir -p $(MOCK_PLUGIN_BIN)
	@printf "$(COLOR_BLUE)>> Building mock plugins...$(COLOR_RESET)\n"
	go build -o $(MOCK_PLUGIN_BIN)/mock-provider ./$(MOCK_PLUGIN_DIR)/mock-provider
	go build -o $(MOCK_PLUGIN_BIN)/mock-strategy ./$(MOCK_PLUGIN_DIR)/mock-strategy
	go build -o $(MOCK_PLUGIN_BIN)/mock-hook ./$(MOCK_PLUGIN_DIR)/mock-hook
	@printf "$(COLOR_GREEN)>> Mock plugins built$(COLOR_RESET)\n"

# ── Proto ─────────────────────────────────────────────────────────────────────

.PHONY: proto
proto: ## Regenerate protobuf Go code from .proto files
	@printf "$(COLOR_BLUE)>> Generating protobuf Go code...$(COLOR_RESET)\n"
	protoc --go_out=. --go_opt=module=$(MODULE) \
	       --go-grpc_out=. --go-grpc_opt=module=$(MODULE) \
	       proto/provider.proto proto/strategy.proto proto/hook.proto
	@printf "$(COLOR_GREEN)>> Proto generation complete$(COLOR_RESET)\n"

# ── Tools ─────────────────────────────────────────────────────────────────────

.PHONY: tools
tools: $(GOLANGCI) $(GOFUMPT) $(LEFTHOOK) ## Install development tools

$(GOLANGCI): TOOL := github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
$(GOFUMPT): TOOL := mvdan.cc/gofumpt@$(GOFUMPT_VERSION)
$(LEFTHOOK): TOOL := github.com/evilmartians/lefthook@$(LEFTHOOK_VERSION)
$(GOLANGCI) $(GOFUMPT) $(LEFTHOOK):
	@printf 'Installing %s with %s\n' "$(TOOL)" "$(GOTOOLCHAIN)" >&2
	@GOBIN="$(abspath $(@D))" go install "$(TOOL)" >&2

.PHONY: tools-pin-check lefthook-path
tools-pin-check:
	bash scripts/tools-pin.test.sh

lefthook-path: $(LEFTHOOK)
	@printf '%s\n' "$(LEFTHOOK)"

.PHONY: hooks
hooks: $(LEFTHOOK) ## Install git hooks via lefthook (idempotent, safe to call repeatedly)
	@if hook=$$(git rev-parse --git-path hooks/pre-commit 2>/dev/null) && \
		grep -Fq 'scripts/lefthook-env.sh' "$$hook" 2>/dev/null && "$(LEFTHOOK)" check-install; then \
		printf "$(COLOR_GREEN)>> Hooks already installed$(COLOR_RESET)\n"; \
	else "$(LEFTHOOK)" install; fi

.PHONY: version
version: ## Show version info
	@echo "Version: $(VERSION)"
	@echo "Commit:  $(COMMIT)"
	@echo "Date:    $(DATE)"

# ── Help ──────────────────────────────────────────────────────────────────────

.PHONY: help
help: ## Show this help
	@printf "$(COLOR_BLUE)दूतसभा — AI Council Orchestrator$(COLOR_RESET)\n\n"
	@printf "$(COLOR_YELLOW)Usage:$(COLOR_RESET) make [target]\n\n"
	@awk 'BEGIN {FS = ":.*##"; printf ""} /^[a-zA-Z_-]+:.*?##/ { printf "  $(COLOR_GREEN)%-20s$(COLOR_RESET) %s\n", $$1, $$2 }' $(MAKEFILE_LIST)
