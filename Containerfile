# Compile on the build platform instead of under emulation.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ENV CGO_ENABLED=0
RUN GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -ldflags="-s -w" -o /out/controller ./cmd/controller \
    && GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -ldflags="-s -w" -o /out/agent ./cmd/agent \
    && GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -ldflags="-s -w" -o /out/gateway ./cmd/gateway

# Target-platform package installation requires QEMU for cross-platform builds.
FROM alpine:3.22

RUN apk add --no-cache nftables

COPY --from=builder /out/controller /usr/local/bin/controller
COPY --from=builder /out/agent /usr/local/bin/agent
COPY --from=builder /out/gateway /usr/local/bin/gateway
