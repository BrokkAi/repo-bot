# releasebot

The release engine: watch the unreleased range and publish a verified release.

This package is lifted from Brokk Town's `bots/release-bot` (itself the
standalone `BrokkAi/release-bot`). It is internal to this module and is driven
by `internal/repobot` as that bot's release duty; it is not served as a bot of
its own.

A release is four steps, run by the agent under the engine's gates:

1. **prepare** — build the change set for the unreleased commits, using the
   repository's own release procedure. The prepared commit and tag are binding.
   The job target is frozen at start; commits that land after it belong to the
   next release.
2. **preflight** — prove publishability without publishing: build and package
   for every destination, confirm the version is available, and confirm the
   actual publishing identity has permission. A failed check stops the release.
3. **publish** — run the documented publication procedure and reconcile a
   partial result from an earlier attempt rather than republishing blindly.
4. **verify** — independently check the published tag, the required workflow
   runs, the release assets and the registry artifacts before recording success.

`Run` drives one or more cycles; a host that owns the cadence calls it with
`once` set and gets exactly one check. `RunWithAgent` is the same run with the
agent supplied by the caller, which is what makes the engine testable without a
live model.

The prompts the engine gives the agent are the `skills/` Markdown files, which
are embedded into the binary; `docs/protocol.md` records the protocol sources
they and the ACP client follow. The agent receives a preparation or publication
prompt, and separately a read-only triage question; triage never blocks the
daily deadline.

What it never does: weaken checks, force-push, rewrite or move a published tag,
delete a published release, or change the prepared commit during publication. A
source, test, build or workflow repair returns to preparation rather than being
made in the publication step.

The package keeps durable state (`state.json`) and a daemon lock in its own
state directory, and a working copy in its own checkout. A host must give it
directories that no other duty shares.

The ACP runner records each agent session under `sessions/` in that state
directory. `ReadOutput` returns a bounded, display-only tail of the newest
session for a dashboard: agent messages, tool titles, failures and agent
stderr. It deliberately leaves out private reasoning (`agent_thought_chunk`)
and raw tool output, and it never writes to the transcript.
