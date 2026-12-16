# This Makefile is meant to be used by people that do not usually work
# with Go source code. If you know what GOPATH is then you probably
# don't need to bother with make.

.DEFAULT_GOAL := bor
.PHONY: bor build all geth docker test test-race test-txpool-race test-integration
.PHONY: lint lintci lint-deps fmt clean help goimports docs devtools generate-mocks protoc

GOBIN = $(CURDIR)/build/bin
GORUN = env GO111MODULE=on go run
GOPATH = $(shell go env GOPATH)
GO_VERSION := $(shell sed -n 's/^go //p' go.mod)

GIT_COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)

PACKAGE = github.com/ethereum/go-ethereum
GO_FLAGS += -buildvcs=false
GO_LDFLAGS += -ldflags "-X ${PACKAGE}/params.GitCommit=${GIT_COMMIT}"

TESTALL = $$(go list ./... | grep -v go-ethereum/cmd/)
TESTE2E = ./tests/...
GOTEST = GODEBUG=cgocheck=0 go test -count=1 $(GO_FLAGS) $(GO_LDFLAGS) -p 1

#? build: Alias for bor.
build: bor

#? bor: Build and install Bor into GOPATH/bin.
bor:
	mkdir -p $(GOPATH)/bin/
	go build -o $(GOBIN)/bor -pgo=prod.pprof $(GO_LDFLAGS) ./cmd/cli/main.go
	cp $(GOBIN)/bor $(GOPATH)/bin/
	@echo "Done building."

#? docker: Build bor:local.
docker:
	docker build -t bor:local .

#? protoc: Generate CLI bindings with pinned protoc and Go plugins.
protoc:
	./scripts/tools-protobuf.sh
	PATH="$(GOBIN):$$PATH" $(GOBIN)/protoc --go_out=. --go-grpc_out=. ./internal/cli/server/proto/*.proto
	go run golang.org/x/tools/cmd/goimports@v0.52.0 -w ./internal/cli/server/proto/*.pb.go

#? generate-mocks: Rebuild the GoMock fixtures.
generate-mocks:
	go build -mod=readonly -o $(GOBIN)/mockgen go.uber.org/mock/mockgen
	PATH="$(GOBIN):$$PATH" go generate ./internal/ethapi ./consensus/bor ./consensus/bor/abi ./consensus/bor/api ./eth ./eth/filters ./ethdb

#? geth: Build geth.
geth:
	$(GORUN) build/ci.go install ./cmd/geth
	@echo "Done building."
	@echo "Run \"$(GOBIN)/geth\" to launch geth."

#? all: Build all packages and executables.
all:
	$(GORUN) build/ci.go install

#? test: Unit tests with coverage (override TESTALL to scope).
test:
	$(GOTEST) --timeout 30m -cover -short -coverprofile=cover.out -covermode=atomic $(TESTALL)

#? test-txpool-race: Race-test the legacy pool.
test-txpool-race:
	$(GOTEST) --timeout 30m -race ./core/txpool/legacypool

#? test-race: Run shuffled race tests.
test-race:
	$(GOTEST) --timeout 45m -race -shuffle=on $(TESTALL)

#? test-integration: Integration tests with coverage (override TESTE2E to scope).
test-integration:
	$(GOTEST) --timeout 60m -cover -coverprofile=cover.out -covermode=atomic -tags integration $(TESTE2E)

#? lintci: Alias for lint.
lintci: lint

#? lint: Run the CI linter.
# The pinned linter cannot type-check a standard library newer than the one it was built with.
lint: export GOTOOLCHAIN := go$(GO_VERSION)
lint: lint-deps
	@$(GOBIN)/golangci-lint run --config ./.golangci.yml

#? lint-deps: Install the pinned linter unless it is already there.
lint-deps:
	@./scripts/install-lint.sh

.PHONY: vulncheck
#? vulncheck: Scan reachable Go dependencies.
vulncheck:
	@go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

#? goimports: Rewrite imports.
goimports:
	go run golang.org/x/tools/cmd/goimports@v0.52.0 -local "$(PACKAGE)" -w .

#? docs: Regenerate CLI docs and default config.
docs:
	$(GORUN) cmd/clidoc/main.go -d ./docs/cli
	$(GORUN) cmd/cli/main.go dumpconfig > ./docs/cli/default_config.toml

#? fmt: Ensure consistent code formatting.
fmt:
	gofmt -s -w $(shell find . -name "*.go")

#? clean: Remove local build outputs.
clean:
	rm -rf build/_workspace/pkg build/bin build/include

#? devtools: Install generator tools in build/bin.
devtools:
	go build -o $(GOBIN)/abigen ./cmd/abigen
	go build -mod=readonly -o $(GOBIN)/mockgen go.uber.org/mock/mockgen
	GOBIN=$(GOBIN) go install golang.org/x/tools/cmd/stringer@v0.52.0 golang.org/x/tools/cmd/goimports@v0.52.0
	./scripts/tools-protobuf.sh

#? help: List targets.
help:
	@awk '/^#\? / { sub(/^#\? /, ""); print }' Makefile

PACKAGE_NAME          := github.com/0xPolygon/bor
# The image ships its own Go. GOTOOLCHAIN makes the release build with the go.mod version.
GOLANG_CROSS_VERSION ?= v1.27.3-7@sha256:91549420904aa33c337c1a7f80158fae9fb37e810ec6bb77abf0a65e87ff51a4

.PHONY: release-dry-run
#? release-dry-run: Build a snapshot without publishing.
release-dry-run:
	@docker run \
		--rm \
		--platform linux/amd64 \
		-e CGO_ENABLED=1 \
		-e GOTOOLCHAIN=go$(GO_VERSION) \
		-v `pwd`:/go/src/$(PACKAGE_NAME) \
		-w /go/src/$(PACKAGE_NAME) \
		goreleaser/goreleaser-cross:${GOLANG_CROSS_VERSION} \
		--snapshot --clean --skip=publish,announce,docker

.PHONY: release
#? release: Publish release artifacts.
release:
	@docker run \
		--rm \
		--platform linux/amd64 \
		-e CGO_ENABLED=1 \
		-e GOTOOLCHAIN=go$(GO_VERSION) \
		-e GITHUB_TOKEN \
		-e DOCKER_USERNAME \
		-e DOCKER_PASSWORD \
		-e SLACK_WEBHOOK \
		-v /var/run/docker.sock:/var/run/docker.sock \
		-v $(HOME)/.docker/config.json:/root/.docker/config.json:ro \
		-v `pwd`:/go/src/$(PACKAGE_NAME) \
		-w /go/src/$(PACKAGE_NAME) \
		goreleaser/goreleaser-cross:${GOLANG_CROSS_VERSION} \
		--clean --skip=validate
