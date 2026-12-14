# Development tasks. Run make or make help to list them.
GO        ?= go
BENCH     ?= .
COUNT     ?= 6
COVER_MIN ?= 95
FUZZTIME  ?= 3s
MODULES   := .

# Exercise the dependencies consumers will resolve, including in a go.work checkout.
export GOWORK := off

define in_modules
	@set -e; for module in $(MODULES); do (cd "$$module" && $(1)); done
endef

.DEFAULT_GOAL := help
.PHONY: help fmt fmt-check tidy build vet fix test race cover fuzz bench examples integration check clean

help: ## List the available targets
	@awk 'BEGIN { FS = ":.*## " } /^[a-z-]+:.*## / { printf "  %-12s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

fmt: ## Format all Go files
	gofmt -w .

fmt-check: ## Fail if a Go file is not formatted
	@files="$$(gofmt -l .)" && { test -z "$$files" || { echo "Run gofmt on:"; echo "$$files"; exit 1; }; }

ifeq ($(GOWORK),off)
TIDY = $(GO) mod tidy -diff
else
TIDY = python3 "$(CURDIR)/scripts/check-tidy.py" "$(GO)"
endif

tidy: ## Check module metadata
	$(call in_modules,$(TIDY))

build: ## Build the module
	$(call in_modules,$(GO) build -o /dev/null ./...)

vet: ## Run go vet
	$(call in_modules,$(GO) vet ./...)

fix: ## Show the modernizations go fix would apply
	$(call in_modules,$(GO) fix -diff ./...)

test: ## Run the tests, including the AWS signature examples
	$(call in_modules,$(GO) test -count=1 ./...)

race: ## Run shuffled tests with the race detector
	$(call in_modules,$(GO) test -race -count=1 -shuffle=on ./...)

cover: ## Run shuffled race tests and check library coverage against COVER_MIN
	$(GO) test -race -count=1 -shuffle=on -coverpkg=. -coverprofile=coverage.out ./...
	@total=$$($(GO) tool cover -func=coverage.out | awk '/^total:/ { sub(/%/, "", $$NF); print $$NF }'); \
	echo "coverage: $$total% of the library package (minimum $(COVER_MIN)%)"; \
	awk -v total="$$total" -v min="$(COVER_MIN)" 'BEGIN { exit !(total >= min) }'

fuzz: ## Fuzz object key encoding for FUZZTIME
	$(GO) test -run='^$$' -fuzz='^FuzzObjectURL$$' -fuzztime=$(FUZZTIME) .

bench: ## Run benchmarks (BENCH=regexp, COUNT=runs) and save them to bench.txt
	$(GO) test -run='^$$' -bench='$(BENCH)' -benchmem -count=$(COUNT) . > bench.txt && cat bench.txt

examples: ## Check example output
	$(GO) test -count=1 -run='^Example' ./...

integration: ## Run the client against a disposable MinIO container
	GO="$(GO)" ./integration.sh

check: fmt-check tidy build vet cover fuzz examples ## Run the same checks as CI

clean: ## Remove files created by cover and bench
	rm -f coverage.out bench.txt
