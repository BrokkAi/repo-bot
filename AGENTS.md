# Agent Guidance

This file applies to the whole repository. It is contributor-facing guidance
for agents working on Repo Bot; it must not contain machine-specific paths,
credentials, deployment state, or private context.

Read `CONTRIBUTING.md` and `RELEASING.md` before changing code or publishing a
release. Keep changes focused, and explain behavior changes in the pull request
or commit message.

## Development

- Use the Go version declared in `go.mod`.
- Format Go changes with `gofmt`.
- Run focused tests while developing, then `make check` before handing off code
  changes.
- Add tests for behavior changes. Documentation-only changes need diff and link
  review.
- Commit `go.mod` and `go.sum` when dependencies change.

## Safety Invariants

- Tests must use local Git fixtures and simulated GitHub or ACP outcomes. They
  must not contact a live GitHub repository, run a paid model, or publish a
  release.
- Never disable, skip, weaken, or delete a check, test, or assertion merely to
  get a green result. Fix the behavior or report the failure.
- Publishing is a distinct, explicit step. A repair or preparation run must not
  publish artifacts.
- Do not expose tokens, private source, or other secrets in code, logs, tests,
  prompts, or commit messages.
- Preserve license and attribution requirements described in `NOTICE`.

## Release-Sensitive Changes

- Treat the agent prompts in `internal/repobot/prompt.go`, release instructions
  in `internal/releasebot/skills/`, and release workflow as part of the
  product's safety boundary.
- Changes that alter what an agent can do need a focused test and an explicit
  explanation of the changed capability.
- If the bot API contract changes incompatibly, update `botapi.Version` in the
  same change.

## Releases

- Follow `RELEASING.md`; do not improvise a separate release path.
- Use semantic versions in the form `vMAJOR.MINOR.PATCH`, with an optional
  prerelease suffix.
- Tag only a commit whose CI run is green. Do not move or delete a published
  tag; publish a new patch release instead.
- Stamp both `main.version` and `internal/repobot.Version` with the same release
  version, and verify the resulting binary before tagging.
- Let the version-tag workflow publish the binaries, container image, checksums,
  license, and notice. Verify the published release and registry artifacts
  afterward.
