ARG BASE_IMAGE
FROM 389791687681.dkr.ecr.eu-west-1.amazonaws.com/taskmon:$BASE_IMAGE AS taskmon

FROM registry.access.redhat.com/ubi9/ubi-minimal:9.9-1797496055@sha256:47b58c9be571650bbf7007cd1a8249889cf72c0bfc2b01e62256284911d9d986
ARG VERSION=dev
LABEL name="taskmon" \
      vendor="WEKA" \
      maintainer="WEKA <kubernetes@weka.io>" \
      version="${VERSION}" \
      release="${VERSION}" \
      summary="WEKA trace session monitor" \
      description="Streams WEKA container traces to WEKA Home during a remote trace session" \
      url="https://www.weka.io"
# The repository LICENSE, passed as the named build context "license" by manual_buildx_push.sh.
COPY --from=license LICENSE /licenses/LICENSE
COPY --link --from=taskmon / /taskmon
COPY --link --from=taskmon /configs /configs
COPY --link entrypoint.sh /entrypoint.sh
# taskmon creates its health socket under /opt/weka/taskmon/server at startup; non-root (and OpenShift's random UID,
# always in group 0) cannot create directories under /opt.
RUN mkdir -p /opt/weka/taskmon/server && chown -R 65532:0 /opt/weka && chmod -R g=u /opt/weka
USER 65532:65532
ENTRYPOINT ["/entrypoint.sh"]
