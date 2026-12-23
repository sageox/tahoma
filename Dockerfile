# The Tahoma control plane: its binary, a build of it for Macs, and the rex command the rex
# sandbox provider runs (internal/sandbox/rex.go). Coworker sandboxes use images/e2b/build.mjs
# --dockerfile instead. Built for the target platform without emulation: Go cross-compiles in
# the build stage, which also downloads the target's rex, and the final stage only copies them.
FROM --platform=$BUILDPLATFORM node:22.24.0-bookworm-slim@sha256:c88745c2d38bc82ba20d2bdfdb18423b1d2b8968dbcfc6dbae140044ed14b31e AS frontend
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.26@sha256:b55b5f0da97a9dd1d21dcc42cd5e02997e4332f8bb53f13cc03302f6196c9317 AS build
ARG TARGETOS TARGETARCH
# rex 1.0.1, checked against the sha256 Superlogical's release list gives for each archive
# (https://blob.superlogical.com/api/releases/rex/stable).
RUN case "$TARGETARCH" in \
      arm64) sum=8668f9a895c444e18c6df83094e290cdb920c5ae7cbc92eb4d3e12fc10d05cea ;; \
      amd64) sum=5edbd023e837b88cc376b547ac0c8408091930ba61cb941e5b429da1e22a19ac ;; \
    esac && \
    curl -fsSLo /tmp/rex.tar.gz "https://blob.superlogical.com/download/rex/stable/fd6318a2a8b1aeb29f554dc25d55aaaa8febbdb0/rex-linux-$TARGETARCH.tar.gz" && \
    echo "$sum  /tmp/rex.tar.gz" | sha256sum -c - && \
    tar -xzf /tmp/rex.tar.gz -C /usr/local/bin rex
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /src/internal/tahoma/web/ ./internal/tahoma/web/
ARG COMMIT
ARG VERSION
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X github.com/sageox/tahoma/internal/tahoma.commit=$COMMIT -X github.com/sageox/tahoma/internal/tahoma.version=$VERSION" -o /tahoma ./cmd/tahoma
# The same build for Macs: the rex provider copies it to a coworker's home on a Rex server on
# a Mac, where the claude, codex and acp harnesses run it as their relay (tahoma acp-turn).
RUN CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags="-s -w -X github.com/sageox/tahoma/internal/tahoma.commit=$COMMIT -X github.com/sageox/tahoma/internal/tahoma.version=$VERSION" -o /tahoma-darwin-arm64 ./cmd/tahoma

# base, not static: rex is linked against glibc.
FROM gcr.io/distroless/base-debian12:nonroot@sha256:7f0c72cd138b442ae0deeb69c08b1acf5525439ba251a49ad93c320a061567e5
COPY --from=build /usr/local/bin/rex /usr/local/bin/rex
COPY --from=build /tahoma /tahoma
COPY --from=build /tahoma-darwin-arm64 /tahoma-darwin-arm64
ENTRYPOINT ["/tahoma"]
CMD ["serve"]
