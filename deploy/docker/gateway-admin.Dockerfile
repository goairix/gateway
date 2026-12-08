ARG GO_IMAGE=golang:1.26.11-alpine
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOWORK=off
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download && go mod verify
COPY . .
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -o /out/gateway-admin ./cmd/gateway-admin

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
WORKDIR /app
USER 65532:65532

COPY --from=build /out/gateway-admin /gateway-admin
COPY gateway.yaml /etc/gateway/gateway.yaml
EXPOSE 9090
ENTRYPOINT ["/gateway-admin", "-listen=:9090", "-config=/etc/gateway/gateway.yaml", "-account-file=/run/secrets/gateway-admin/account.json"]
