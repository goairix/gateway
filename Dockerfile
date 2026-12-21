# syntax=docker/dockerfile:1

ARG GO_VERSION=1.26.11
ARG ALPINE_VERSION=3.21
ARG BUILDER_IMAGE=golang:${GO_VERSION}-alpine
ARG RUNTIME_IMAGE=alpine:${ALPINE_VERSION}

FROM --platform=$BUILDPLATFORM ${BUILDER_IMAGE} AS builder

ARG TARGETOS=linux
ARG TARGETARCH
ARG ALPINE_MIRROR=""
ARG GOPROXY=https://proxy.golang.org,direct
ARG GOPRIVATE=""
ARG GIT_PRIVATE_HOST=""
ARG GIT_PRIVATE_USER=""
ARG GIT_PRIVATE_CRED=""

RUN if [ -n "${ALPINE_MIRROR}" ]; then \
        sed -i "s|dl-cdn.alpinelinux.org|${ALPINE_MIRROR}|g" /etc/apk/repositories; \
    fi \
    && apk add --no-cache git ca-certificates openssh-client

WORKDIR /src

ENV CGO_ENABLED=0 \
    GOWORK=off \
    GOPROXY=${GOPROXY} \
    GOPRIVATE=${GOPRIVATE} \
    GONOPROXY=${GOPRIVATE} \
    GONOSUMDB=${GOPRIVATE} \
    GIT_TERMINAL_PROMPT=0 \
    GOTOOLCHAIN=local

# 先拷贝模块清单以充分利用依赖缓存（同时支持 BuildKit --secret、--ssh 与 --build-arg 三种私有库鉴权）
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=secret,id=netrc,target=/run/secrets/netrc \
    --mount=type=secret,id=git_credentials,target=/run/secrets/git_credentials \
    --mount=type=ssh \
    set -e; \
    trap 'rm -f /root/.netrc /root/.git-credentials /root/.gitconfig' EXIT; \
    HTTPS_AUTH=0; \
    if [ -f /run/secrets/netrc ]; then \
        cp /run/secrets/netrc /root/.netrc && chmod 600 /root/.netrc; \
        HTTPS_AUTH=1; \
    elif [ -n "${GIT_PRIVATE_HOST}" ] && [ -n "${GIT_PRIVATE_CRED}" ]; then \
        OLD_IFS="$IFS"; IFS=','; \
        for host in ${GIT_PRIVATE_HOST}; do \
            [ -n "${host}" ] && printf 'machine %s\nlogin %s\npassword %s\n' \
                "${host}" "${GIT_PRIVATE_USER:-oauth2}" "${GIT_PRIVATE_CRED}" >> /root/.netrc; \
        done; \
        IFS="$OLD_IFS"; \
        chmod 600 /root/.netrc; \
        HTTPS_AUTH=1; \
    fi; \
    if [ -f /run/secrets/git_credentials ]; then \
        cp /run/secrets/git_credentials /root/.git-credentials && chmod 600 /root/.git-credentials; \
        git config --global credential.helper 'store --file=/root/.git-credentials'; \
        HTTPS_AUTH=1; \
    fi; \
    if [ "${HTTPS_AUTH}" = "0" ] && [ -n "${SSH_AUTH_SOCK:-}" ] && [ -n "${GIT_PRIVATE_HOST}" ] && ssh-add -l >/dev/null 2>&1; then \
        mkdir -p -m 0700 /root/.ssh; \
        OLD_IFS="$IFS"; IFS=','; \
        for host in ${GIT_PRIVATE_HOST}; do \
            if [ -n "${host}" ]; then \
                ssh-keyscan -H "${host}" >> /root/.ssh/known_hosts 2>/dev/null || true; \
                git config --global "url.git@${host}:.insteadOf" "https://${host}/"; \
            fi; \
        done; \
        IFS="$OLD_IFS"; \
    fi; \
    go mod download && go mod verify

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
