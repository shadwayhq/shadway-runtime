.PHONY: help build test bench test-recovery vet fmt tidy guard generate generate-check verify-standalone generate-sdk migration-version-check migration-new migration-hash migration-config-check migration-validate migration-lint migration-status migration-apply migration-check

ATLAS_VERSION := v1.3.0
ATLAS_ENV ?= local
ATLAS_DEV_URL ?= docker://postgres/16/dev
MIGRATION_LINT_BASE ?= main

# Every Go module in the repo. Nested modules do NOT build under a parent
# `go build ./...`, so anything omitted here silently escapes CI — keep this
# list complete. Each entry is built and tested in isolation (GOWORK=off) so the
# module's own dependency guard is exercised exactly as a standalone checkout
# would see it.
MODULES := . providers/mailbox providers/email providers/phone providers/browser providers/research providers/sms sdkgen shadwayd shadwayd/auth/clerk shadwayd/billing/metronome shadwayd/billing/stripe shadwayd/keys/gcpkms shadwayd/models/anthropic shadwayd/models/openrouter shadwayd/models/dashscope shadwayd/models/typesafe

help: ## List targets
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

build: ## Compile every module
	@for m in $(MODULES); do echo ">> build $$m"; (cd $$m && GOWORK=off go build ./...) || exit 1; done

# SKIP_TEST_MODULES leaves modules out of `make test`. CI skips shadwayd here
# because its integration job runs the same tests against a real database.
TEST_MODULES = $(filter-out $(SKIP_TEST_MODULES),$(MODULES))

test: ## Run all tests with the race detector
	@for m in $(TEST_MODULES); do echo ">> test $$m"; (cd $$m && GOWORK=off go test -race ./...) || exit 1; done

BENCHTIME ?= 1s

bench: ## Run every module's Go benchmarks (BENCHTIME=5s for steadier numbers; see loadtest/README.md)
	@for m in $(MODULES); do echo ">> bench $$m"; (cd $$m && GOWORK=off go test -run '^$$' -bench . -benchmem -benchtime=$(BENCHTIME) ./...) || exit 1; done

vet: ## Run Go's static analysis across every module
	@for m in $(MODULES); do echo ">> vet $$m"; (cd $$m && GOWORK=off go vet ./...) || exit 1; done

guard: ## Enforce each module's dependency allowlist, where it defines one
	@for m in $(MODULES); do \
		if test -d $$m/internal/guard; then echo ">> guard $$m"; (cd $$m && GOWORK=off go test ./internal/guard/) || exit 1; \
		else echo ">> guard $$m (no allowlist)"; fi; \
	done

generate: ## Regenerate code (sqlc, oapi-codegen) in every module
	@for m in $(MODULES); do echo ">> generate $$m"; (cd $$m && GOWORK=off go generate ./...) || exit 1; done

generate-check: generate ## Fail if regeneration leaves tracked or untracked generated output
	@if test -n "$$(git status --porcelain)"; then \
		echo "generated code is stale; run 'make generate' and commit the result:"; \
		git status --short; \
		exit 1; \
	fi

migration-version-check: ## Require the repository-pinned Atlas CLI
	@test "$$(atlas version 2>/dev/null | awk 'NR == 1 { print $$3 }')" = "$(ATLAS_VERSION)" || { \
		echo "Atlas $(ATLAS_VERSION) is required (see .atlas-version)" >&2; \
		exit 1; \
	}

migration-new: migration-version-check ## Create a timestamped SQL migration (NAME=descriptive_name)
	@test -n "$(NAME)" || { echo "NAME is required" >&2; exit 1; }
	atlas migrate new --env $(ATLAS_ENV) "$(NAME)"

migration-hash: migration-version-check ## Rebuild the Atlas migration checksum
	atlas migrate hash --env $(ATLAS_ENV)

migration-config-check: migration-version-check ## Validate atlas.hcl with the pinned Atlas release
	atlas migrate ls --env $(ATLAS_ENV) >/dev/null

migration-validate: migration-version-check ## Verify checksums and replay all migrations on disposable PostgreSQL 16
	atlas migrate validate --env $(ATLAS_ENV) --dev-url "$(ATLAS_DEV_URL)"

migration-lint: migration-version-check ## Lint migrations introduced since MIGRATION_LINT_BASE
	atlas migrate lint --env $(ATLAS_ENV) --dev-url "$(ATLAS_DEV_URL)" --git-base "$(MIGRATION_LINT_BASE)"

migration-status: migration-version-check ## Show migration status for SHADWAYD_MIGRATOR_DATABASE_URL
	atlas migrate status --env $(ATLAS_ENV)

migration-apply: migration-version-check ## Apply migrations using SHADWAYD_MIGRATOR_DATABASE_URL
	atlas migrate apply --env $(ATLAS_ENV) --tx-mode file

migration-check: migration-config-check migration-validate migration-lint ## Run all non-mutating Atlas checks

fmt: ## Format Go source in every module
	@for m in $(MODULES); do echo ">> fmt $$m"; (cd $$m && GOWORK=off go fmt ./...) || exit 1; done

tidy: ## Synchronize dependency files in every module
	@for m in $(MODULES); do echo ">> tidy $$m"; (cd $$m && GOWORK=off go mod tidy) || exit 1; done
	GOWORK=off go work sync

# Output directories for the generated SDKs, relative to the repo root. Override to
# point at your checkouts: make generate-sdk TS_SDK_DIR=../elsewhere GO_SDK_DIR=...
TS_SDK_DIR ?= ../shadway-typescript
GO_SDK_DIR ?= ../shadway-go

generate-sdk: ## Regenerate the TypeScript and Go SDKs from openapi/openapi.yaml with sdkgen
	GOWORK=off go test ./openapi/
	cd sdkgen && GOWORK=off go run ./cmd/sdkgen \
		--spec ../openapi/openapi.yaml \
		--lang typescript \
		--out ../$(TS_SDK_DIR)/src/generated
	cd sdkgen && GOWORK=off go run ./cmd/sdkgen \
		--spec ../openapi/openapi.yaml \
		--lang go \
		--out ../$(GO_SDK_DIR)

test-recovery: ## Run the gated cross-process crash-recovery proof
	GOWORK=off go test -tags dbos_recovery -run '^TestCrashRecovery$$' -count=1 ./scheduler/

verify-standalone: ## Prove the extracted repository is self-contained
	test -f go.mod
	test -f openapi/openapi.yaml
	test -f docs/ROADMAP.md
	test -d .github
	test -d providers
	! grep -R -I -n -E 'github\.com/shadway/getm|\.\./getm|\.\./docs/shadway-architecture' --exclude-dir=.git .
	! grep -R -I -n -E 'task_id|run_id|/v1/runs' openapi/openapi.yaml
	$(MAKE) guard
	$(MAKE) test
	$(MAKE) vet
