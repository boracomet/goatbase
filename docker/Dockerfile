# Build from the repository root: docker build -t gobibase -f docker/Dockerfile .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY . .
ARG VERSION=dev
# nodynamic: the image codecs must not look for shared libraries.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -tags nodynamic -ldflags "-s -w -X main.version=$VERSION" -o /gobibase ./cmd/gobibase

FROM alpine:3.22
# pg_dump, for "gobibase import"
RUN apk add --no-cache postgresql17-client
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /usr/local/go/lib/time/zoneinfo.zip /zoneinfo.zip
COPY --from=build /gobibase /usr/local/bin/gobibase
COPY NOTICE /usr/share/doc/gobibase/
COPY third_party/licenses /usr/share/doc/gobibase/licenses
ENV ZONEINFO=/zoneinfo.zip GOBIBASE_LISTEN=:8000 GOBIBASE_DATA_DIR=/data
VOLUME /data
EXPOSE 8000
HEALTHCHECK --interval=5s --timeout=5s --start-period=60s --retries=3 CMD ["gobibase", "-health"]
ENTRYPOINT ["gobibase"]
