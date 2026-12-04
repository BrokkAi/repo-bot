# Repo Bot with rootless Podman and Quadlet

This setup runs one repository under a long-lived `repo-bot watch` process. It
builds a local image with the sandboxed Codex ACP agent, stores the checkout and
state in a Podman volume, and starts the container through a rootless systemd
user service.

The upstream `ghcr.io/brokkai/repo-bot` image contains `repo-bot`, `git` and
`gh`, but not a coding agent or repository build tools. The included
`Containerfile` adds `codex-acp` and the sample's `make check` dependencies.
Add the compiler, runtime and package tools required by your repository.

## 1. Install the Quadlet files

Run these commands as the unprivileged account that will own the podman
container. Podman 4.4 or newer with Quadlet support is required.

Check rootless mode and cgroup v2 before continuing:

```sh
podman info --format '{{.Host.Security.Rootless}} {{.Host.CgroupsVersion}}'
```

The output should start with `true` and end with `v2`.

```sh
mkdir -p ~/.config/repo-bot ~/.config/containers/systemd

install -m 0644 deploy/podman/repo-bot.example.json \
  ~/.config/repo-bot/repo-bot.json

install -m 0644 \
  deploy/podman/Containerfile \
  deploy/podman/repo-bot.build \
  deploy/podman/repo-bot.container \
  ~/.config/containers/systemd/
```

Keep the files in `~/.config/containers/systemd/` together. The `.build` unit
uses that directory as the Containerfile build context.

The container runs as its unprivileged `bot` user, so it must be able to read
the bind-mounted `repo-bot.json`. The file contains no credentials (those are
Podman secrets), so leave it world-readable or adjust the unit's user namespace
to match the host owner.

## 2. Configure the repository

Edit `~/.config/repo-bot/repo-bot.json` and replace:

- `OWNER/REPO` in both `remote` and `github.repo`.
- `branch` if the repository does not use `main`.
- `verify` with the command that proves a repair is good.

The checkout and state paths must remain under `/data`, because that is the only
writable volume exposed to the container. The release duty is omitted, so only
branch repair is enabled.

Commit a repository job file such as `.repo-bot.json` with the repository's
`setup`, `verify` and `release`, and point the deployment config at it with
`"job": ".repo-bot.json"`. The bot clones the repository, reads the job file at
the observed head, and runs the setup steps in a clean worktree before repair or
release:

```json
{
  "setup": [{"uses": "rust", "with": {"version": "1.85.0"}}],
  "verify": ["cargo", "test"],
  "release": {"enabled": true, "workflows": ["release.yml"]}
}
```

Custom tools are `run` steps; relative scripts come from the checkout, and a
company can mount an absolute job file instead. Setup steps contribute PATH and
environment variables to the agent and `verify`; secrets are only passed when a
step declares them. For a branch that moves quickly or is protected, set
`"repair_mode": "pr"` so verified repairs arrive as a pull request instead of a
fast-forward push. The published image includes `curl` and a C toolchain; add
any additional system packages the repository needs to the installed
`~/.config/containers/systemd/Containerfile`.

Pin the Codex mode to `agent` in the config. That is Codex's workspace-write
sandbox with network access disabled by default and automatic review for unsafe
actions.

## 3. Create the credentials

Export the credentials in the shell that runs these commands:

```sh
export GH_TOKEN=...
export OPENAI_API_KEY=...

podman secret create --env=true repo-bot-gh GH_TOKEN
podman secret create --env=true repo-bot-openai OPENAI_API_KEY
```

`GH_TOKEN` is used by both `gh` and the Git credential helper in the image.
`OPENAI_API_KEY` is inherited by `codex-acp`. Use a GitHub token limited to the
one repository; do not put either credential in the JSON file. The example's
`agent.auth_method` setting makes the bot select Codex's `api-key`
authentication method on every agent launch.

If the secrets already exist, update or recreate them with `podman secret`.
Restart the bot after changing a secret.

## 4. Start it

Enable lingering once so the rootless user service can start after boot without
an active login session:

```sh
sudo loginctl enable-linger "$USER"
systemctl --user daemon-reload
systemctl --user enable --now repo-bot.service
```

Quadlet builds the derived image through `repo-bot.build`, then starts
`repo-bot.container`. The first start can take several minutes while the image
builds and npm packages download.

Check the service and follow the bot:

```sh
systemctl --user status repo-bot.service
podman logs -f repo-bot
```

The first useful log lines should include `Observed repository` and
`Branch health`. If they do not appear, inspect:

```sh
podman logs repo-bot
journalctl --user -u repo-bot.service
journalctl --user -u repo-bot-build.service
systemctl --user cat repo-bot.service
```

## Updating the image or config

After changing `repo-bot.build` or `repo-bot.container`, reload the generated
units:

```sh
systemctl --user daemon-reload
```

After changing the installed `Containerfile`, or after the reload above, rebuild
the image and restart the bot:

```sh
systemctl --user restart repo-bot-build.service
systemctl --user restart repo-bot.service
```

After changing `~/.config/repo-bot/repo-bot.json`, restart only the bot:

```sh
systemctl --user restart repo-bot.service
```

The `repo-bot-data` Podman volume retains the checkout, repair worktree and
saved observations across restarts.
