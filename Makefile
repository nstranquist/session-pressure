GO ?= go
GO_BUILD_FLAGS ?= -trimpath -ldflags="-s -w"
PREFIX ?= $(CURDIR)/bin

.PHONY: test race vet fmt build desktop-test desktop-gpui publish-ready secret-scan public-hygiene init release-promote release-promote-dry-run

fmt:
	$(GO) fmt ./...

vet:
	$(GO) vet ./...

test:
	$(GO) test ./... -count=1 -timeout 10m

race:
	$(GO) test -race ./... -count=1 -timeout 10m

desktop-test:
	$(MAKE) -C apps/SessionPressure test

desktop-gpui:
	$(MAKE) -C apps/pressure-ui core-test
	$(MAKE) -C apps/pressure-ui build

build:
	mkdir -p $(PREFIX)
	$(GO) build $(GO_BUILD_FLAGS) -o $(PREFIX)/session-pressure ./cmd/session-pressure
	$(GO) build $(GO_BUILD_FLAGS) -o $(PREFIX)/session-pressure-api ./cmd/session-pressure-api
	$(GO) build $(GO_BUILD_FLAGS) -o $(PREFIX)/session-pressure-helper ./cmd/session-pressure-helper
	$(GO) build $(GO_BUILD_FLAGS) -o $(PREFIX)/gocache-lru ./cmd/gocache-lru
	$(GO) build $(GO_BUILD_FLAGS) -o $(PREFIX)/gaterunner-fleet ./cmd/gaterunner-fleet
	$(GO) build $(GO_BUILD_FLAGS) -o $(PREFIX)/session-pressure-release ./scripts/release
	$(GO) build $(GO_BUILD_FLAGS) -o $(PREFIX)/session-pressure-release-cc ./scripts/release-cc

secret-scan:
	@if command -v gitleaks >/dev/null 2>&1; then gitleaks detect --source . --no-git --redact; else echo "gitleaks not installed; skipped"; fi

# This repository is public. Fail on a private name (host, address, home path,
# work item key, private handle) in the tree or in the commits since the last
# release. The patterns are private: they come from NICOS_PUBLIC_CHECK_PATTERNS
# or ~/.nicos-dev/public-repo-check/patterns.txt. See scripts/public-hygiene-scan.
public-hygiene:
	perl scripts/public-hygiene-scan release

init: build
	@echo "init: built ./bin/session-pressure. Next: ./bin/session-pressure --json doctor"

publish-ready: fmt vet race desktop-test build secret-scan public-hygiene
	@echo "publish-ready: ok"

# Coherent post-land release + headless install from a clean committed HEAD clone.
# Pass RELEASE_BUNDLE=/path/to/hetzner-export to skip local Go compilation.
RELEASE_PREFIX ?= $(HOME)/.local/bin
RELEASE_APP_DEST ?= /Applications/NDev Pressure.app
RELEASE_REF ?= HEAD
RELEASE_BUNDLE ?=
RELEASE_EXTRA_FLAGS ?=

release-promote:
	perl scripts/public-hygiene-scan release "$(RELEASE_REF)"
	$(GO) run ./scripts/release promote \
	  --repo "$(CURDIR)" \
	  --ref "$(RELEASE_REF)" \
	  --prefix "$(RELEASE_PREFIX)" \
	  --destination "$(RELEASE_APP_DEST)" \
	  $(if $(RELEASE_BUNDLE),--bundle "$(RELEASE_BUNDLE)",) \
	  $(RELEASE_EXTRA_FLAGS)

release-promote-dry-run:
	$(GO) run ./scripts/release promote \
	  --repo "$(CURDIR)" \
	  --ref "$(RELEASE_REF)" \
	  --prefix "$(RELEASE_PREFIX)" \
	  --destination "$(RELEASE_APP_DEST)" \
	  $(if $(RELEASE_BUNDLE),--bundle "$(RELEASE_BUNDLE)",) \
	  --dry-run --json $(RELEASE_EXTRA_FLAGS)
