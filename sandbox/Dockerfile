FROM golang:1.25-bookworm
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates python3 python3-pip nodejs npm git ripgrep curl && rm -rf /var/lib/apt/lists/*
COPY harness-linux /usr/local/bin/harness
RUN chmod 0555 /usr/local/bin/harness && mkdir -p /workspace /extra /plugins
USER 1000:1000
WORKDIR /workspace
ENV HOME=/tmp/home XDG_CACHE_HOME=/tmp/cache GOPATH=/tmp/go GOCACHE=/tmp/cache/go-build PYTHONDONTWRITEBYTECODE=1
CMD ["/usr/local/bin/harness", "sandbox-proxy", "relay"]
