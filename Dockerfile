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

FROM alpine:3.22
# Toolchain recipes install compilers and SDKs at runtime; they need curl and a
# C toolchain in the image.
RUN apk add --no-cache ca-certificates git github-cli tzdata build-base curl \
 && adduser -D -u 65532 -h /data bot \
 && mkdir -p /data \
 && chown bot:bot /data
COPY --from=build /out/repo-bot /usr/local/bin/repo-bot
# The bot keeps its workspaces, harnesses and state under one data root. A quick
# start puts its checkout under the data home, so that lands in the volume too.
ENV BROKK_BOT_ROOT=/data
ENV REPO_BOT_DATA=/data/repo-bot
USER bot
WORKDIR /data
ENTRYPOINT ["repo-bot"]
