# Using stackbridge

Inside the agent container, use `stackbridge request <project> <action>`. Replace `example` below with the name the developer registered, which may differ from the checkout name. The host must be running `stackbridge serve`. `STACKBRIDGE_EXCHANGE_INBOX` points to the mounted inbox inside the container. Use `--dir /run/stackbridge` to select the inbox for a single command or override the environment variable.

The host's `exchange_inbox` setting points to the shared folder, named `stackbridge-exchange-inbox` by default. `stackbridge agent-mount` mounts it read/write at `/run/stackbridge` and sets `STACKBRIDGE_EXCHANGE_INBOX` for the agent. The agent writes JSON requests there, and StackBridge reads them on the host and writes JSON replies for the agent to read. Inside the container, use the mount path rather than the host path.

If you have a private worktree, the helper cannot see it. Use a registered shared worktree to test live edits, including uncommitted changes.

```sh
stackbridge request example check --json --wait 30s
stackbridge request example up --arg commit=FULL_HEAD_HASH --wait 25m
stackbridge request example status --json
stackbridge request example logs --arg service=app --arg lines=100
stackbridge request example build-logs --arg lines=100
stackbridge request example health --arg service=app
stackbridge request example job --arg name=migrate
stackbridge propose example job --arg name=seed-demo --arg service=app \
  --arg 'command=["./manage","seed-demo"]' --arg run_now=true --reason "Seed test records"
```

## Request actions

Pass action arguments with `--arg key=value`. Options like `--json` and `--wait` apply to the client.

| Action | Required arguments | Optional arguments and behavior |
|---|---|---|
| `check` | `compose_files` if multiple files are registered | `profiles`. Validates through the host without starting or stopping containers. |
| `up` | `commit`, `compose_files` if multiple files are registered | `branch`, `build=true`, `profiles`. Starts or relaunches the stack. |
| `start` | `service`, `commit`, `compose_files` if multiple files are registered | Starts one service from the approved Compose configuration, without building images or starting dependencies. |
| `stop` | `service` | Stops one service's containers without removing them or applying Compose edits. |
| `status` | None | Shows the project's containers and their state. |
| `logs` | `service` | `lines`, `since` (duration such as `10m` or RFC 3339), `timestamps=true`. |
| `build-logs` | None | `lines` (default 100), `id` (a launch request ID). Reads captured build and startup output, including during a build. |
| `health` | None | `service` to narrow health output. |
| `stats` | None | Shows resource usage. |
| `restart` | `service` | Restarts an existing service container. |
| `rebuild` | `service`, `commit`, `compose_files` if multiple files are registered | Rebuilds the selected service if builds are allowed. |
| `down` | None | Stops the stack. |
| `job` | `name` | Runs a registered job. |
| `reset-data` | `confirm=reset-data:PROJECT` | Deletes project volumes. Requires developer permission. |
| `prune` | None | Removes identifiable project-owned dangling images. |

Use the full `HEAD` hash of the shared worktree for `commit`. For `profiles`, use comma-separated names or a JSON array.

When multiple Compose files are registered and the user hasn't specified which to use, ask them before launching or rebuilding. If you don't know the registered choices, request `check` without a selection; it lists them when a selection is required. Pass the chosen filenames as a comma-separated list or JSON array, base first, for example `--arg compose_files=compose.yaml,compose.test.yaml`. Use the same selection for checking and launching. One registered file is selected automatically.

Request a known job by name. If it is disabled, that request asks the developer to enable the registered command. Approval enables the job; retry the request when you're ready to run it.

## Compose edits and build failures

Edit the project's original Compose YAML in its registered checkout, then request `check`, `up`, `start`, or `rebuild`. If review is needed, tell the developer to approve it in the `serve` terminal or with `stackbridge review`. StackBridge rechecks the approved changes and continues that same request. Don't rerun `stackbridge add-project`, edit StackBridge's host settings, or submit the same launch again while waiting.

If a client stops waiting, use `stackbridge result <request-id> --wait 10m` to wait for the existing request without relaunching it. Only submit a new request after correcting a failed or stale request.

When a launch is slow or fails, run `stackbridge request example build-logs --arg lines=100`. This works while the launch is still running. Add `--arg id=REQUEST_ID` to read a specific launch. Use `logs --arg service=app` for output from an already-created container. Captured build output is bounded and redacted on a best-effort basis; avoid printing secrets in builds or quoting sensitive output.

## Proposals and results

Use `stackbridge propose <project> <kind>` to ask the developer for an approval. `service` and `profile` take `--arg name=...`; `image` takes `--arg pattern=...` (prefer an exact reference); `job` takes `name`, `service`, and a JSON `command` array, with optional `user`, `workdir`, `env` (a JSON object of strings), `timeout`, and `run_now`.

- `ok` (0): completed.
- `refused` (2): read `refusals`. Fix the cause or submit the suggested service, image, or profile proposal. Prefer an exact image reference.
- `needs_approval` (3): tell the developer a proposal is pending. The client keeps waiting for Compose reviews because the original action will continue after approval; use the existing request ID if your wait expires.
- `timeout` (4): check whether your client stopped waiting or the helper command timed out. Use `stackbridge result <request-id>` to check the original request first.
- `error` (1): read `output` and any refusals. `pending` means the request is still in progress.
