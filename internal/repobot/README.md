# repobot

Observe one GitHub repository, keep the branch it covers healthy, and (when
enabled) ship releases from it. This package is the implementation behind the
`repo-bot` binary; see the [root README](../../README.md) for installation and
the product overview.

## What it does

One service run has three duties. A standalone `watch` runs **branch health**
and, when enabled, **release**; it skips the inventory, which exists for the
service's view of the repository.

**inventory** — a complete observation of the repository: the branch this bot
covers, its exact head, every issue, pull request and release, the commits the
branch gained since the last observation, and proof of which commits a published
release already contains.

A partial inventory is never reported as a whole one. A paginated read that
cannot be completed is an error, because a caller would otherwise treat what is
missing as deleted.

**branch health** — read the checks GitHub reports on the branch head and, when
they are failing, repair the branch with one agent attempt in a private worktree
and publish the fix only when the operator's `verify` command passes. On a fast
branch the head is usually pending while the last failure is behind it, so a
pull-request repair also scans recent history for the newest failed commit that
no newer green commit has recovered.

**release** — when `release.enabled` is set, drive the unreleased range through
prepare, preflight, publish and independent verify. A release that exhausts its
attempt budget can repair the cause on the branch and retry; see the root
README.

## Repairing a failing branch

When the head is red the bot runs one agent attempt in a private worktree checked
out at that revision, and publishes the result only if it passes the operator's
verification command. A direct push fast-forwards the branch and requires the
exact head: the bot watches the remote and cancels the attempt as soon as the
branch moves, and rechecks the base revision's checks.

With `repair_mode: "pr"` the verified commit goes to a stable
`repo-bot/repair-...` branch and one pull request per failure signature is
opened or updated. A pull request names the revision it fixes, so the base may
move underneath it; the bot does not watch the head for movement and does not
publish a different failure. It abandons the attempt only when the current head
turns green, and if an open repair pull request already exists for the failure
it keeps that request instead of spending another agent attempt.

When the head is pending, the bot scans recent branch history for the newest
commit whose combined checks failed and that no newer green commit has
recovered. It repairs that commit, so a fast branch cannot hide its last known
failure behind a permanently pending head. A pending head no longer clears the
repair budget; only a green head does.

Attempts are budgeted per failure signature and the budget is spent *before* the
agent starts, so a fast poll cannot start an agent on every tick, and a crash is
not free. A new failing revision with the same failing checks keeps the budget; a
different failure starts a fresh one. A push the repository's protection rules
refuse ends the repair immediately, because no further attempt could land it.

The repair prompt names the failing checks and what they reported, and instructs
the agent that a check, test or assertion may never be disabled, skipped,
weakened or deleted to reach green. Publishing is the bot's own step; the agent
does not commit, push, or touch Git history.

A protected branch that refuses direct pushes can use `repair_mode: "pr"`;
release escalation still uses the direct push path, because a pull request
cannot unblock a release retry.

## Configuration

The standalone `watch` command builds this configuration from a file or from
`--repo owner/name`, then `--branch`, `--verify` and `--allow-unverified`
override it. The package's own fields are:

| Field | Meaning |
| --- | --- |
| `remote`, `branch`, `directory`, `state_directory` | Managed Git repository and durable state. |
| `workspace_directory` | Private checkouts for jobs. Defaults to `<state_directory>/workspaces`; the managed repository is never an agent workspace. |
| `instruction_files` | Repository instruction files handed to the agent. |
| `agent` | ACP command, environment, model and effort. |
| `github.host`, `github.repo` | Enterprise host, or a local mirror's GitHub repository. |
| `timeout`, `poll` | Attempt budget and observation interval. |
| `max_repairs` | Agent attempts allowed per failure signature (1–25, default 10). |
| `repair_mode` | Publish a verified repair by `push` (default) or by `pr`. |
| `verify` | Operator command that must pass before a repair is published. Required when the configuration can launch an agent. |
| `allow_unverified` | Publish repairs without `verify`; off by default. |
| `dry_run` | Commit a repair locally without publishing it. |
| `release` | The release duty and its cadence, attempts and escalation budget. |

Defaults: a 1-hour attempt budget, observation every 15 minutes, and at most 10
repair attempts per failure signature.

## Development

```sh
go test -race ./...
go vet ./...
```

Tests use local Git fixtures and simulated GitHub and ACP outcomes; they never
run a paid model or push to a live repository.

## License

MIT. See [LICENSE](../../LICENSE) and [NOTICE](../../NOTICE).
