# Build on the host platform and cross-compile; the final stage only copies
# files, so no emulation is needed for the arm64 image.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# GIT_COMMIT comes from the Makefile targets; GIT_REV is injected
# automatically by Dokku on git-push deploys. Either one stamps the binary.
# RELEASE is the image tag (CI and the Makefile set it).
ARG GIT_COMMIT=
ARG GIT_REV=
ARG RELEASE=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
    -ldflags="-s -w -X main.commit=${GIT_COMMIT:-${GIT_REV:-unknown}} -X main.release=${RELEASE}" \
    -o /out/ggscale-server \
    ./cmd/ggscale-server

# The Agones fleet backend is a plugin (FLEET_BACKEND=plugin:agones). The
# server checks the sha256 in the manifest before it starts the plugin.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
    -ldflags="-s -w -X main.commit=${GIT_COMMIT:-${GIT_REV:-unknown}} -X main.release=${RELEASE}" \
    -o /out/plugins/ggscale-fleet-agones \
    ./cmd/ggscale-fleet-agones
RUN printf 'name = "agones"\nversion = "%s"\nprotocol_version = 1\nsha256 = "%s"\n' \
        "${RELEASE}" "$(sha256sum /out/plugins/ggscale-fleet-agones | cut -d ' ' -f 1)" \
        > /out/plugins/ggscale-fleet-agones.manifest.toml
# The server refuses a plugin dir or binary that the group or others can write.
RUN chmod 0755 /out/plugins /out/plugins/ggscale-fleet-agones \
    && chmod 0644 /out/plugins/ggscale-fleet-agones.manifest.toml

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/ggscale-server /ggscale-server
# The default FLEET_PLUGIN_DIR. Owned by root, so the server cannot change it.
COPY --from=builder /out/plugins/ /etc/ggscale/plugins/
# Migrations are applied at startup; ggscale-server reads from
# MIGRATIONS_DIR (default /migrations). Forward-only.
COPY db/migrations /migrations
# Dokku reads app.json (the /readyz startup check) from the image WORKDIR
# when the app is deployed with git:from-image instead of a source push.
COPY app.json ./app.json
COPY LICENSE NOTICE /

USER nonroot:nonroot
EXPOSE 8080

ENTRYPOINT ["/ggscale-server"]
