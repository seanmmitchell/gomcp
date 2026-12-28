# gomcp build, test and release tasks. Run `make help` for an overview.

SHELL := /bin/bash

GO  ?= go
BIN ?= bin/gomcp

# Tag names may contain shell metacharacters, so only version characters of
# `git describe` are kept before VERSION is pasted into recipes.
VERSION ?= $(shell (git describe --tags --always --dirty 2>/dev/null || echo dev) | tr -cd 'A-Za-z0-9._+-')
COMMIT  ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

VERSION_PKG := github.com/seanmmitchell/gomcp/internal/version
LDFLAGS     := -s -w -X $(VERSION_PKG).Version=$(VERSION) -X $(VERSION_PKG).Commit=$(COMMIT) -X $(VERSION_PKG).Date=$(DATE)

# Release targets: GOOS/GOARCH[/GOARM].
PLATFORMS ?= linux/amd64 linux/arm64 linux/arm/7 linux/386 darwin/amd64 darwin/arm64 freebsd/amd64 windows/amd64 windows/arm64

.DEFAULT_GOAL := build
.PHONY: help build test lint fmt dist clean

help: ## show this help
	@grep -hE '^[a-zA-Z0-9_-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "}; {printf "  \033[36m%-8s\033[0m %s\n", $$1, $$2}'

build: ## build a static bin/gomcp for this machine
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/gomcp

test: ## run the tests with the race detector
	$(GO) test -race ./...

lint: ## check formatting, go.mod tidiness and run go vet
	@unformatted="$$(gofmt -l cmd internal)"; \
	if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi
	$(GO) mod tidy -diff
	$(GO) vet ./...

fmt: ## format the Go code
	gofmt -w cmd internal

# Ship the specifications linked by the README on every platform. Unix
# archives also include deploy/ for installation from the extracted directory.
dist: ## build release archives and SHA256SUMS for every platform into dist/
	rm -rf dist && mkdir -p dist
	@set -e; for p in $(PLATFORMS); do \
		IFS=/ read -r os arch arm <<<"$$p"; \
		name="gomcp_$(VERSION)_$${os}_$${arch}$${arm:+v$$arm}"; \
		ext=""; [ "$$os" = windows ] && ext=.exe; \
		echo "  $$name"; \
		mkdir -p "dist/$$name"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch GOARM=$$arm $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o "dist/$$name/gomcp$$ext" ./cmd/gomcp; \
		GO="$(GO)" bash scripts/notices.sh "$$os" "$$arch" "$$arm" "dist/$$name/THIRD_PARTY_NOTICES" ; \
		cp -R README.md LICENSE docs "dist/$$name/"; \
		if [ "$$os" = windows ]; then \
			(cd dist && zip -qr "$$name.zip" "$$name"); \
		else \
			cp -R deploy "dist/$$name/"; \
			tar -C dist -czf "dist/$$name.tar.gz" "$$name"; \
		fi; \
		rm -rf "dist/$$name"; \
	done
	cd dist && sha256sum gomcp_* > SHA256SUMS

clean: ## remove build output
	rm -rf bin dist
