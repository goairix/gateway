# syntax=docker/dockerfile:1

ARG NODE_IMAGE=node:22-alpine
ARG GO_IMAGE=golang:1.26.11-alpine
ARG BUILDER_IMAGE=${GO_IMAGE}

FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS web
WORKDIR /web
COPY internal/admin/web/package.json internal/admin/web/package-lock.json ./
RUN npm ci
COPY internal/admin/web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM ${BUILDER_IMAGE} AS build
ARG GOPROXY=https://proxy.golang.org,direct
WORKDIR /src
ENV CGO_ENABLED=0 GOWORK=off GOPROXY=${GOPROXY} GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download && go mod verify
COPY . .
COPY --from=web /web/dist ./internal/admin/web/dist
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -ldflags="-s -w" -o /out/gateway-admin ./cmd/gateway-admin

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
WORKDIR /app
USER 65532:65532

COPY --from=build /out/gateway-admin /gateway-admin
COPY gateway.yaml /etc/gateway/gateway.yaml
EXPOSE 9090
ENTRYPOINT ["/gateway-admin", "-listen=:9090", "-config=/etc/gateway/gateway.yaml", "-account-file=/run/secrets/gateway-admin/account.json"]
