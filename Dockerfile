# syntax=docker/dockerfile:1
# One binary, plus the tools it shells out to. The bot reads GitHub through the
# `gh` CLI, so the runtime image needs git and gh; it needs no Go toolchain.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X github.com/BrokkAi/repo-bot/internal/repobot.Version=${VERSION}" \
      -o /out/repo-bot ./cmd/repo-bot

FROM ubuntu:24.04
# Toolchain recipes and coding agents need glibc, curl, a C toolchain, Python,
# git and the GitHub CLI. Using Ubuntu slim rather than Alpine/musl avoids
# missing dynamic libraries and lets agents build Rust/Go/Node/Python repos.
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl git tzdata build-essential pkg-config \
      libssl-dev libsqlite3-dev python3 python3-venv gpg \
 && install -d -m 0755 /etc/apt/keyrings \
 && curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
      -o /etc/apt/keyrings/githubcli-archive-keyring.gpg \
 && chmod go+r /etc/apt/keyrings/githubcli-archive-keyring.gpg \
 && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
      > /etc/apt/sources.list.d/github-cli.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends gh \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd -g 65532 bot \
 && useradd -m -u 65532 -g 65532 -d /data -s /bin/bash bot \
 && chown bot:bot /data
COPY --from=build /out/repo-bot /usr/local/bin/repo-bot
# The bot keeps its workspaces, harnesses and state under one data root. A quick
# start puts its checkout under the data home, so that lands in the volume too.
ENV BROKK_BOT_ROOT=/data
ENV REPO_BOT_DATA=/data/repo-bot
USER bot
WORKDIR /data
ENTRYPOINT ["repo-bot"]
