ARG GO_IMAGE=golang:1.26.11-alpine
ARG BUILDER_IMAGE=${GO_IMAGE}
FROM --platform=$BUILDPLATFORM ${BUILDER_IMAGE} AS build
ARG GOPROXY=https://proxy.golang.org,direct
WORKDIR /src
ENV CGO_ENABLED=0 GOWORK=off GOPROXY=${GOPROXY} GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download && go mod verify
COPY . .
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -o /out/gateway ./cmd/gateway \
    && mkdir -p /out/var/logs

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
WORKDIR /app
USER 65532:65532

COPY --from=build --chown=65532:65532 /out/var/ /app/var/
COPY --from=build /out/gateway /gateway
COPY gateway.yaml /etc/gateway/gateway.yaml
EXPOSE 8080
ENTRYPOINT ["/gateway"]
CMD ["-config=/etc/gateway/gateway.yaml"]
