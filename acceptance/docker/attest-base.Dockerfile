# attest-base as a Docker image: the session image Attest's Shuru backend boots, built from the
# same recipe, so a container session reports the base revision a microVM does
# (/etc/attest/base-release). Build context: the installed package's recipe directory,
# node_modules/@sageox/attest/scripts/attest-base; scripts/run.mjs builds it as
# sageox-attest/attest-base-<recipe revision>, again when this file changes.
#
# Debian 13 like Shuru's own rootfs. provision.sh expects curl and xz, which that rootfs carries
# and the slim image does not; they change nothing the revision is derived from.
#
# Pinned by digest (the multi-arch index of debian:trixie-slim): a tag
# moves, and the revision only covers Attest's recipe.
FROM debian:trixie-slim@sha256:a72b4433de1cf7d6bae0c4cee74d0547f58601a643b3375f070c51600d63b6b2
RUN apt-get update \
  && apt-get install -y --no-install-recommends ca-certificates curl xz-utils \
  && rm -rf /var/lib/apt/lists/*
COPY node-version.env provision.sh /attest-recipe/
RUN sh /attest-recipe/provision.sh /attest-recipe
