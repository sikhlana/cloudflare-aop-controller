# syntax=docker/dockerfile:1
#
# The release image: goreleaser (.goreleaser.yaml, dockers_v2) builds it for each platform from the binary it built,
# found in the build context under the platform's path. `make image` builds from source with the Dockerfile instead.

# The same base as the Dockerfile's: distroless static on a floating tag, multi-arch, non-root by default.
FROM gcr.io/distroless/static-debian13:nonroot
ARG TARGETPLATFORM
COPY ${TARGETPLATFORM}/cloudflare-aop-controller /app
# distroless's nonroot user by its numeric ID, which the kubelet needs to verify runAsNonRoot.
USER 65532:65532
# Metrics, health probes.
EXPOSE 8090 9090
ENTRYPOINT ["/app"]
CMD ["run"]
