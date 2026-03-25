SHELL:=/bin/bash

DOCKER_REGISTRY_NAME=registry.huaxisy.com/ai-research/ai-projects/ai-doctor-platform/gateway
PLATFORM_ARCH=linux/arm64
PROD_DOCKER_REGISTRY_NAME=registry.i.huaxisy.com/ai-research/ai-projects/ai-doctor-platform/gateway
PROD_PLATFORM_ARCH=linux/amd64
IMAGE_VERSION=$(shell date +"%Y%m%d%H%M")

.PHONY: run

# go get github.com/pilu/fresh 全局安装fresh命令,热更新代码
run:
	cp -f ./.env ./var/tmp/.env && fresh -c dev-run.conf

test:
	@echo "Running tests..."
	@go test -v ./...

lint:
	@echo "Running linter..."
	@golangci-lint run ./...

build:
	docker buildx build --platform ${PLATFORM_ARCH} -t ${DOCKER_REGISTRY_NAME}:${IMAGE_VERSION} .
	docker push ${DOCKER_REGISTRY_NAME}:${IMAGE_VERSION}

build-prod:
	docker buildx build --platform ${PROD_PLATFORM_ARCH} -t ${PROD_DOCKER_REGISTRY_NAME}:${IMAGE_VERSION} .
	docker push ${PROD_DOCKER_REGISTRY_NAME}:${IMAGE_VERSION}

install-hooks:
	@chmod +x ./scripts/install-hooks.sh
	@./scripts/install-hooks.sh

.PHONY: init
init: install-hooks
	@echo "Initializing..."
	@go install github.com/pilu/fresh@latest
	@if [ ! -f .env ]; then \
		cp .env.example .env; \
		echo "Created .env file from .env.example"; \
	fi
	@go mod tidy
	@go mod download
	@echo "Initialized successfully!"
