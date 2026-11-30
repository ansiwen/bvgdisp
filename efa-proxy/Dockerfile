# docker build -t bvgdisp-efa-proxy efa-proxy
# docker run -d --restart unless-stopped -p 8080:8080 -v efa-cache:/cache bvgdisp-efa-proxy
#
# Go cross-compiles on the build machine, so an image for another
# architecture (eg. --platform linux/arm64) needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS build
ARG TARGETOS TARGETARCH TARGETVARIANT
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} \
    go build -trimpath -ldflags="-s -w" -o /efa-proxy . \
 && mkdir /cache

# CA certificates included; the time zone data is in the binary
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /efa-proxy /efa-proxy
# a named volume starts with this directory's owner: the nonroot user
COPY --from=build --chown=65532:65532 /cache /cache
VOLUME /cache
EXPOSE 8080
# that the proxy answers on its port; with another -listen, override it
# (compose: healthcheck: test: ["CMD", "/efa-proxy", "-health", "-listen", ":9000"])
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/efa-proxy", "-health"]
ENTRYPOINT ["/efa-proxy", "-cache-dir", "/cache"]
