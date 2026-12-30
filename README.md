# StackBridge

StackBridge lets a coding agent start, stop, and inspect your local Compose projects without giving it access to the Docker or Podman socket. The agent sends requests through the exchange inbox. StackBridge handles them on your host and asks you to review Compose changes when needed.

## How it works

```text
┌──────────────────────────────────────────┐
│ Coding agent · inside its container      │
└────────────────────┬─────────────────────┘
                     │ Request: start tiny-demo
                     ▼
┌──────────────────────────────────────────┐
│ Exchange inbox · shared host folder      │
│ stackbridge-exchange-inbox/              │
│ Agent writes JSON to requests/           │
│ Host writes JSON replies to results/     │
└────────────────────┬─────────────────────┘
                     ▼
┌──────────────────────────────────────────┐
│ StackBridge · on your host               │
│ Checks project rules and asks you to     │
│ review Compose changes when needed.      │
└────────────────────┬─────────────────────┘
                     │ Runs Compose
                     ▼
┌──────────────────────────────────────────┐
│ Docker or Podman                         │
│ Starts the app containers: web + cache   │
└──────────────────────────────────────────┘
```

StackBridge reads requests from the exchange inbox on the host. The agent reads replies from the same folder through its container mount. The agent container and the app containers are separate.

## Quickstart

### 1. Build StackBridge

Install Go 1.24 or newer and `make`. Run the build commands from the StackBridge source directory.

**On an Apple Silicon Mac:**

```sh
make build-mac
mkdir -p "$HOME/.local/bin"
install -m 0755 bin/stackbridge-macos-arm64 "$HOME/.local/bin/stackbridge"
```

**On a Linux host:** run `make install`.

Make sure `$HOME/.local/bin` is on your `PATH`. Keep the host binary outside any project directory you share with the agent.

**For the agent container:** build a Linux binary that matches the container's architecture. Use `arm64` for ARM64 or change it to `amd64` for x86-64:

```sh
make GOOS=linux GOARCH=arm64 BIN=bin/stackbridge-agent build
```

### 2. Set up your host

Make sure your container engine and its Compose command are available on the host. If you use Podman on macOS, start your Podman Machine first.

Host commands that use configuration require an absolute data root. For a checkout at `/Volumes/Dev/stackbridge`, set it before running setup:

```sh
export STACKBRIDGE_ROOT=/Volumes/Dev/stackbridge/.stackbridge
stackbridge setup --engine docker   # or: stackbridge setup --engine podman
stackbridge paths
```

Keep `STACKBRIDGE_ROOT` in the environment for host commands, or pass `--root` with the same absolute path. Config and state go under `.stackbridge/config/` and `.stackbridge/state/`. When the root is named `.stackbridge`, the exchange inbox goes alongside the checkout (`/Volumes/Dev/stackbridge-exchange-inbox/` in this example). For other root names, it goes alongside the root itself. Set `exchange_inbox` under `[helper]` in `config/config.toml` to override it.

```text
/Volumes/Dev/
├── stackbridge/                     # Source checkout
│   └── .stackbridge/                # Git-ignored, host only
│       ├── config/
│       │   ├── config.toml          # Host settings
│       │   ├── projects/            # Project registrations
│       │   └── approvals/           # Approved settings per project
│       └── state/
│           ├── audit.log            # Host activity log
│           ├── reviews/             # Pending reviews
│           ├── compose-snapshots/   # Saved Compose configurations
│           ├── build-logs/          # Captured build and startup output
│           └── serve.log            # Detached server activity
└── stackbridge-exchange-inbox/      # Mounted into the agent container
    ├── requests/                    # JSON requests written by the agent
    ├── build-log-requests/          # JSON requests for build logs
    └── results/                     # JSON replies written by the host
```

Setup creates the config and state directories and the three exchange queues. The audit log and state subdirectories appear as StackBridge uses them.

The exchange inbox is the host directory mounted read/write into the agent container. The agent writes JSON messages to `requests/` and `build-log-requests/`. StackBridge reads them on the host and writes JSON replies to `results/`, where the agent picks them up.

Mount only the shared folder into the agent. If you also share or register the entire StackBridge checkout, choose a private root outside the checkout. `stackbridge agent-mount` sets `STACKBRIDGE_EXCHANGE_INBOX=/run/stackbridge` in the agent container. To use a different mount for a single command, pass its container path with `--dir`, for example `stackbridge request tiny-demo check --dir /run/stackbridge`.

### 3. Try it with Tiny Demo

**On the host:** create the folder `~/dev/tiny-demo` and save this as `compose.yaml` inside it:

```yaml
services:
  web:
    image: nginx:1.28-alpine
    ports:
      - "127.0.0.1:8088:80"
  cache:
    image: redis:7-alpine
```

Register the app and press `a` to approve its configuration. Then run `agent-mount` against the Compose file that starts your **coding agent**:

```sh
stackbridge add-project ~/dev/tiny-demo --name tiny-demo
stackbridge agent-mount /path/to/agent/compose.yaml
```

Select the agent service, then recreate its container to apply the shared folder mount. If you also want the agent to read or edit the app files, share the `tiny-demo` directory separately.

If a checkout has multiple Compose files, `add-project` lets you pick one or more files. Enter comma-separated numbers (e.g. `1,3`), with the base file first and overrides after it. You can also specify checkout-relative files with `-f` (or `--file`):

```sh
# Select just the development file.
stackbridge add-project ~/dev/calendar-merger --name calendar-dev -f docker-compose.dev.yml

# Layer a test override on top of the development file.
stackbridge add-project ~/dev/calendar-merger --name calendar-test \
  -f docker-compose.dev.yml -f docker-compose.test.yml
```

StackBridge saves the selected files in `compose_files` and uses them in that order when reviewing the registration. Without a terminal, use `-f` when several files are found and there is no standard base file. Standard filenames such as `compose.yaml` still work without `-f`, including a matching `.override` file.

From the StackBridge source directory, copy the Linux binary into the running agent container. Replace `my-agent` with its name and use `podman cp` if Podman runs that container:

```sh
docker cp bin/stackbridge-agent my-agent:/usr/local/bin/stackbridge
```

To keep the binary across container recreations, add it to the agent image or mount it at `/usr/local/bin/stackbridge`.

Run `stackbridge serve` on the host for live activity and approval prompts. To run it in the background instead:

```sh
stackbridge serve -d       # or: stackbridge serve --detach
stackbridge status
stackbridge stop
```

With no `STACKBRIDGE_ROOT` or `--root`, `status` lists your running servers and `stop` stops the server if exactly one is running. If several are running, pass `--root` to choose which one to stop. `status` shows each running server's version, config root, and dashboard settings. `stackbridge --version` prints the version of the CLI binary itself and needs no configuration.

Detached activity goes to `state/serve.log` under the selected root (or under `state_dir` if set). Use `stackbridge review` for approvals, or start with `serve -d --web` and the dashboard credentials. `stackbridge stop` works for both foreground and detached servers.

**Inside the agent container:** ask StackBridge to validate the Compose file:

```sh
stackbridge request tiny-demo check
```

A successful check reports `would start 2 services` without starting any containers.

## Everyday commands

Inside the agent container, run `stackbridge request <project> <action>`. Use the name you registered with `stackbridge add-project`.

| Action | What it does |
|---|---|
| `check` | Validate Compose without starting or stopping containers. |
| `up --arg commit="$COMMIT"` | Start or relaunch the stack. Add `--arg build=true` if builds are allowed. |
| `start --arg service=cache --arg commit="$COMMIT"` | Start just `cache`, without building images or starting dependencies. |
| `stop --arg service=cache` | Stop just `cache`, keeping its container. |
| `rebuild --arg service=web --arg commit="$COMMIT"` | Rebuild and relaunch just `web`, if builds are allowed. |
| `status` / `health` | See container states or health check results. |
| `logs --arg service=web --arg lines=20` | Read recent service logs. Use `build-logs` for build and startup output. |
| `down` | Stop and remove the stack's containers, keeping data volumes. |

`up`, `start`, and `rebuild` require `COMMIT` to match the full Git `HEAD` hash of the registered checkout. StackBridge can still use uncommitted edits in that checkout. Add `--json` for machine-readable results. For the full command list, run `stackbridge agent-help` or see the [agent guide](AGENT.md).

If multiple Compose files are registered, `check`, `up`, `start`, and `rebuild` require an explicit selection. Pass `--arg compose_files=docker-compose.dev.yml` for one file, or `--arg compose_files=docker-compose.dev.yml,docker-compose.test.yml` to merge both, base first. The host command `stackbridge check` takes repeatable `-f` flags instead. Relaunching with a different selection replaces the previous stack under the same registered name.

### Run approved jobs

Register named jobs for tasks like migrations or health checks. The host configuration specifies the command and service; the agent requests the job by name. Jobs run inside a running app service container. StackBridge doesn't support custom commands that run directly on the host.

For a registered project named `example` with a Redis service named `cache`, use `stackbridge paths` on the host to find the **Project configs** directory, then add this to `example.toml` there:

```toml
[jobs.ping-cache]
enabled = true
service = "cache"
command = ["redis-cli", "ping"]
```

While `cache` is running, the agent can run `stackbridge request example job --arg name=ping-cache` to get `PONG`. If you register a job with `enabled = false`, requesting it asks you to approve enabling it. The agent can retry the job after approval.

## Approvals and troubleshooting

- **Compose changed?** Look for a prompt in `stackbridge serve`. Press `a` to approve and continue the original request, or `r` to reject it. Use `stackbridge review` on the host to see pending approvals.
- **Client timed out?** The host may still be working or waiting for approval. Run `stackbridge result <request-id>` before retrying.
- **Need more detail?** On the host, run `stackbridge audit --project tiny-demo --tail 10` for recent activity or `stackbridge build-logs tiny-demo --tail 50` for launch output. Run `stackbridge paths` to find configuration and logs.

Keep the engine socket, host configuration, and audit logs private. StackBridge controls which requests reach the engine, but it does not provide complete filesystem confinement. See [design decisions](DECISIONS.md) for details.

## Optional: Remote approvals and logs

On the host, start `serve` with the web dashboard enabled. Set a username and an 8–24 character password; neither has a default.

```sh
STACKBRIDGE_WEB_USER=alex STACKBRIDGE_WEB_PASSWORD='replace-this-password' \
  stackbridge serve --web
```

You can also use `--web-user` and `--web-password` on the command line, or `--web-password-file PATH` to read the password from a private file outside shared folders and agent worktrees. Run `stackbridge serve --help` for all dashboard options.

Open [127.0.0.1:8787](http://127.0.0.1:8787) on the host. In the **Activity** tab, choose a project to filter recent and live activity, or select **All projects** to see the full feed. The CLI equivalent is `stackbridge audit --project <name> --follow`.

To reach the dashboard from another device on your tailnet, publish it over HTTPS with Tailscale Serve:

```sh
tailscale serve --bg --https=8443 http://127.0.0.1:8787
```

Open the HTTPS URL that Tailscale prints and sign in. If you change the dashboard's local port with `--web-port` or `STACKBRIDGE_WEB_PORT`, update the `127.0.0.1` URL in the Tailscale command too.

Use **Pending approvals** to review requests, and switch between **Activity** and **Build logs** to follow what's happening. Approving a Compose change here continues the original request, just like approving it in the terminal.

The browser tab title shows the pending approval count across all projects. Click **Enable notifications** and grant browser permission to get desktop alerts while the dashboard is open. Browser notifications require HTTPS or a localhost address.
