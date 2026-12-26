# syntax=docker/dockerfile:1@sha256:4edf897a3ffa55b89f906fc8cc78afdb3f1834cc9c7083565e611a8a7d5fe99e

FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS go

FROM go AS builder
WORKDIR /src
COPY Makefile go.mod go.sum ./
COPY api api
COPY cmd cmd
COPY internal internal
ARG TARGETOS
ARG TARGETARCH
ARG COMMAND
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" make "bin/nektar-${COMMAND}"

FROM scratch AS runtime
COPY --from=go /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
ARG COMMAND
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
LABEL org.opencontainers.image.title="nektar-${COMMAND}" \
      org.opencontainers.image.source="https://github.com/dvzrio/nektar" \
      org.opencontainers.image.documentation="https://github.com/dvzrio/nektar#readme" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.created="${BUILD_DATE}"
USER 65532:65532
ENTRYPOINT ["/nektar"]

FROM runtime AS release
ARG TARGETARCH
COPY --from=binaries /nektar-${COMMAND}_${VERSION}_linux_${TARGETARCH} /nektar

FROM runtime AS source
COPY --from=builder /src/bin/nektar-${COMMAND} /nektar
