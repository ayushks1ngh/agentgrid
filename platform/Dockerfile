# One image recipe for every Go service. The Go workspace is copied whole so
# modules resolve each other. Example:
#   docker build -f platform/Dockerfile --build-arg MODULE=switch --build-arg CMD=switchd -t openupi/switchd .
# The build stage runs on the builder's own platform and cross-compiles for the target, so an
# ARM server image builds at full speed on an x86 laptop: docker buildx build --platform linux/arm64.
FROM --platform=$BUILDPLATFORM golang:1.23 AS build
WORKDIR /src
COPY . .
ARG MODULE
ARG CMD
ARG TARGETOS
ARG TARGETARCH
RUN cd ${MODULE} && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/app ./cmd/${CMD} && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
# Writable state directory for services that keep files (audit log, settlement files).
COPY --from=build --chown=65532:65532 /out/data /data
ENTRYPOINT ["/app"]
