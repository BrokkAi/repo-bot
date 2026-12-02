# Repo Bot

Observe a repository, keep the branch it covers healthy, and — once the release
work lands — make sure its releases actually ship.

This repository is a fork of the `repo-bot` package from
[Brokk Town](https://github.com/BrokkAi/brokk-town), extracted into a standalone
module. It is self-contained: the bot contract, storage, process and artifact
helpers it needs are vendored here under `internal/`, so it builds, tests and
releases without the upstream module.

## What it does

One run has two duties.

**inventory** — a complete observation of the repository: the branch this
repository covers, its exact head, every issue, pull request and release, the
commits the branch gained since it was last looked at, and proof of which
commits a published release already contains.

A partial inventory is never reported as a whole one. A paginated read that
cannot be completed is an error, because the consumer would otherwise treat what
is missing as deleted.

**branch health** — read the checks GitHub reports on the branch head and, when
they are failing, repair the branch with one agent attempt and publish the fix.

## Repairing a failing branch

When the head is red the bot runs one agent attempt in a private worktree checked
out at that exact revision, and publishes the result only if it passes the
operator's verification command. The commit is fast-forwarded onto the branch, so
a branch that moved while the agent worked is left alone and observed again on
the next run.

Attempts are budgeted per revision and the budget is spent *before* the agent
starts, so a fast poll cannot start an agent on every tick, and a crash is not
free. A new failing revision starts a fresh budget. A push the repository's
protection rules refuse ends the repair immediately, because no further attempt
could land it.

The repair prompt names the failing checks and what they reported, and instructs
the agent that a check, test or assertion may never be disabled, skipped,
weakened or deleted to reach green. Publishing is the bot's own step; the agent
does not commit, push, or touch Git history.

The bot pushes the repair directly to the branch it covers. Where that branch is
protected, configure the branch's rules and the repository's merge policy
accordingly; this bot does not open a pull request instead.

## Layout

| Path | Contents |
| --- | --- |
| `cmd/repo-bot` | The binary. Serves the bot over the network contract. |
| `internal/repobot` | The bot: observation, branch health, repair, state. |
| `internal/botapi` | The bot contract (request, events, result) and its HTTP server/client. |
| `internal/harness` | ACP harness catalog, download and launch. |
| `internal/artifact`, `internal/osrun`, `internal/durable`, `internal/filelock`, `internal/pathcmp` | Helpers carried over from upstream: path safety and digests, process control, durable writes, locking. |
| `internal/testplatform` | Test helper for platform-specific assertions. |

## Configuration

The package's own fields are:

| Field | Meaning |
| --- | --- |
| `remote`, `branch`, `directory`, `state_directory` | Private checkout and state. |
| `instruction_files` | Repository instruction files handed to the agent. |
| `agent` | ACP command, environment, model and effort. |
| `github.host`, `github.repo` | Enterprise host, or a local mirror's GitHub repository. |
| `timeout`, `poll` | Attempt budget and observation interval. |
| `max_repairs` | Agent attempts allowed per failing revision (1–10). |
| `verify` | Operator command that must pass before a repair is published. |
| `dry_run` | Commit a repair locally without publishing it. |

Defaults: a 1-hour attempt budget, observation every 15 minutes, and at most 3
repair attempts per revision. The bot holds an agent slot only while repairing;
inventory runs without one.

## Build and test

```sh
make build     # bin/repo-bot
make test      # go test -race ./...
make check     # race tests and vet
```

Tests use local Git fixtures and simulated GitHub and ACP outcomes; they never
run a paid model or push to a live repository.

## Roadmap

This fork will grow beyond the upstream bot. Next: shipping releases — watching
the unreleased range and driving a release through preflight, publication and
independent verification, so a repository is not merely kept green but actually
delivers. The upstream `release-bot` package is the reference for that work.

## License

MIT. See [LICENSE](LICENSE) and [NOTICE](NOTICE) for origin and third-party
attribution. This bot began as the standalone `BrokkAi/repo-bot`, was developed
inside Brokk Town, and now continues here.
