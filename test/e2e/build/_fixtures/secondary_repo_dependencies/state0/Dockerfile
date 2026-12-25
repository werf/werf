FROM registry.werf.io/base/alpine:3.21
ARG DEP_NAME
ARG DEP_DIGEST
RUN echo -n "$DEP_NAME" > /dep-name && echo -n "$DEP_DIGEST" > /dep-digest
