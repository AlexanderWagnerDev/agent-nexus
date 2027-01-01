# Administrator guide

This is the day-2 guide for an AgentNexus hub. Installation is covered in [INSTALL.md](INSTALL.md);
platform details, backups and troubleshooting in [OPERATIONS.md](OPERATIONS.md).

## Users, roles and step-up

| Role   | Capabilities                                                                             |
| ------ | ---------------------------------------------------------------------------------------- |
| owner  | All hub administration, creates users, manages roles; only one owner is created at setup |
| admin  | Sees all hosts and sessions, can manage users' grants and revoke devices/hosts           |
| member | Sees hosts explicitly shared with them; can create hosts and sessions subject to grants  |
| viewer | Read-only access to shared hosts and sessions; cannot add hosts or start runs            |

Per-host grants are the unit of least privilege: `view`, `read_transcript`, `resume`, `create`,
`fork`, `terminal_input`, `approve`, `manage`. A host owner implicitly has all of them. A grant
never raises a viewer's role: write capabilities in a viewer grant are dropped on save, and any
grant implies `view` so the host stays visible in the lists. `terminal_input` is required to hold
the controller lease and send prompts/keystrokes; `approve` is required to answer approval requests.
The host policy is enforced independently on the machine and cannot be widened from the hub.

Sensitive actions require a fresh step-up confirmation valid for five minutes:

- creating host pairing codes and revoking hosts;
- renaming/disabling a host and requesting a host update installation;
- revoking devices, registering device keys and creating device pairing links;
- changing users/roles and host grants;
- creating or revoking API tokens;
- registering passkeys or enabling TOTP.

A registered passkey is preferred; password + TOTP is the fallback. Step-up is bound to the current
browser session, so another browser must confirm again.

## Host policy

Edit `<config-dir>/AgentNexus/nexusd.json` on the host and restart `nexusd`. The effective default
is all paths, all detected agents, new sessions and fork enabled, with permission-bypass flags
rejected.

```json
{
  "policy": {
    "allow_all_roots": true,
    "allowed_roots": ["/home/me/code", "/home/me/work"],
    "allowed_agents": ["claude", "codex", "opencode"],
    "allow_new_sessions": true,
    "allow_fork": true,
    "allow_force_resume": true,
    "allow_persistent_approvals": false,
    "process_grace_seconds": 5,
    "forbidden_args": [
      "--dangerously-skip-permissions",
      "--dangerously-bypass-approvals-and-sandbox",
      "--yolo",
      "--auto-approve"
    ]
  }
}
```

`allow_force_resume` (default `true`) controls whether the hub may resume a session that the host's
best-effort process scan reports as open in another terminal. Setting it to `false` rejects every
`force` run, even from a signed hub command and even after a browser confirmation; rejected attempts
are audited on the host.

`allow_persistent_approvals` (default `false`) controls whether an approval may use the agent's own
"always" option. When it is off, an `always` decision is downgraded to a one-time approval on the
host and audited as `approval.persistent_downgraded`; the browser only offers the button when the
host reports the option. A persistent approval also requires a five-minute step-up confirmation on
the hub.

`allow_all_roots` is `true` for new configurations and for old configs that only list the user's
home directory. To hide unrelated sessions, set it to `false` and list `allowed_roots`. With the
filter enabled, paths are canonicalized (symlinks resolved) before the check, only sessions inside
the roots are advertised, and each entry is a prefix: add the drive or project tree once
(`D:\GitHub`, `Q:\work`) instead of every repository. A custom root list keeps the restriction after
an upgrade unless `allow_all_roots` is set to `true`. The filter is an exposure control, not a
sandbox; a running agent still has the user's normal filesystem permissions. `allowed_agents`
applies to new and resumed sessions in terminal, OpenCode, Codex and ACP modes.
`process_grace_seconds` (default 5, maximum 60) is how long a stopped run may take to exit before
its whole process tree is killed. `nexusd doctor` prints the current policy summary.

### Agent versions

`nexusd doctor` prints the tested version matrix. A detected version outside the band removes the
`structured` capability and shows a warning in the hub; terminal mode is unaffected. Set
`"allow_untested_agent_versions": true` to keep structured mode on anyway; each use is written to
the host audit log. Unknown or unparseable versions are warned about but not disabled.

### Agent paths

Discovery searches `PATH`, the per-user and machine registry `PATH` (so an agent installed after the
logon task started is still found), npm/pnpm/Yarn/bun/Volta/mise directories, Scoop and Chocolatey
shims, WinGet links and package folders, Windows `%LOCALAPPDATA%\Programs`, and the Devin install
folders. `.cmd`, `.bat`, `.exe`, `.com` and `.ps1` launchers are accepted.

When an agent lives elsewhere, pin it explicitly in `nexusd.json` and restart the daemon:

```json
{
  "agent_paths": {
    "copilot": "C:\\Users\\me\\AppData\\Local\\Programs\\copilot\\copilot.exe",
    "devin": "C:\\Users\\me\\AppData\\Local\\Programs\\devin\\devin.exe"
  }
}
```

The key is the agent name (`copilot`, `devin`, `claude`, ...). A configured path wins when the file
exists and passes the same identity check as PATH discovery; otherwise the daemon logs a warning and
falls back to searching. Relative entries are resolved against the daemon working directory and
stored as absolute paths, so a run in another project still starts the same binary. `.cmd`/`.bat`
shims run through `cmd.exe`; `.ps1` shims prefer PowerShell 7 (`pwsh.exe`) and fall back to Windows
PowerShell 5.1.

### Search index

The daemon keeps a local SQLite FTS5 cache in `<config-dir>/AgentNexus/search-index.db` so repeated
federated searches do not re-read every agent store. Only sessions inside `allowed_roots` for an
allowed agent are indexed. The file contains transcript text, is created with `0600` permissions and
is never sent to the hub. Disable it with `"search_index": false` in `nexusd.json`; delete or
rebuild it with `nexusd index rebuild`, and inspect it with `nexusd index status`.

## Agent support

| Agent               | Discovery               | Native terminal resume       | Structured mode                                                 |
| ------------------- | ----------------------- | ---------------------------- | --------------------------------------------------------------- |
| OpenCode            | SQLite v1/v2            | `opencode --session <id>`    | `opencode serve` (2.0+); 1.x terminal/discovery/transcript only |
| Codex CLI           | rollout JSONL/JSONL.ZST | `codex resume <id>`          | `codex app-server`                                              |
| Command Code        | JSONL projects          | `command-code --resume <id>` | ACP via `command-code acp`                                      |
| Claude Code         | JSONL projects          | `claude --resume <id>`       | ACP adapter (optional)                                          |
| Gemini CLI          | best effort             | `gemini --resume <id>`       | ACP via `gemini --acp` (fake-tested, not real-tested)           |
| Cursor              | agent transcripts       | `cursor-agent --resume <id>` | ACP via `cursor-agent acp`                                      |
| Devin CLI / Desktop | SQLite sessions.db      | `devin --resume <id>`        | ACP via `devin acp`                                             |
| Other ACP agents    | adapter-dependent       | configured command           | `nexusd acp`                                                    |

Native resume uses the original session ID and the agent's own store/context. AgentNexus does not
copy chats into a new session.

## Active runs and approvals

- **Runs** shows all live terminal/structured runs the user can see.
- One native session can have only one AgentNexus run on a host, regardless of mode. A second
  attempt is rejected before a process starts.
- The first browser to open a run acquires the controller lease. Another device can take over; the
  previous device becomes read-only.
- Approval requests come from the agent itself. Allow-once/deny is forwarded to the agent;
  unanswered requests default to deny after ten minutes.
- Closing the browser does not stop the agent; it reconnects to the same run.

## Notifications

Enable Web Push per device under **Settings** or **Devices**. Notifications are content-free and are
sent for approvals, completed runs, failures and host disconnects. Requirements: HTTPS (localhost is
allowed by browsers), notification permission and, on iOS, an installed PWA. The VAPID key lives in
`hub.db`; keep it in backups or existing subscriptions become invalid.

Under **Settings → Notifications**, global category switches apply to every host. A per-host
override replaces the global value for that host only; the override is stored per user and host, and
**Use global defaults** removes it. In-app notifications are always recorded regardless of push
settings.

## Search and export

Search queries online hosts in parallel; a host without `read_transcript` is not queried. Results
can be filtered by agent and host. Offline hosts are shown as "not searched", never silently
ignored.

Transcript export is available as Markdown or JSON from a session. It is read from the host on
demand, requires `read_transcript`, and is bounded at 10,000 messages per export. The hub never
persists transcript content.

## Tasks and delegation

Tasks are visible only to their owner (admins may see all). Creating a task does not start anything.
Delegation requires the task's project, host and agent for a new session, or an existing session for
resume/fork, and re-checks the user's host grant. Unfinished dependencies block delegation;
dependency cycles are rejected. Delegated prompts use the same durable prompt queue as interactive
chats, so a host disconnect does not lose the prompt. A task whose run vanished across a hub restart
is marked failed; a task with a live run remains running.

## Host health and diagnostics

The host detail page derives `healthy`, `degraded`, `offline`, `pending` or `disabled` from reported
inventory, index, update and policy state. Reasons are machine-readable codes such as
`agent_untested_version`, `index_error`, `policy_no_roots` or `host_offline`; the hub never probes a
host for the page. Administrators can open **Settings -> Diagnostics** for hub uptime, database
ping, counts, host health, updates and recent failures. The redacted JSON export requires step-up
and omits host identities, session ids, actors and audit details. The host detail page can also run
the host-side doctor on demand; that response is sanitized (no paths, ids or keys).

## Audit

The hub audit is append-only and hash-chained. **Audit** verifies the chain for the displayed range
and shows logins, step-ups, host/device changes, grants, runs and approvals. Hosts also write a
local JSONL audit under their config directory. Ship both to your central log system if required.

Back up `hub.db` regularly; a restore rewinds users, hosts, sessions metadata, audit and settings
together. See [OPERATIONS.md](OPERATIONS.md) for SQLite and Docker volume commands.

## Updates and rollback

1. Back up `hub.db`, `secret.key` and `hub-signing.key`.
2. Pull the new `NEXUS_TAG` and restart the hub.
3. Host daemons update themselves on their local channel when idle. Check `nexusd update --status`;
   a manual `nexusd update --install` is optional.
4. Verify `/healthz`, `/readyz`, `nexusd doctor`, a terminal run and a structured run.

The host page shows the installed and available versions, channel, automatic update and signature
mode, current phase and last error. A blocked host version can be retried only on that host
(`nexusd update --configure --unblock <version>`). An admin with host manage permission can enable
or disable `updates.allow_remote_install` from the host page; the change requires a step-up
confirmation and is audited. The hub still cannot alter the release source, channel or signature
policy, and the host performs the install only after its checksum, optional signature and idle
checks.

Database migrations run automatically. There is no automatic downgrade; keep the previous container
tag, host `nexusd.previous` binary and database backup for rollback. Do not update a hub container
across a schema change without a backup.

## Security checklist

- HTTPS reverse proxy with WebSockets; no direct public hub port.
- Register a passkey, keep password + TOTP as fallback.
- Restrict `allowed_roots` and `allowed_agents` per host.
- Do not expose `nexusd` or agent stores; hosts connect outbound.
- Revoke lost devices and hosts promptly.
- Keep the host key file (`nexusd.json`) `0600`; it is not yet stored in the OS keystore.
- Run the hub as the nonroot container user; mount `/data` persistently.
- Monitor the audit page and host logs.

## Known limitations

- Opt-in device-signed commands are implemented hub-side; host-side verification of a device
  identity remains open, so a compromised hub is still trusted for run commands.
- PostgreSQL and native mobile/desktop apps are not implemented (the automated accessibility scan is
  clean).
- Claude ACP was not exercised against a real Claude installation in this release; terminal mode is
  verified.
- Linux/macOS real-agent sessions were not available for testing; CI covers builds and unit tests.
- Terminal output produced while the hub is offline is not replayed; the native session and process
  survive.
- Process-tree termination covers Unix process groups and Windows Job Objects. The Windows child is
  created suspended and resumed after job assignment, so grandchildren cannot escape that window.
  Residual risks are an undocumented resume API and a failed job assignment; see
  [SECURITY.md](SECURITY.md).
- Windows Server 2025 uses the same Task Scheduler schema but was not available for testing.
- Further release publication depends on maintainer approval, not personally performed cross-OS
  acceptance or prescribed extended tests. v0.1.0 was published on 2026-11-15; v0.1.1 was published
  on 2026-11-15, v0.1.2 on 2026-11-16, v0.1.3 on 2026-11-16, v0.1.4 on 2026-11-16, v0.1.5 on
  2026-11-16, v0.1.6 on 2026-11-16, v0.1.7 was withdrawn, v0.1.8 on 2026-11-16, v0.1.9 on
  2026-11-17, v0.1.10 on 2026-11-17, v0.1.11 on 2026-11-17, v0.1.12 on 2026-11-17, v0.1.13 on
  2026-11-17, v0.1.14 on 2026-11-18, v0.1.15 on 2026-11-18, v0.1.16 on 2026-11-21, v0.1.17 on
  2026-11-24, v0.1.18 on 2026-11-25, v0.1.19 on 2026-11-27, v0.1.20 on 2026-11-28, v0.1.21 on
  2026-11-28, v0.1.22 on 2026-11-28, v0.1.23 on 2026-11-30, v0.1.24 on 2026-12-01, v0.1.25 on
  2026-12-04, v0.1.26 on 2026-12-05, v0.1.27 on 2026-12-11, and v0.1.28 is the current release
  (2027-01-01).

## Troubleshooting

See [OPERATIONS.md](OPERATIONS.md#troubleshooting) and [INSTALL.md](INSTALL.md#troubleshooting).
