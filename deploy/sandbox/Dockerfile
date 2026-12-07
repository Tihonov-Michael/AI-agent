FROM ubuntu:24.04
RUN apt-get update \
    && apt-get install -y --no-install-recommends bash git curl ca-certificates python3 jq ripgrep \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /workspace
