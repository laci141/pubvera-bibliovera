# syntax=docker/dockerfile:1
#
# thelancet-web: Go wrapper serving the UI + /affiliations + /authors + /drift +
# /curate + /check endpoints against a local mirror DB.
#
# The mirror is NOT in this image. Measured 2026-09-13:
#   - `git ls-tree origin/main` lists no data.db, `git lfs ls-files` is empty:
#     the file is not in the repo, as a blob or as an LFS pointer.
#   - The running container gets it from a bind mount declared in
#     docker-compose.yml. Since 2026-10-09 that mount is the DIRECTORY
#     /opt/pubvera/bibliovera-data -> /app/data, not the single file. The DB
#     runs in WAL mode, and SQLite keeps data.db-wal and data.db-shm next to
#     data.db; with a file-only mount the container wrote them into /app while
#     host-side scripts (backup, refresh, dedupe) wrote them on the host, i.e.
#     two different WALs for one database. The mount is what lets `refresh`
#     writes survive an image rebuild.
# There used to be an LFS-fetcher stage here that cloned the whole repo, ran
# `git lfs pull`, and copied data.db into the image. Every part of that is now
# dead: the clone brings no data.db, so the stage only still succeeded from
# Docker layer cache, and anything it did copy was hidden by the bind mount
# anyway. Removing it drops a full-repo clone from every build.
#
# If the mount is ever missing, the CLI fails on a missing DB and says so. That
# is the intended outcome: a stale copy baked into the image would answer with
# months-old data and look healthy.
#
# Two CLI binaries ship in the runtime image, both built in the cli-builder
# stage with go install from ONE pinned printing-press-library commit:
#   - thelancet-pp-cli       (analytics: affiliations, authors, drift, curate)
#   - retraction-checker-pp-cli (live retraction status over Crossref & OpenAlex)
# They used to be PRE-BUILT binaries in bin/, made by vendor-cli.sh, and
# nothing in the image said which upstream source they came from. The commit
# is now stamped on the image as org.pubvera.cli.commit.
#
# PP_LIBRARY_COMMIT is declared before the first FROM so it is global. An ARG
# declared after a FROM exists only in that stage; each stage that needs the
# value re-declares it with a bare ARG and inherits this default. Declaring
# the default inside the builder stage only left the label empty on
# pubvera-recallis (measured 2026-09-24), and CI now fails on that.
ARG PP_LIBRARY_COMMIT=43f3ccc434282f949033f8a743fdaed0a9982486

# ---- Stage 1: build both CLIs from upstream source -------------------------
# Two RUN lines, not one: a single go install accepts packages from one module
# only, and the two CLIs are separate modules.
FROM golang:1.26-alpine AS cli-builder
ARG PP_LIBRARY_COMMIT
RUN CGO_ENABLED=0 go install -trimpath \
    github.com/mvanhorn/printing-press-library/library/developer-tools/thelancet/cmd/thelancet-pp-cli@${PP_LIBRARY_COMMIT}
RUN CGO_ENABLED=0 go install -trimpath \
    github.com/mvanhorn/printing-press-library/library/other/retraction-checker/cmd/retraction-checker-pp-cli@${PP_LIBRARY_COMMIT}

# ---- Stage 2: build the web wrapper for linux/amd64 -------------------------
FROM golang:1.26-alpine AS web-builder
ARG APP_VERSION=dev
WORKDIR /build
# go.mod and go.sum first, then go mod download (the MCP go-sdk and its
# dependencies), so that layer is cached until the dependencies change.
# The Go files are copied by name: a new root .go file missing from this line
# breaks the build (csp_test.go and tools/dockerfile_mcp_test.js check it).
COPY go.mod go.sum ./
RUN go mod download
COPY main.go semaphore.go version.go csp.go mcp.go ./
# APP_VERSION is the CalVer version from the release workflow, "dev" for any
# other build. -X names the variable main.appVersion: for package main the
# linker uses "main", not the module path.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-X main.appVersion=${APP_VERSION}" -o /out/server .

# ---- Stage 3: runtime -------------------------------------------------------
# Pinned to a minor release, not :latest. :latest moves on its own, so a
# rebuild with no code change could ship a different base system. 3.24 is the
# same line pubvera-grantvera and pubvera-recallis run.
# The server runs as an unprivileged user, UID 10001, the same UID corpova,
# trialvera and auth use. On the host /opt/pubvera/bibliovera-data and
# /opt/pubvera/openalex-config-bibliovera.toml are owned by 10001:10001.
# The stage has a name because CI rebuilds it on every run (no-cache-filters:
# runtime in .github/workflows/deploy.yml). A cached apk layer keeps the package
# versions of the build that wrote the cache: on 2026-12-22 it still held
# busybox 1.37.0-r32 while the fixes were in 1.37.0-r33 to r35.
FROM alpine:3.24 AS runtime
# CVE-2026-4738: the base layer ships zlib 1.3.2-r1; upgrade only zlib to the
# fixed 1.4-r0 (same fix as recallis and corpova), never a bare apk upgrade.
# OpenSSL: libcrypto3 and libssl3 3.5.9-r0 have CVEs fixed in 3.5.9-r1; they are
# upgraded by name like zlib, never a bare apk upgrade. Measured with grype
# 0.122.1 on 2026-12-02: libcrypto3/libssl3 also need 3.5.10-r0, and busybox,
# busybox-binsh and ssl_client need 1.37.0-r32 (CVE-2026-140044). All are
# upgraded by name for the same reason.
RUN apk add --no-cache ca-certificates wget && apk upgrade --no-cache zlib libcrypto3 libssl3 busybox busybox-binsh ssl_client && adduser -D -u 10001 app
WORKDIR /app
COPY --from=web-builder /out/server ./server
COPY --from=cli-builder /go/bin/thelancet-pp-cli ./thelancet
COPY --from=cli-builder /go/bin/retraction-checker-pp-cli ./retraction-checker
COPY index.html ./index.html
RUN chmod +x ./thelancet ./retraction-checker ./server && mkdir -p /app/data && chown app:app /app/data

# The upstream commit both CLIs were built from and the CalVer version the
# server reports on /version, both readable with docker inspect.
ARG PP_LIBRARY_COMMIT
ARG APP_VERSION=dev
LABEL org.pubvera.cli.commit=${PP_LIBRARY_COMMIT}
LABEL org.opencontainers.image.version=${APP_VERSION}

ENV CLI_BIN=/app/thelancet
ENV THELANCET_DB=/app/data/data.db
ENV RETRACTION_CHECKER_BIN=/app/retraction-checker
EXPOSE 8080

# The probe picks its port by the same rule main.go uses to pick the listen
# address: ADDR wins if set (its port is the part after the last ':'), then
# PORT, then the built-in 8080. A probe with its own hard-coded number would
# report a healthy server as down the moment the two disagreed.
# Timings match the docker-compose.yml override this replaces (start period
# 15s), so dropping that override changes nothing but where the rule lives.
HEALTHCHECK --interval=30s --timeout=10s --start-period=15s --retries=3 \
  CMD p="${PORT:-8080}"; [ -n "$ADDR" ] && p="${ADDR##*:}"; wget -qO- "http://localhost:$p/healthz" || exit 1
USER app
CMD ["./server"]
