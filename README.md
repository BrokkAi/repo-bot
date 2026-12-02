# Repo Bot

Observe a repository, keep the branch it covers healthy, and — once the release
work lands — make sure its releases actually ship.

This repository is a fork of the `repo-bot` package from
[Brokk Town](https://github.com/BrokkAi/brokk-town), extracted into a standalone
module. It is self-contained: the bot contract, storage, process and artifact
helpers it needs are vendored here under `internal/`, so it builds, tests and
releases without the upstream module.

## What it does

One run has three duties.

**inventory** — a complete observation of the repository: the branch this
repository covers, its exact head, every issue, pull request and release, the
commits the branch gained since it was last looked at, and proof of which
commits a published release already contains.

A partial inventory is never reported as a whole one. A paginated read that
cannot be completed is an error, because the consumer would otherwise treat what
is missing as deleted.

**branch health** — read the checks GitHub reports on the branch head and, when
they are failing, repair the branch with one agent attempt and publish the fix.

**release** — when enabled, watch the unreleased range and drive a release
through preparation, preflight, publication and independent verification. It is
off unless `release.enabled` is set, so a bot that only observes and repairs is
unchanged. See [Shipping a release](#shipping-a-release).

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

## Shipping a release

The release duty runs after observation and repair, on the same resolved branch,
so a repair this run published is a candidate for the release rather than a stale
head. It is off by default: set `release.enabled` to turn it on.

A release is four steps, run by the agent under the bot's gates:

1. **prepare** — build the change set for the unreleased commits, using the
   repository's own release procedure. The prepared commit and tag are binding.
2. **preflight** — prove publishability without publishing: build and package for
   every destination, confirm the version is available, and confirm the actual
   publishing identity has permission. A failed check stops the release.
3. **publish** — run the documented publication procedure and reconcile a partial
   result from an earlier attempt rather than republishing blindly.
4. **verify** — independently check the published tag, the required workflow
   runs, the release assets and the registry artifacts before recording success.

Cadence: a **daily** deadline after which unreleased commits are released; a
**burst** of commits inside a window may trigger an early release, provided the
**minimum gap** since the last release has passed and the branch has been
**quiet** long enough; between those rules, a short read-only **triage** session
decides whether the unreleased range needs anything promptly. Triage never blocks
the daily deadline. `assets` and `workflows` name what verification requires.

A failed attempt preserves local work and its failure evidence, and the attempt
budget bounds repeated failures. The duty never weakens checks, force-pushes,
moves or rewrites a published tag, deletes a published release, or changes the
prepared commit during publication: a source, test, build or workflow repair
returns to preparation instead.

### Fixing a failed release

A release that fails for a reason only a change to the repository can fix would
otherwise wait for a person. When the engine spends its own attempt budget, the
bot does that person's job: it repairs the cause of the failure on the branch,
resets the engine's budget, and tries again — up to `release.escalation` rounds.
The repair goes through the same guardrails as a branch repair: a private
worktree, the operator's `verify` command, a fast-forward push, and a prompt that
forbids weakening a check or touching a published tag.

The rounds stop as soon as a repair publishes nothing, so an unfixable release
ends with the failures it collected rather than an endless series of agent runs.
A setup failure, such as an invalid agent command, is never repaired: it is not a
repository problem. The report names any repair commits it published.

### Defaults

The defaults are deliberately generous, because the point of the duty is that a
release goes out:

| Budget | Default | Meaning |
| --- | --- | --- |
| `release.attempts` | 10 | Publication attempts before the engine reports exhausted. |
| `release.escalation` | 5 | Repair-and-retry rounds after that. |
| `max_repairs` | 10 | Agent attempts per failing branch revision, which also bounds the repairs a failed release can spend on one head. |

Lower them where agent runs are expensive; raise them where a missed release
costs more.

The duty keeps a checkout and a state directory of its own, beside this bot's.
It shares neither with the repair worktrees; the two would fight over the same
HEAD.

## Layout

| Path | Contents |
| --- | --- |
| `cmd/repo-bot` | The binary. Serves the bot over the network contract. |
| `internal/repobot` | The bot: observation, branch health, repair, release, state. |
| `internal/releasebot` | The release engine: cadence, preparation, preflight, publication and verification. |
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
| `release` | The release duty. Absent or disabled, the bot never publishes. |

The `release` block:

| Field | Meaning |
| --- | --- |
| `enabled` | Turns the duty on. The only required field. |
| `initial_ref` | Released commit when the repository has no release to discover. |
| `attempts` | Publication attempts before the duty reports exhausted. |
| `escalation` | Repair-and-retry rounds after that, before giving up. |
| `daily`, `minimum_gap`, `quiet`, `burst_window`, `burst` | Cadence. |
| `triage` | Let a read-only session decide whether an early release is warranted. |
| `preflight` | The operator's publishability command. |
| `workflows`, `assets` | What verification requires before a release counts. |

Defaults: a 1-hour attempt budget, observation every 15 minutes, and at most 3
repair attempts per revision. The bot holds an agent slot only while repairing
or releasing; inventory runs without one.

## Build and test

```sh
make build     # bin/repo-bot
make test      # go test -race ./...
make check     # race tests and vet
```

Tests use local Git fixtures and simulated GitHub and ACP outcomes; they never
run a paid model or push to a live repository.

## Roadmap

Done: the release duty, lifted from Brokk Town's `release-bot` and folded in as
this bot's third duty.

Next: a released version, so the binary carries a real version identity (see
[RELEASING.md](RELEASING.md)), and CI publishing the image and archives.

## License

MIT. See [LICENSE](LICENSE) and [NOTICE](NOTICE) for origin and third-party
attribution. This bot began as the standalone `BrokkAi/repo-bot`, was developed
inside Brokk Town, and now continues here.
