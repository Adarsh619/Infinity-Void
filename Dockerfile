# Build: docker build -t infinity-void/gateway .
# Pinned by tag and digest (digests from the registry, 20 Dec 2026); Dependabot bumps both.
# Built on the machine's own platform and cross-compiled, so other platforms need no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/gateway ./cmd/ratelimitd ./cmd/ivcontrol && mkdir /out/state

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/gateway /out/ratelimitd /out/ivcontrol /
# For -state-dir. A new volume mounted here takes over the owner, so the process can write to it.
COPY --from=build --chown=nonroot:nonroot /out/state /var/lib/infinity-void
# Set by the release workflow.
ARG VERSION=dev REVISION=unknown
LABEL org.opencontainers.image.source="https://github.com/Adarsh619/Infinity-Void" \
      org.opencontainers.image.version="$VERSION" \
      org.opencontainers.image.revision="$REVISION" \
      org.opencontainers.image.licenses="Apache-2.0"
USER nonroot:nonroot
EXPOSE 8080 8081 8090
# ratelimitd and ivcontrol run from the same image with --entrypoint /ratelimitd or /ivcontrol.
ENTRYPOINT ["/gateway"]
CMD ["-config", "/etc/infinity-void/gateway.yaml"]
