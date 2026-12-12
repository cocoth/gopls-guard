.PHONY: all arch-check build version-check help vet test-pkg test-fn cover cover-html fuzz clean

PKG       ?= ./...
FN        ?= .
FUZZ      ?= Fuzz
FUZZ_TIME ?= 10s
COVER_OUT := cover.out
OUT       ?= build/gopls-guard
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")

arch-check: ## Check architecture rules
	go run . -check

build: ## build binary executable (gopls-guard) with optimizations and no debug info
	@echo "Building $(OUT) ($(VERSION))..."
	@mkdir -p $(dir $(OUT))
	go build -ldflags="-s -w -buildid= -X main.version=$(VERSION)" -trimpath -o $(OUT) .

version-check: ## Verify the built binary reports VERSION
	@expected="gopls-guard $(VERSION)"; \
	actual="$$($(OUT) --version)"; \
	if [ "$$actual" != "$$expected" ]; then \
		echo "version mismatch: got '$$actual', want '$$expected'" >&2; \
		exit 1; \
	fi

help: ## Show this help message
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-14s\033[0m %s\n", $$1, $$2}'

vet: ## Run go vet on all packages (PKG=...)
	go vet $(PKG)
	@go list -f '{{join .Imports "\n"}}' $(PKG) | xargs go vet

test-pkg: ## Run tests for a specific package (PKG=...)
	go test -race -v -shuffle=on -count=1 $(PKG)

test-fn: ## Run tests for a specific function (FN=TestFunctionName) in a package (PKG=...)
	go test -race -v -count=1 -run "$(FN)" $(PKG)

cover: ## Run tests and generate coverage report (PKG=...)
	@go test -coverprofile=$(COVER_OUT) $(PKG) && \
	go tool cover -func=$(COVER_OUT) && \
	rm -f $(COVER_OUT)

cover-html: ## Run tests and generate HTML coverage report (PKG=...)
	@go test -coverprofile=$(COVER_OUT) $(PKG) && \
	go tool cover -html=$(COVER_OUT) && \
	rm -f $(COVER_OUT)

fuzz: ## Run fuzz testing on a specific function (FUZZ=FuzzFunctionName) in a package (PKG=...) for a specified duration (FUZZ_TIME=10s)
	go test -fuzz="$(FUZZ)" -fuzztime=$(FUZZ_TIME) $(PKG)

clean: ## Clean up generated files
	rm -rf build/
	rm -f $(COVER_OUT) *.test