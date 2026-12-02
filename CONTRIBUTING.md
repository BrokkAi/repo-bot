# Contributing to Repo Bot

Contributions from people using AI tools are welcome. Everyone remains
responsible for the accuracy, safety, licensing, and relevance of their work.
Please follow the [Code of Conduct](CODE_OF_CONDUCT.md).

## Issues and pull requests

Search existing issues and pull requests before opening a new one. For bugs,
include the version or commit, operating system, reproduction steps, expected
behavior, and actual behavior. Redact secrets and private source code from logs
and transcripts. Report vulnerabilities privately as described in
[SECURITY.md](SECURITY.md).

Keep changes focused. Discuss substantial behavior or interface changes with
maintainers before implementing them. A pull request should explain the
problem, resulting behavior, validation performed, and any remaining limits.
Link related issues and update documentation when behavior changes.

## Development and validation

Install the Go version named in `go.mod`. From the repository root:

```sh
make check     # go test -race ./... and go vet ./...
make build     # bin/repo-bot
```

Format Go changes with `gofmt`. Add focused tests for behavior changes; ordinary
documentation changes need only a diff and link review.

Tests must use local Git fixtures and simulated GitHub and ACP outcomes. They
must never reach a live GitHub repository, run a paid model, or publish a
release. That rule is what keeps the suite safe to run on a fork's pull request,
where no credentials are available.

## Working on the agent

The bot runs an ACP agent for two duties: repairing a failing branch, and
driving a release through preparation, preflight, publication and verification.
The repair prompt in `internal/repobot/prompt.go` and the release skills in
`internal/releasebot/skills/` tell the agent that a check, test or assertion may
never be disabled, skipped, weakened or deleted to reach green, and that
publishing is the bot's own step. Prompts are part of the product's safety
story; changes to them deserve a test and a note in the pull request explaining
what an agent could now do that it could not before.

## Licensing and dependencies

This project uses [MIT](LICENSE). By intentionally submitting a contribution for
inclusion, you submit it under the project's license unless you explicitly state
otherwise. Submit only work you have the right to share, and preserve upstream
attribution and notices.

Some material is not MIT and must keep its own terms: the ACP registry snapshot
in `internal/harness/registry.json` and the `acp-go` dependency are both
Apache-2.0. See [NOTICE](NOTICE). If you bring in code from another project,
record its origin and license there.

Commit `go.mod` and `go.sum` when dependencies change.
