# Build from the repository root: docker build -t goatbase -f docker/Dockerfile .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY . .
ARG VERSION=dev
# nodynamic: the image codecs must not look for shared libraries.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -tags nodynamic -ldflags "-s -w -X goatbase/internal/release.Version=$VERSION" -o /goatbase ./cmd/goatbase

FROM alpine:3.22
# pg_dump, for "goatbase import"
RUN apk add --no-cache postgresql17-client
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /usr/local/go/lib/time/zoneinfo.zip /zoneinfo.zip
COPY --from=build /goatbase /usr/local/bin/goatbase
COPY NOTICE /usr/share/doc/goatbase/
COPY third_party/licenses /usr/share/doc/goatbase/licenses
ENV ZONEINFO=/zoneinfo.zip GOATBASE_LISTEN=:8000 GOATBASE_DATA_DIR=/data
VOLUME /data
EXPOSE 8000
HEALTHCHECK --interval=5s --timeout=5s --start-period=60s --retries=3 CMD ["goatbase", "-health"]
ENTRYPOINT ["goatbase"]
