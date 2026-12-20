# syntax=docker/dockerfile:1

ARG GO_VERSION=1.26.11
ARG ALPINE_VERSION=3.21
ARG BUILDER_IMAGE=golang:${GO_VERSION}-alpine
ARG RUNTIME_IMAGE=alpine:${ALPINE_VERSION}

FROM --platform=$BUILDPLATFORM ${BUILDER_IMAGE} AS builder

ARG TARGETOS=linux
ARG TARGETARCH
ARG GOPROXY=https://proxy.golang.org,direct

WORKDIR /src

ENV CGO_ENABLED=0 \
    GOWORK=off \
    GOPROXY=${GOPROXY} \
    GOTOOLCHAIN=local

# 先拷贝模块清单以充分利用依赖缓存
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download && go mod verify

# 拷贝源码并编译静态二进制
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /out/gateway ./cmd/gateway

FROM ${RUNTIME_IMAGE}

ARG ALPINE_MIRROR=""

RUN if [ -n "${ALPINE_MIRROR}" ]; then \
        sed -i "s|dl-cdn.alpinelinux.org|${ALPINE_MIRROR}|g" /etc/apk/repositories; \
    fi \
    && apk add --no-cache ca-certificates tzdata \
    && addgroup -S gateway \
    && adduser -S -G gateway gateway

ENV TZ=Asia/Shanghai

WORKDIR /app

COPY --from=builder /out/gateway /app/gateway
COPY --chown=gateway:gateway gateway.yaml /app/gateway.yaml

RUN mkdir -p /app/var/logs \
    && chown -R gateway:gateway /app

USER gateway

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
    CMD wget -qO- "http://127.0.0.1:8080/health" >/dev/null || exit 1

ENTRYPOINT ["/app/gateway"]
CMD ["-config=/app/gateway.yaml"]
