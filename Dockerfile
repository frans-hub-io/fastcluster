FROM gcr.io/distroless/static-debian13:nonroot
ARG TARGETARCH
COPY bin/operator-linux-${TARGETARCH} /operator
USER 65532:65532
ENTRYPOINT ["/operator"]
