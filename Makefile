.PHONY: all test test-root test-sdk test-web vet build build-web bench clean

GOWORK ?= off
SDK_SUBMODULES := sdk/etcd sdk/consul sdk/nacos sdk/k8s

all: vet test build

vet:
	GOWORK=$(GOWORK) go vet ./...
	cd sdk && GOWORK=$(GOWORK) go vet ./...
	@for m in $(SDK_SUBMODULES); do \
		echo "=== vet $$m ==="; \
		(cd $$m && go vet ./...); \
	done

test: test-root test-sdk

test-root:
	GOWORK=$(GOWORK) go test -race -count=1 ./...

test-sdk:
	cd sdk && GOWORK=$(GOWORK) go test -race -count=1 ./...
	@for m in $(SDK_SUBMODULES); do \
		echo "=== test $$m ==="; \
		(cd $$m && go test -race -count=1 ./...); \
	done

test-web:
	cd internal/admin/web && npm test

build-web:
	cd internal/admin/web && npm ci && npm run build

build:
	@mkdir -p bin
	GOWORK=$(GOWORK) go build -trimpath -ldflags="-s -w" -o bin/gateway ./cmd/gateway
	GOWORK=$(GOWORK) go build -trimpath -ldflags="-s -w" -o bin/gateway-admin ./cmd/gateway-admin
	GOWORK=$(GOWORK) go build -trimpath -ldflags="-s -w" -o bin/registry-preflight ./cmd/registry-preflight

bench:
	GOWORK=$(GOWORK) go test -run='^$$' -bench=. -benchmem ./internal/discovery/... ./internal/middleware/... ./internal/router/... ./internal/server/...

clean:
	rm -rf bin
