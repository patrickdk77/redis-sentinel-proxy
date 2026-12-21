ARG BUILD_FROM_PREFIX

FROM ${BUILD_FROM_PREFIX}golang:alpine AS build
ARG BUILD_ARCH
ARG QEMU_ARCH
COPY .gitignore qemu-${QEMU_ARCH}-static* /usr/bin/
RUN apk --no-cache add gcc musl-dev git
WORKDIR /go/src/
COPY . /go/src/
ARG BUILD_VERSION
ARG BUILD_DATE
ARG BUILD_REF
ARG BUILD_GOARCH
ARG BUILD_GOOS
RUN export GOPROXY=direct \ 
 && go mod download \
# && go mod verify \
 && CGO_ENABLED=0 GOOS=${BUILD_GOOS} GOARCH=${BUILD_GOARCH} go build \
    -trimpath -buildmode=pie -ldflags '-s -w -X main.ver=${BUILD_VERSION} \
    -X main.commit=${BUILD_REF} -X main.date=${BUILD_DATE}' -o ./health ./healthcheck \
 && CGO_ENABLED=0 GOOS=${BUILD_GOOS} GOARCH=${BUILD_GOARCH} go build \
    -trimpath -buildmode=pie -ldflags '-s -w -X main.ver=${BUILD_VERSION} \
    -X main.commit=${BUILD_REF} -X main.date=${BUILD_DATE}' -o .

FROM alpine AS libs
RUN apk --no-cache add ca-certificates

FROM scratch
COPY --from=libs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /lib/ld-musl-*.so.1 /lib/
COPY --from=build /go/src/redis-sentinel-proxy /redis-sentinel-proxy
COPY --from=build /go/src/health /health
USER 65534:65534
ENTRYPOINT ["/redis-sentinel-proxy"]
HEALTHCHECK --interval=5s --timeout=3s --start-period=15s --retries=3 CMD [ "/health" ]

EXPOSE 6379

#ENV LISTEN_ADDRESS=:6379
#ENV SENTINAL_ADDRESS=sentinal:26379
#ENV REDIS_MASTER_NAME=mymaster
#ENV PASSWORD=xxxx

ARG BUILD_VERSION
ARG BUILD_DATE
ARG BUILD_REF
LABEL maintainer="Patrick Domack (patrickdk@patrickdk.com)" \
  Description="Redis Sentinal Proxy for non-sentinal aware apps" \
  org.label-schema.schema-version="1.0" \
  org.label-schema.build-date="${BUILD_DATE}" \
  org.label-schema.name="redis-sentinel-proxy" \
  org.label-schema.description="Redis Sentinal Proxy for non-sentinal aware apps" \
  org.label-schema.url="https://github.com/patrickdk77/redis-sentinel-proxy" \
  org.label-schema.usage="https://github.com/patrickdk77/redis-sentinel-proxy/tree/master/README.md" \
  org.label-schema.vcs-url="https://github.com/patrickdk77/redis-sentinel-proxy" \
  org.label-schema.vcs-ref="${BUILD_REF}" \
  org.label-schema.version="${BUILD_VERSION}" \
  org.opencontainers.url="https://github.com/patrickdk77/redis-sentinel-proxy" \
  org.opencontainers.documentation="https://github.com/patrickdk77/redis-sentinel-proxy/tree/master/README.md" \
  org.opencontainers.source="https://github.com/patrickdk77/redis-sentinel-proxy" \
  org.opencontainers.revision="${BUILD_REF}" \
  org.opencontainers.image.authors="Patrick Domack (patrickdk@patrickdk.com)" \
  org.opencontainers.image.created="${BUILD_DATE}" \
  org.opencontainers.image.title="redis-sentinel-proxy" \
  org.opencontainers.image.description="Redis Sentinal Proxy for non-sentinal aware apps" \
  org.opencontainers.image.version="${BUILD_VERSION}" \
  org.opencontainers.image.licenses="MIT" \
  org.opencontainers.image.ref.name="redis-sentinel-proxy" \
  version="${BUILD_VERSION}"
