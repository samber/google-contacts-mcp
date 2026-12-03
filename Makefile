MODULES=$(shell go list -m)
# VERSION is stamped into main.version: the latest tag, the commits since it
# and -dirty for uncommitted changes; a bare commit hash when no tag exists.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null)

# build compiles every package, then writes the stamped binary to dist/.
build:
	go build -v ./...
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o dist/google-contacts-mcp ./cmd/google-contacts-mcp

plugin-openai:
	mkdir -p dist
	rm -f dist/google-contacts-openai-plugin.zip
	cd plugin/openai && zip -r -X ../../dist/google-contacts-openai-plugin.zip . -x '.DS_Store'

# Rewrites internal/mcpauth/SOURCE from the current tree. Canonical copy only; run it after
# every edit of the package and commit SOURCE with the edit, before copying it by hand (CLAUDE.md,
# "Shared package rule").
# The recorded commit is the base the edit sits on: informational, outside the tree hash.
mcpauth-source:
	go run ./scripts/mcpauthsource -prefix "$$(go list -m)/internal/mcpauth" -commit "$$(git rev-parse HEAD)"

test:
	go test -race -v ./...
watch-test:
	reflex -t 50ms -s -- sh -c 'gotest -race -v ./...'

bench:
	go test -benchmem -count 3 -bench ${MODULES} ./...
watch-bench:
	reflex -t 50ms -s -- sh -c 'go test -benchmem -count 3 -bench ${MODULES} ./...'

coverage:
	go test -v -coverprofile=cover.out -covermode=atomic ./...
	go tool cover -html=cover.out -o cover.html

tools:
	go install github.com/cespare/reflex@latest
	go install github.com/rakyll/gotest@latest
	go install github.com/psampaz/go-mod-outdated@latest
	go install github.com/jondot/goweight@latest
	go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest
	go get -t -u golang.org/x/tools/cmd/cover
	go install github.com/sonatype-nexus-community/nancy@latest
	go install golang.org/x/perf/cmd/benchstat@latest
	go install github.com/cespare/prettybench@latest
	go mod tidy

lint:
	golangci-lint run --timeout 60s --max-same-issues 50 ./...
lint-fix:
	golangci-lint run --timeout 60s --max-same-issues 50 --fix ./...

audit:
	go list -json -m all | nancy sleuth

outdated:
	go list -u -m -json all | go-mod-outdated -update -direct

weight:
	goweight
