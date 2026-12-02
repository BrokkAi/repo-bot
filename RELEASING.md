# Releasing Repo Bot

## Current state

There is no release automation in this repository yet. `make build` produces
`bin/repo-bot`, and that is the whole story today. CI checks formatting, tests,
vet and the build; it publishes nothing.

This page describes the intended procedure so the first tag is not improvised,
and it is updated in the same change that adds the automation.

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

The binary refuses to start without a data root and a bearer token; a startup
error naming one of those is a healthy binary, not a broken build.

## Interface compatibility

The bot speaks the bot contract in `internal/botapi` over HTTP. If a release
changes that contract in a way an older peer would misread, raise
`botapi.Version` in the same change. A consumer pinned to an older version must
either keep working or fail cleanly; it must never misread a value.
