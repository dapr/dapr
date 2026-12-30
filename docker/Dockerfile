# current directory must be ./dist

FROM gcr.io/distroless/static:nonroot
ARG PKG_FILES
WORKDIR /
COPY /$PKG_FILES /
USER 65532:65532
# The control plane services listen on localhost by default, which is not
# reachable from outside of the container.
ENV DAPR_CONTROL_PLANE_LISTEN_ADDR=0.0.0.0
