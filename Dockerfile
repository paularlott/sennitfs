ARG DOCKER_HUB=registry-1.docker.io/

FROM --platform=${BUILDPLATFORM} ${DOCKER_HUB}library/golang:1.27.5-alpine AS builder
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY third_party ./third_party
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/sennit ./cmd/sennit \
 && go run ./scripts/licenses -out /out/licenses/THIRD_PARTY_LICENSES.txt -platforms "${TARGETOS}/${TARGETARCH}" \
 && cp LICENSE.txt NOTICE.md /out/licenses/

FROM ${DOCKER_HUB}library/alpine:3.22
ARG VERSION=0.0.0

RUN apk upgrade --no-cache \
 && addgroup -S -g 7700 sennit \
 && adduser -S -u 7700 -G sennit -H sennit \
 && mkdir -p /etc/sennitfs /var/lib/sennitfs \
 && chown sennit:sennit /var/lib/sennitfs
COPY --from=builder /out/sennit /usr/local/bin/sennit
COPY --from=builder /out/licenses /usr/share/licenses/sennit

# A mount needs root: docs/docker.md.
USER sennit
WORKDIR /var/lib/sennitfs
VOLUME ["/var/lib/sennitfs"]
ENTRYPOINT ["/usr/local/bin/sennit"]
CMD ["run", "--config", "/etc/sennitfs/sennit.toml"]

LABEL org.opencontainers.image.version=v${VERSION} \
      org.opencontainers.image.title=SennitFS \
      org.opencontainers.image.description="A distributed filesystem built for performance and resilience" \
      org.opencontainers.image.licenses=Apache-2.0 \
      org.opencontainers.image.source="https://github.com/paularlott/sennitfs"
