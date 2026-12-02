# Releasing Repo Bot

## Automation

Pushing a tag that starts with `v` runs `.github/workflows/release.yml`. It
builds `repo-bot-linux-amd64`, `repo-bot-linux-arm64`, `SHA256SUMS`, `LICENSE`
and `NOTICE`; builds and pushes the multi-architecture image to
`ghcr.io/brokkai/repo-bot`; and publishes the GitHub release with those assets.
A manual run of the workflow publishes the container image only, under the tag
`edge`, so the pipeline can be checked without cutting a version.

CI is separate: `.github/workflows/ci.yml` checks formatting, race tests, vet and
the build, and publishes nothing. Tag a commit only after that run is green.

## Version identity

There are two version values, deliberately separate, and a release stamps both:

| Value | Where it is reported |
| --- | --- |
| `main.version` (`cmd/repo-bot`) | `--version`, and the server identity handed to whoever connects. |
| `internal/repobot.Version` | The ACP `ClientInfo` version an agent sees for the bot. |

Both are `dev` in a source build, which makes an unstamped binary obvious. Stamp
them together, or a release will name two different versions depending on who
asks:

```sh
VERSION=v0.1.0
go build -ldflags "-X main.version=$VERSION -X github.com/BrokkAi/repo-bot/internal/repobot.Version=$VERSION" \
  -o bin/repo-bot ./cmd/repo-bot
```

Check it before tagging, both paths:

```sh
./bin/repo-bot --version    # the main.version value
```

Ship a binary whose `Version` is not `dev`, so a report from the field can name
the code that produced it. If `--version` prints something like
`v0.0.0-2026...+dirty` instead of your tag, the build had no stamp and fell back
to Go's own build info.

## Tagging

Versions are semantic: `vMAJOR.MINOR.PATCH`, with a prerelease suffix such as
`v0.2.0-rc.1` when the build is not meant to be the default.

```sh
git tag v0.1.0
git push origin v0.1.0
```

Tag only a commit whose CI run is green on `main`. Do not move or delete a
published tag; publish a new patch version instead.

## What a release must contain

- The `repo-bot` binary for each platform you support.
- `LICENSE` and `NOTICE`. The notice is not optional: it carries the origin of
  the code and the Apache-2.0 terms for the ACP registry snapshot, which MIT
  does not cover.
- The version string baked into the binary, per above.

## Before tagging

```sh
make check
make build
./bin/repo-bot --help
```

Server mode refuses to start without a data root and a bearer token; a startup
error naming one of those is a healthy binary, not a broken build. `watch` needs
neither, but it does need a repository and a verification command.

## Interface compatibility

The bot speaks the bot contract in `internal/botapi` over HTTP. If a release
changes that contract in a way an older peer would misread, raise
`botapi.Version` in the same change. A consumer pinned to an older version must
either keep working or fail cleanly; it must never misread a value.
