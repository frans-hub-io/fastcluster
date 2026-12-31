FROM gcr.io/distroless/static-debian13:nonroot@sha256:25ac8f0c3b2334a9eb05452266bd4697864a8c8ef0ef71e5e6480d7f92868329
ARG TARGETARCH
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.title="FastCluster" \
      org.opencontainers.image.description="Operator and syncer of FastCluster: virtual Kubernetes clusters with a fixed resource budget" \
      org.opencontainers.image.url="https://fastcluster.franshub.io/" \
      org.opencontainers.image.documentation="https://fastcluster.franshub.io/" \
      org.opencontainers.image.source="https://github.com/frans-hub-io/fastcluster" \
      org.opencontainers.image.vendor="FransHub" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}"
COPY bin/operator-linux-${TARGETARCH} /operator
COPY bin/syncer-linux-${TARGETARCH} /syncer
USER 65532:65532
ENTRYPOINT ["/operator"]
