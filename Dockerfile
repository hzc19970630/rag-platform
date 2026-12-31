FROM --platform=$BUILDPLATFORM golang:1.26-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS build
# The module proxy must be selectable at build time: the default proxy is not
# reachable from every network, and a failed download otherwise stalls the
# whole image build.
ARG TARGETOS
ARG TARGETARCH
ARG GOPROXY=https://goproxy.cn,https://mirrors.aliyun.com/goproxy/,direct
ARG GOSUMDB=sum.golang.google.cn
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN GOPROXY=${GOPROXY} GOSUMDB=${GOSUMDB} go mod download
COPY . .
RUN LDFLAGS="-buildid= -X github.com/hzc19970630/rag-platform/internal/buildinfo.Version=${VERSION} -X github.com/hzc19970630/rag-platform/internal/buildinfo.Commit=${COMMIT} -X github.com/hzc19970630/rag-platform/internal/buildinfo.Date=${BUILD_DATE}" && \
    BUILD_OS="${TARGETOS:-linux}" && \
    BUILD_ARCH="${TARGETARCH:-$(go env GOARCH)}" && \
    CGO_ENABLED=0 GOOS="${BUILD_OS}" GOARCH="${BUILD_ARCH}" go build -trimpath -buildvcs=false -ldflags="$LDFLAGS" -o /out/api ./cmd/api && \
    CGO_ENABLED=0 GOOS="${BUILD_OS}" GOARCH="${BUILD_ARCH}" go build -trimpath -buildvcs=false -ldflags="$LDFLAGS" -o /out/worker ./cmd/worker && \
    CGO_ENABLED=0 GOOS="${BUILD_OS}" GOARCH="${BUILD_ARCH}" go build -trimpath -buildvcs=false -ldflags="$LDFLAGS" -o /out/migrate ./cmd/migrate && \
    CGO_ENABLED=0 GOOS="${BUILD_OS}" GOARCH="${BUILD_ARCH}" go build -trimpath -buildvcs=false -ldflags="$LDFLAGS" -o /out/seed ./cmd/seed && \
    CGO_ENABLED=0 GOOS="${BUILD_OS}" GOARCH="${BUILD_ARCH}" go build -trimpath -buildvcs=false -ldflags="$LDFLAGS" -o /out/embedctl ./cmd/embedctl && \
    CGO_ENABLED=0 GOOS="${BUILD_OS}" GOARCH="${BUILD_ARCH}" go build -trimpath -buildvcs=false -ldflags="$LDFLAGS" -o /out/preset ./cmd/preset && \
    CGO_ENABLED=0 GOOS="${BUILD_OS}" GOARCH="${BUILD_ARCH}" go build -trimpath -buildvcs=false -ldflags="$LDFLAGS" -o /out/edgeproxy ./cmd/edgeproxy && \
    CGO_ENABLED=0 GOOS="${BUILD_OS}" GOARCH="${BUILD_ARCH}" go build -trimpath -buildvcs=false -ldflags="$LDFLAGS" -o /out/adminctl ./cmd/adminctl

FROM alpine:3.22@sha256:bfe7ceb9f09ec0566c48fb93356e45a47a00be5a1dd14fa5b909e7709c66b034
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
LABEL org.opencontainers.image.title="rag-platform" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.created="${BUILD_DATE}" \
      org.opencontainers.image.source="https://github.com/hzc19970630/rag-platform"

# ALPINE-CVE-2026-4738: the pinned 3.22.8 image ships zlib 1.3.2-r1; the
# Alpine v3.22 repository publishes the fixed 1.4-r0.
# CVE-2026-124709: the same base ships openssl 3.5.9-r0; v3.22 publishes the
# patched 3.5 line (3.5.10-r0 as of the current repository).
# CVE-2026-124747, CVE-2026-140044, CVE-2026-38754: the base image ships busybox
# / busybox-binsh / ssl_client 1.37.0-r20; require >=1.37.0-r24 (use >= floor
# pins so subsequent Alpine point bumps in v3.22 do not break builds when old
# revisions rotate off the CDN).
RUN apk add --no-cache \
    'zlib>=1.4-r0' \
    'libcrypto3>=3.5.10-r0' \
    'libssl3>=3.5.10-r0' \
    'busybox>=1.37.0-r24' \
    'busybox-binsh>=1.37.0-r24' \
    'ssl_client>=1.37.0-r24'
WORKDIR /app
RUN adduser -D -u 10001 app
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/api /usr/local/bin/api
COPY --from=build /out/worker /usr/local/bin/worker
COPY --from=build /out/migrate /usr/local/bin/migrate
COPY --from=build /out/seed /usr/local/bin/seed
COPY --from=build /out/embedctl /usr/local/bin/embedctl
COPY --from=build /out/preset /usr/local/bin/preset
COPY --from=build /out/edgeproxy /usr/local/bin/edgeproxy
COPY --from=build /out/adminctl /usr/local/bin/adminctl
COPY migrations /app/migrations
COPY config /app/config
RUN chown -R app:app /app
USER app
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/api"]
