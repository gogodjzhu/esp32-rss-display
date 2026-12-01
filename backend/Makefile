VERSION ?= $(shell git describe --tags --match 'v[0-9]*' --dirty 2>/dev/null || printf dev)
REVISION ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null || printf unknown)
BUILDINFO = github.com/esp32-rss-display/backend/internal/buildinfo

.PHONY: build version

build:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "-X $(BUILDINFO).Version=$(VERSION) -X $(BUILDINFO).Revision=$(REVISION)" -o bin/server ./cmd/server

# CI 复用版本生成规则，输出可直接追加到 GITHUB_OUTPUT。
version:
	@printf 'version=%s\nrevision=%s\n' '$(VERSION)' '$(REVISION)'
