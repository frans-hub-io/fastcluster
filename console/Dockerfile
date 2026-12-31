ARG NODE_IMAGE=docker.io/library/node:24.22.3-trixie-slim@sha256:af02d57b57719b9657a45199a79264a9437940cd55b3c7b3fc99615654f124a0
ARG RUST_IMAGE=docker.io/library/rust:1.99.1-slim-trixie@sha256:f6c4a35d21dbb3c89d7a8d056c193e94fc09037f2b58dd858b09c39a47dd02d7
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:25ac8f0c3b2334a9eb05452266bd4697864a8c8ef0ef71e5e6480d7f92868329

FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS ui
ARG PLATFORM_REPO=https://github.com/frans-hub-io/franshub-platform
ENV CI=true \
    npm_config_audit=false \
    npm_config_fund=false \
    npm_config_update_notifier=false
RUN apt-get update \
 && apt-get install -y --no-install-recommends git ca-certificates \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src/fastcluster/console
COPY Cargo.toml ./
RUN set -eu; \
    rev=$(sed -n 's/^franshub-[a-z-]* = { git = "https:\/\/github.com\/frans-hub-io\/franshub-platform", rev = "\([0-9a-f]\{40\}\)".*/\1/p' Cargo.toml | sort -u); \
    if [ "$(printf '%s\n' "$rev" | wc -l)" != "1" ] || [ -z "$rev" ]; then \
      echo "Cargo.toml must pin every franshub-* crate to one platform rev, found: $rev" >&2; \
      exit 1; \
    fi; \
    git init -q /src/franshub-platform; \
    git -C /src/franshub-platform fetch -q --depth 1 "$PLATFORM_REPO" "$rev"; \
    git -C /src/franshub-platform checkout -q FETCH_HEAD; \
    cd /src/franshub-platform/packages/ui-shell; \
    npm ci; \
    npm run build
COPY ui ./ui
RUN cd ui && rm -rf dist node_modules && npm ci && npm run build && test -f dist/index.html

FROM ${RUST_IMAGE} AS build
ARG TARGETARCH
RUN apt-get update \
 && apt-get install -y --no-install-recommends musl-tools git ca-certificates \
 && rm -rf /var/lib/apt/lists/*
RUN case "${TARGETARCH:-$(dpkg --print-architecture)}" in \
      amd64) triple=x86_64-unknown-linux-musl ;; \
      arm64) triple=aarch64-unknown-linux-musl ;; \
      *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && rustup target add "${triple}" \
 && echo "${triple}" > /target-triple
RUN cargo install --locked --version 0.7.4 cargo-auditable
WORKDIR /src
COPY Cargo.toml Cargo.lock ./
COPY src ./src
COPY cli ./cli
COPY schemas ./schemas
COPY --from=ui /src/fastcluster/console/ui/dist ./ui/dist
ENV CARGO_INCREMENTAL=0 CARGO_TERM_COLOR=never
RUN triple="$(cat /target-triple)" \
 && RUSTFLAGS="--remap-path-prefix=${CARGO_HOME}=/cargo --remap-path-prefix=/src=/build -C target-feature=+crt-static" \
    cargo auditable build --release --locked --target "${triple}" --bin fastcluster-console \
 && install -D -m 0755 "target/${triple}/release/fastcluster-console" /out/fastcluster-console

FROM ${RUNTIME_IMAGE}
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.title="FastCluster console" \
      org.opencontainers.image.description="Console of FastCluster: web interface, REST API and MCP server for virtual Kubernetes clusters" \
      org.opencontainers.image.url="https://fastcluster.franshub.io/" \
      org.opencontainers.image.documentation="https://fastcluster.franshub.io/" \
      org.opencontainers.image.source="https://github.com/frans-hub-io/fastcluster" \
      org.opencontainers.image.vendor="FransHub" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}"
COPY --from=build /out/fastcluster-console /fastcluster-console
USER 65532:65532
EXPOSE 8080 9090
ENTRYPOINT ["/fastcluster-console"]
CMD ["serve"]
