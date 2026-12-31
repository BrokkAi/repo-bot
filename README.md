# Repo Bot

**Your default branch breaks. Nobody notices for a day. Repo Bot notices in
fifteen minutes — and fixes it.**

[![CI](https://github.com/BrokkAi/repo-bot/actions/workflows/ci.yml/badge.svg)](https://github.com/BrokkAi/repo-bot/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/BrokkAi/repo-bot)](https://github.com/BrokkAi/repo-bot/releases/latest)
[![License](https://img.shields.io/github/license/BrokkAi/repo-bot)](LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/BrokkAi/repo-bot)](go.mod)
[![Platform](https://img.shields.io/badge/platform-linux-lightgrey)](#install)

Repo Bot is an autonomous maintenance agent for a GitHub repository. It watches
the branch it covers, and when the checks on that branch go red it starts a
coding agent in a private worktree, fixes the cause, verifies the fix, and pushes
it. When you let it, it also ships your releases — and repairs a release that
failed, instead of waiting for a human to notice.

It runs as one Go binary, speaks the [Agent Client Protocol](https://agentclientprotocol.com)
to whichever agent you point it at, and needs no server, database or dashboard.

```console
$ repo-bot watch --config repo-bot.json
INFO Observed repository repository=acme/api branch=main head=ca69756a
INFO Branch health state=repaired failing="[build test]" pushed=8d41f0c2
```

## Why

A red default branch is the most expensive kind of quiet failure. Merges queue
up behind it, releases stop, and the fix usually waits for whoever notices first.

Repo Bot closes that loop without a human in the path, and with a strong opinion
about how: **the agent may fix the cause, never the check.** Disabling a test,
skipping an assertion or editing CI to stop running a job is forbidden by the
instructions the agent is given, the repair only publishes if your own
verification command passes, and a protected branch that refuses the push ends
the attempt instead of being worked around.

## What it does

| Duty | What happens |
| --- | --- |
| **Inventory** | One complete observation of the branch: its exact head, every issue, pull request and release, the commits gained since the last look, and proof of which commits a published release already contains. A partial read is an error, never a half-truth. |
| **Branch health** | Reads the checks GitHub reports on the head. If the head is failing, repair that revision. If the head is still pending, look back for the newest failed commit that no newer green commit has recovered, and repair that. A verified repair is published by pull request (or fast-forward push when configured). |
| **Release** *(opt-in)* | Watches the unreleased range and drives a release through preparation, preflight, publication and independent verification. If it fails, repair and retry — up to a configurable budget. |

A standalone `watch` runs branch health against the branch it covers, plus the
release duty when it is enabled. The inventory is what the managed service
consumes; `watch` does not read it.

```mermaid
flowchart LR
    A[observe repository] --> B{checks green?}
    B -- yes --> C{release due?}
    B -- no --> D[private worktree<br/>at failing revision]
    D --> E[agent repairs the cause]
    E --> F{verify passes?}
    F -- no --> G[report, spend an attempt]
    F -- yes --> H[fast-forward push]
    H --> C
    C -- no --> A
    C -- yes --> I[prepare -> preflight<br/>-> publish -> verify]
    I -- failed --> J[repair the cause<br/>and retry]
    J --> I
```

## Install

Grab a binary from the [latest release](https://github.com/BrokkAi/repo-bot/releases/latest):

```sh
curl -fsSL -o repo-bot https://github.com/BrokkAi/repo-bot/releases/latest/download/repo-bot-linux-amd64
chmod +x repo-bot && sudo mv repo-bot /usr/local/bin/
repo-bot --version
```

Or build it. You need Go 1.27 or newer:

```sh
git clone https://github.com/BrokkAi/repo-bot && cd repo-bot
make build && ./bin/repo-bot --version
```

Or use the container image, which ships `git` and the `gh` CLI:

```sh
docker run --rm -e GH_TOKEN -v repo-bot-data:/data ghcr.io/brokkai/repo-bot:latest \
  watch --repo acme/api --verify "make check"
```

The volume matters: the checkout and the saved observations live under the data
root, and a container without one rediscovers everything on every start.

For a rootless Podman deployment with Quadlet, a local image build, the Codex
ACP agent, Podman secrets and a persistent data volume, see
[`deploy/podman/README.md`](deploy/podman/README.md). That example runs one
repository in unattended `watch` mode.

## Quick start

No configuration file. Authenticate `gh` once — Repo Bot reads GitHub through
it — and name the repository and the command that proves a repair is good:

```sh
gh auth login
repo-bot watch --repo acme/api --verify "make check"
```

That is the whole setup — with one prerequisite: Repo Bot needs a coding agent that
speaks ACP, such as `codex-acp`, on `PATH`. That is the default `agent.command`;
everything else it infers. It builds the remote from the name, asks GitHub for the
repository's default branch rather than guessing `main`, and keeps its checkout
and state under `~/.local/share/repo-bot/acme/api/`. Add `--once` to observe a
single time and exit, which is what you want from cron or a Kubernetes CronJob.

```
$ repo-bot watch --repo BrokkAi/repo-bot --verify "make check" --once
INFO Observed repository repository=BrokkAi/repo-bot branch=main head=ff65dd68
INFO Branch health state=green
```

Useful flags: `--branch` to cover a branch other than the default, `--data` to
move the working directories, `--log-level debug` for detail.

### A configuration file

Reach for `--config` when you need the parts that cannot be inferred: the release
duty, a specific agent, instruction files, or a tight cadence.

```json
{
  "remote": "https://github.com/acme/api.git",
  "branch": "main",
  "directory": "var/checkout",
  "state_directory": "var/state",
  "workspace_directory": "var/workspaces",
  "github": {"host": "github.com", "repo": "acme/api"},
  "agent": {"command": ["codex-acp"]},
  "verify": ["make", "check"],
  "release": {"enabled": true}
}
```

```sh
repo-bot watch --config repo-bot.json
```

Use either `--config` or `--repo`. With `--config`, set the directories in the
file instead of passing `--data`. You can still override `--branch` and
`--verify` or run once with `--once`.

`--verify` splits quoted arguments without shell expansion. For example,
`--verify 'make "check docs"'` passes `check docs` as one argument. Close
each quote and double a trailing backslash outside single quotes.

### Running as a service

`repo-bot` with no subcommand serves the bot over HTTP instead, for a controller
that schedules runs itself:

```sh
repo-bot --root /var/lib/repo-bot --token-file /run/secrets/bot-token --listen :8080
```

The endpoints are `GET /v1/healthz`, `GET /v1/identity`, `POST /v1/run`,
`POST /v1/cancel` and `POST /v1/storage`; every one but `healthz` needs the
bearer token. The bot refuses to start without a data root and a token of at
least 16 characters.

## Status dashboard

`watch` serves a small read-only dashboard on loopback by default:

```sh
repo-bot watch --config repo-bot.json
```

It listens on `https://127.0.0.1:8090`. Pass `--ui-address` to bind somewhere
else, or an empty value (`--ui-address=`) to turn it off.

The dashboard speaks HTTPS by default. Without a configured certificate it
generates a self-signed one at startup, so the browser warns until you accept
it; the certificate is fresh on every start, so the warning returns after a
restart. To serve a trusted or long-lived certificate, pass a PEM certificate
and key:

```sh
repo-bot watch --config repo-bot.json \
  --ui-cert /etc/repo-bot/dashboard.crt --ui-key /etc/repo-bot/dashboard.key
```

The two flags must be set together.

To serve plain HTTP instead — for a loopback binding or a TLS-terminating
reverse proxy — pass `--ui-http`:

```sh
repo-bot watch --config repo-bot.json --ui-http
```

`--ui-http` cannot be combined with `--ui-cert` or `--ui-key`.

It shows the covered branch, current head, health and failing checks, repair
attempts, the release duty's state, and the last twenty observations. A release
job gets its own section: the tag, the full target commit it is releasing, the
prepared or released commit, the phase, work branch, attempt count, start and
next-attempt times, failure detail, and a link to a published release. The live
line follows release work through preparation, validation and publication, so a
long preflight reports its actual phase instead of the label the duty started
with. While a release job is pending, the section also shows the end of the
newest release agent session: the agent's visible messages, tool titles, and
errors, with a timestamp for the last update. Private reasoning and raw tool
output are not shown. The page subscribes to `/api/status/stream`, which sends
the whole snapshot as a server-sent event whenever the live phase or saved state
changes; the browser reconnects on its own after the bot restarts.
`/api/status` returns the same snapshot as plain JSON for scripts, and
`/healthz` answers over the same listener for a liveness probe. The dashboard
never writes state and has no authentication, which is why the default binds
loopback. The agent output can contain repository or command text, so keep the
listener on loopback or put an authenticating proxy in front of it.

In a container the default loopback listener is not reachable from outside;
listen on all interfaces and publish only the host's loopback:

```ini
Exec=watch --config /etc/repo-bot/repo-bot.json --ui-address=0.0.0.0:8090
PublishPort=127.0.0.1:8090:8090
```

To serve your own certificate from a container, mount the PEM files and add
`--ui-cert` and `--ui-key` to the `Exec` line. To let a proxy terminate TLS
instead, add `--ui-http`.

## Safety rails

A bot that pushes to your default branch deserves scrutiny. These are the
guarantees, not aspirations:

- **The agent never commits or pushes.** It leaves a working tree; Repo Bot
  commits, verifies and fast-forwards. The agent cannot rewrite history.
- **A repair is published only if `verify` passes.** Repo Bot refuses to start a
  configuration that can launch an agent but names no verification command, so it
  cannot push work nobody checked. A repository with no meaningful check can opt
  out with `allow_unverified`.
- **A repair only publishes on its base.** If the branch moves while the agent
  works, the attempt is canceled; a direct push is fast-forward only, and a
  pull request is not opened for a revision the branch has left behind.
- **Attempts are budgeted per failure signature, and spent before the agent
  starts.** A tight poll cannot start an agent on every tick, and a crash is
  not free.
- **Protection wins.** A push refused by branch protection ends the repair
  immediately, because no further attempt could land.
- **The prompt forbids fixing the check.** A test, assertion or CI job may never
  be disabled, skipped, weakened or deleted to reach green.
- **A dry run is a real run.** `dry_run` commits locally and publishes nothing.

The prompts are part of the product's safety story, and changes to them get a
test and an explanation in the pull request. See [CONTRIBUTING.md](CONTRIBUTING.md).

## Shipping releases

Off by default. Turn it on with `release.enabled`, and Repo Bot will watch the
unreleased range and drive a release through four ordered steps:

1. **prepare** — build the change set from the unreleased commits using *your*
   repository's release procedure. The prepared commit and tag are binding.
2. **preflight** — prove publishability without publishing: build and package
   for every destination, confirm the version is available, confirm the real
   publishing identity has permission. A failed check stops the release.
3. **publish** — run the documented procedure, and reconcile a partial result
   from an earlier attempt rather than republishing blindly.
4. **verify** — independently check the published tag, the required workflow
   runs, the release assets and the registry artifacts before recording success.

Cadence is a **daily deadline**, optionally accelerated by a **burst** of commits
when the **minimum gap** has passed and the branch has been **quiet** long
enough. Between those rules a short read-only **triage** session decides whether
the unreleased range needs anything sooner. Triage never blocks the deadline.

### When a release fails

A release that fails for a reason only a code change can fix used to wait for a
person. Now, when the engine spends its attempt budget, Repo Bot repairs the
cause on the branch, resets the budget and tries again — up to
`release.escalation` rounds, through the same verified worktree and
fast-forward path as any other repair.

It stops as soon as a repair publishes nothing, so an unfixable release ends with
the failures it collected rather than an endless series of agent runs. A setup
failure, such as an invalid agent command, is never "repaired": that is not a
repository problem.

The budgets are deliberately generous, because the point is that the release goes
out:

| Budget | Default | Meaning |
| --- | --- | --- |
| `release.attempts` | 10 | Publication attempts before the engine reports exhausted. |
| `release.escalation` | 5 | Repair-and-retry rounds after that. |
| `max_repairs` | 10 | Agent attempts per failing branch revision (cap 25). |

Lower them where agent runs are expensive; raise them where a missed release
costs more.

## Configuration

| Field | Meaning |
| --- | --- |
| `remote`, `branch` | The repository to work on, and the branch it covers. |
| `directory`, `state_directory` | Managed Git repository and durable state. |
| `workspace_directory` | Private checkouts for jobs. Defaults to `<state_directory>/workspaces`; the managed repository is never an agent workspace. |
| `instruction_files` | Repository files handed to the agent, such as `AGENTS.md`. |
| `agent` | ACP command, environment, model and effort. |
| `github.host`, `github.repo` | Enterprise host, or the repository's `owner/name`. |
| `timeout`, `poll` | Per-attempt budget and observation interval. |
| `max_repairs` | Agent attempts per failure signature (1–25). A new head with the same failing checks keeps the budget. |
| `repair_mode` | Publish a verified repair by `push` (default) or by `pr`. |
| `verify` | Command that must pass before a repair is published. Required unless the configuration launches no agent. |
| `job` | Path to the repository job definition. A relative path is read from the checked-out revision; an absolute path is read from a mounted file. |
| `setup` | Deployment-level setup fallback used when no job file is named. |
| `allow_unverified` | Publish a repair with no `verify`. Off by default; for repositories with no meaningful check. |
| `dry_run` | Commit a repair locally without publishing it. |
| `release` | The release duty; absent or disabled, no release is ever published (branch repairs still are). |

The `release` block:

| Field | Meaning |
| --- | --- |
| `enabled` | Turn the duty on. |
| `initial_ref` | Released commit to start from when there is no release to discover. |
| `attempts`, `escalation` | Retry budgets, above. |
| `daily`, `minimum_gap`, `quiet`, `burst_window`, `burst` | Cadence. |
| `triage` | Let a read-only session decide whether an early release is warranted. |
| `preflight` | Publishability command run before publishing. |
| `workflows`, `assets` | What must exist for a release to count as verified. |

### Repository job definition

The deployment config says where the bot runs: repository, branch, data
directories, agent and credentials. The repository job file says what the
repository needs: setup steps, verification, instruction files and release
cadence. Point `job` at it:

```json
"job": ".repo-bot.json"
```

A relative `job` is read from the checked-out revision, so changing a toolchain
or setup script is a reviewed change in the repository. An absolute `job` is
read from a mounted file for a company runner that keeps its job definition in
the deployment.

```json
{
  "setup": [
    {"uses": "rust", "with": {"version": "1.85.0"}},
    {"name": "acme-proto", "run": ["./scripts/install-acme-proto"]}
  ],
  "verify": ["cargo", "test"],
  "release": {"enabled": true, "workflows": ["release.yml"]}
}
```

`setup` is an ordered step list:

- `uses` runs a packaged installer. `with.version` is chosen by the job, so two
  projects can select different Rust releases. The packaged actions are `rust`
  and `go`; `repo-bot toolchain list` shows them and their defaults.
- `run` runs any command, in a clean checkout at the observed head. Relative
  paths resolve in the checkout, so company-local installer scripts live with
  the code. `env` declares the environment a step receives; values may reference
  the bot's environment as `${NAME}`. Secrets are not inherited implicitly.

The bot checks out first, reads the job file at the resolved head, runs setup in
a clean worktree, then observes, repairs and releases. Setup runs once per
distinct definition; changing a step or a local script reruns it. Canned
installs live under `<state_directory>/tools/<action>/<version>` and are shared
by later runs.

Custom steps get `REPO_BOT_TOOLS_DIR` and two files for contributing to later
steps and to the agent and `verify`: append directories to `$REPO_BOT_PATH` and
`KEY=VALUE` pairs to `$REPO_BOT_ENV`. The bot and every child process then see
the same PATH and environment.

The image needs `curl` and a C toolchain for the packaged actions; the published
image includes them. Add any other system packages the repository needs to the
deployment image.

### Fast-moving branches

Three rules keep a rapidly moving branch from wasting agent time:

- The repair budget belongs to the **failure**, not the revision. The signature
  is the sorted failing check names and conclusions; a new head with the same
  failure keeps the same budget, while a different failure starts a fresh one.
- Before the agent starts, the bot fetches the branch and refuses to repair a
  revision the branch has already moved past. It keeps watching the branch
  while the agent and verification run and cancels an attempt whose base is
  superseded, then checks again before publishing. A repair built on a stale
  base is reported as superseded rather than pushed or opened as a pull
  request.
- While the agent works, the bot also rechecks the checks on its base revision.
  If they turn green or report a different failure, the attempt is canceled
  before verification or publication; a CI re-run on the same commit is enough.

For a branch that moves faster than a repair can land, or that refuses direct
pushes, set:

```json
"repair_mode": "pr",
"timeout": "1h",
"max_repairs": 3
```

The bot pushes the verified repair to a stable `repo-bot/repair-...` branch and
opens or updates one pull request for the failure signature. CI and the merge
queue then validate and merge it without a fast-forward race. Release escalation
repairs still use the direct push path, because a pull request cannot unblock a
release retry.

Defaults: a one-hour attempt budget, an observation every fifteen minutes, ten
repair attempts per failure signature, and the release duty off.

Every duty runs in its own checkout under `workspace_directory`: a health repair
gets a fresh one per attempt, a release escalation gets its own, setup has a
reused cache, and the release engine has a dedicated one. The `directory` is the
managed Git repository those checkouts borrow objects from; it is never an
agent's working directory, so one job's unfinished edits cannot wedge another.
The release engine keeps a state directory of its own as well, so its work
branch never fights the repair checkouts over `HEAD`.

See [`internal/repobot/repo-bot.example.json`](internal/repobot/repo-bot.example.json)
for a complete file.

## Development

```sh
make build     # bin/repo-bot
make test      # go test -race ./...
make check     # race tests and vet
make image     # container image
```

Tests use local Git fixtures and simulated GitHub and ACP outcomes. They never
call a live GitHub repository, run a paid model, or publish anything, which is
what makes the suite safe to run on a fork's pull request.

```
cmd/repo-bot          the binary: watch mode, or the network contract
internal/repobot      observation, branch health, repair, release, state
internal/releasebot   the release engine: cadence, preflight, publication, verification
internal/botapi       the bot contract and its HTTP server and client
internal/harness      ACP harness catalog, download and launch
```

## Origin

Repo Bot began as a standalone project, was developed inside
[Brokk Town](https://github.com/BrokkAi/brokk-town) as `bots/repo-bot`, and now
continues here on its own. The pre-monorepo tree is preserved at the
`legacy/pre-monorepo` tag. The release engine is lifted from Brokk Town's
`release-bot`.

## License

MIT. See [LICENSE](LICENSE) and [NOTICE](NOTICE). The ACP registry snapshot in
`internal/harness/registry.json` and the `acp-go` dependency keep their
Apache-2.0 terms; everything else here is MIT.
