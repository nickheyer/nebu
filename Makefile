.PHONY: gen proto-clean proto-lint web web-install web-check prepare build build-cli cross run test lint vet staticcheck govulncheck clean dev screenshots release release-check migrate hear

BIN := build/nebu
HEARBIN := build/nebu-hear
BUF ?= buf
NPM ?= npm
GORELEASER ?= goreleaser
STATICCHECK ?= go run honnef.co/go/tools/cmd/staticcheck@v0.8.2
GOVULNCHECK ?= go run golang.org/x/vuln/cmd/govulncheck@v1.9.0
WEB := web/nebu
export CGO_ENABLED = 0

# Without cgo, purego's stand-in for it compiles on FreeBSD only as part of the standard library.
ifeq ($(shell go env GOOS),freebsd)
export GOFLAGS += -gcflags=github.com/ebitengine/purego/internal/fakecgo=-std
endif

# Atlas generates migrations from internal/db/schema.sql.
ATLAS_IMAGE := arigaio/atlas:1.3.2-community
ATLAS_RUN := docker run --rm \
	--volume "$(shell pwd):/workspace" \
	--workdir /workspace \
	--user "$(shell id -u):$(shell id -g)" \
	--env HOME=/tmp \
	$(ATLAS_IMAGE)

# Generate protobuf, Connect, Connect-ES, OpenAPI files, and an embed placeholder for the UI dist dir.
gen: proto-clean
	$(BUF) generate
	mkdir -p $(WEB)/dist
	[ -f $(WEB)/dist/index.html ] || touch $(WEB)/dist/.keep

proto-clean:
	rm -rf pkg/proto $(WEB)/src/lib/proto $(WEB)/static/openapi.yaml

proto-lint:
	$(BUF) lint

web-install:
	cd $(WEB) && $(NPM) ci --no-audit --no-fund

# Build the UI into the embedded dist directory.
web: gen web-install
	cd $(WEB) && $(NPM) run build

# Runs a built binary rather than go run, which leaves its build directory in the temp dir when killed
dev: clean web
	go build -o build/nebu-dev ./cmd/nebu
	@echo "Starting backend and frontend..."
	@trap 'echo "Stopping processes..."; kill $$(jobs -p) 2>/dev/null; wait; exit' INT TERM; \
	cd $(WEB) && npm run dev & \
	FRONTEND_PID=$$!; \
	./build/nebu-dev serve & \
	BACKEND_PID=$$!; \
	wait $$BACKEND_PID $$FRONTEND_PID

# Runs dev in the background, screenshots every nav page into screens, then stops dev
screenshots:
	@setsid $(MAKE) dev & trap "kill -- -$$! 2>/dev/null; wait" EXIT; node scripts/screenshots.mjs

# Type check the UI.
web-check: gen web-install
	cd $(WEB) && $(NPM) run check

prepare: web

hear:
	go run ./scripts/onnxruntime
	go build -trimpath -mod=readonly -o $(HEARBIN) ./cmd/nebu-hear

# Build a static binary with the UI embedded.
build: web
	go build -trimpath -mod=readonly -o $(BIN) ./cmd/nebu

build-cli: gen
	go build -trimpath -mod=readonly -o $(BIN) ./cmd/nebu

# Compile every target a release ships, with the settings the release builds them with.
cross: gen
	$(GORELEASER) build --snapshot --clean --skip=before

run: gen
	go run ./cmd/nebu serve

test: gen
	go test ./...

vet: gen
	go vet ./...

staticcheck: gen
	$(STATICCHECK) ./...

# Fail on known vulnerabilities reachable from this module.
govulncheck: gen
	$(GOVULNCHECK) ./...

lint: proto-lint vet staticcheck govulncheck web-check

release-check:
	$(GORELEASER) check

# Build local archives and AUR recipes. The release workflow publishes them.
release:
	GORELEASER="$(GORELEASER)" ./scripts/release.sh

# Rehash existing migrations, then generate one from schema.sql changes.
migrate:
	$(ATLAS_RUN) migrate hash --env local
	$(ATLAS_RUN) migrate diff $(NAME) --env local

clean:
	rm -rf build dist $(WEB)/.svelte-kit
