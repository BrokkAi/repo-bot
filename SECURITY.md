# Security Policy

Report suspected vulnerabilities privately to
[feedback@brokk.ai](mailto:feedback@brokk.ai). Include the affected version or
commit, impact, and steps to reproduce. Remove credentials, personal data, and
private repository contents from reports and logs.

Do not post vulnerabilities or working exploits in public issues. Use public
issues for ordinary bugs; see [CONTRIBUTING.md](CONTRIBUTING.md).

## How this bot touches your systems

Repo Bot is not a passive observer. Treat it as trusted automation with the
privileges you give it:

- It launches a coding agent, which runs commands with the permissions of the
  account and container the bot runs in.
- It pushes commits to the branch it covers. The repair is a real commit on a
  real branch, made by the bot's own Git identity, not a pull request.
- It reads and writes a private checkout and a state directory under its data
  root.
- It authenticates to GitHub with a token resolved per run, and serves its
  network API to a bearer token.

Run it in an isolated environment for untrusted repositories, and give its
GitHub token the narrowest scope that lets it read the repository and push to
the one branch it covers.

## Known boundaries

- The bot does not open pull requests for repairs; it pushes directly. Branch
  protection that refuses the push ends the repair, which the bot reports as
  unrepairable rather than working around.
- The repair prompt forbids weakening checks, tests or CI configuration. That is
  an instruction to a model, not a sandbox: the operator's `verify` command and
  branch protection are the enforcement.
- Logs, prompts and agent transcripts are not a safe place for secrets: they may
  reach stderr in standalone watch mode or cross the bot contract as events.
  Never put tokens or other credentials in configuration, prompts or fixtures.
