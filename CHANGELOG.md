# Changelog

All notable changes to AgentNexus are documented in this file. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.1.28] - 2027-01-01

### Changed

- Dependency updates: `golang.org/x/crypto` v0.62.0, `github.com/coder/websocket` v1.8.17,
  `github.com/klauspost/compress` v1.21.0, Playwright 1.66.1 and the CodeQL action.
- The host list and host detail views refresh in place on host events instead of rebuilding the shell
  and replacing the list, so live updates and host actions no longer flicker the page or repaint a
  different route.
- The copyright headers were updated to 2027, and the Markdown formatting workflow now runs on a
  schedule without failing on repositories with no tracked Markdown files.

### Fixed

- Hub: the 100-item prompt queue cap is enforced inside the enqueue transaction, and the configured
  per-host, per-user and per-project concurrency ceilings are checked together with the run insert,
  so concurrent requests can no longer exceed either limit.
- Host: the Windows update helper stops only the daemon whose executable path matches the update
  target (by PID) instead of every `nexusd.exe`, so updating one installation cannot terminate
  another instance.
- Host: SQLite table-column discovery uses a bound table-valued pragma parameter instead of
  concatenating the table name into the query.

## [0.1.27] - 2026-12-11

### Changed

- `go.mod` requires Go 1.26.12: Go 1.26.11 has three published `net/http` advisories (GO-2026-7049,
  GO-2026-7051, GO-2026-7052). The Docker build fetches the required patch toolchain when the
  builder image still ships an older release.
- Dependency updates: `golang.org/x/crypto`, `github.com/coder/websocket`, the CodeQL action and the
  browser test tooling.

### Fixed

- The browser client stays responsive on hostile transcripts and large messages: Markdown link, list
  and tag scans and the code highlighter are linear (a 100 KiB escaped-quote run dropped from about
  8 s to milliseconds), diffstat parsing no longer rescans a long line, footnote definitions inside
  code fences stay code, and agent/locale metadata lookups no longer resolve inherited object
  properties.
- The chat page stops its timers and voice input after a navigation during history loading, and a
  prompt the hub rejects is restored to the composer unless the run already reported it running.
- Hub: a late `run.started` no longer resurrects a finished run and run state transitions are atomic
  against the run end time; a host revoked or disabled during the WebSocket handshake cannot keep
  the link; signed hub commands are bound to the host and connection; TOTP codes are single-use
  inside their drift window; task dependency cycle checks are serialized; fan-out prompts are
  delivered by the queue; deleting a task re-evaluates its dependents; and a full passkey challenge
  budget no longer locks the user out.
- Host: attachment staging and cleanup refuse a linked or foreign temp directory, an unknown
  approval decision is rejected, DSH session ids from store files are validated before path use,
  config and update state are written through unique temp files, a failed hostname save is retried,
  the watcher handles a child named `..foo`, cmd shims keep argument boundaries, and a stopped
  structured run rejects further prompts.
- The pre-auth login username is bounded before it is kept in the rate limiter or the audit log.

### Security

- Revoked hosts are no longer readable through host detail or grant views.

## [0.1.26] - 2026-12-05

### Fixed

- The hub no longer repaints the sidebar, the session list and the active-run cards when a session
  delta contains nothing new. An agent that is writing its transcript used to make the browser
  rebuild those views roughly once per second, which showed up as flicker; a list refresh also no
  longer blanks the rows or jumps back to the top.

## [0.1.25] - 2026-12-04

### Added

- `nexusd service install --system` installs a system-wide systemd unit on Linux hosts that have no
  user bus (LXC containers entered with `pct enter`, hosts without `systemd-logind`). The unit runs
  as root and sets `HOME` and `PATH` explicitly. `install-host.sh --system` installs it and keeps
  the scope across upgrades. Update restarts, the update watchdog and `service status|uninstall`
  detect the installed scope, so a system-wide host updates like a per-user one. Only one scope may
  exist at a time.

### Fixed

- OpenCode discovery no longer launches the agent binary to find its database. It uses the default
  store when that exists, so a desktop install whose agent path points at the Electron app no longer
  opens and focuses the app window on every inventory refresh. `XDG_DATA_HOME` and `OPENCODE_DB`
  still select a custom store.
- A system unit carries `XDG_CONFIG_HOME` and `NEXUSD_CONFIG` from install time, finds per-user
  units outside `/home` through `/etc/passwd`, and refuses to create a second daemon for another
  account.

## [0.1.24] - 2026-12-01

### Added

- `agent_paths` in `nexusd.json` pins an agent CLI to an explicit path when it is installed outside
  the searched directories. Copilot and Devin installers that do not publish to `PATH` can now be
  wired without changing the search order.
- Agent discovery reads the machine and user `PATH` from the registry, so a CLI installed after the
  logon task started is found without restarting Windows. It also searches WinGet links and package
  folders, `%LOCALAPPDATA%\Programs`, Devin's Windows data folders and `.devin\bin`.

### Changed

- PowerShell `.ps1` shims are accepted as agent launchers and run through `pwsh.exe` (PowerShell 7)
  when available, otherwise Windows PowerShell 5.1. `.cmd` and `.bat` shims keep using `cmd.exe`.
- Relative `agent_paths` entries are stored as absolute paths, so a terminal run in a project
  directory starts the same binary.

## [0.1.23] - 2026-11-30

### Added

- Kimi Code CLI and DeepSeek Harness are first-class agents: detection, session discovery,
  transcript and search, plus structured mode through `kimi acp` and `dsh --profile acp`. Kimi Code
  resumes in a terminal with `kimi --session <id>`; DeepSeek Harness has no documented terminal
  resume, so it advertises discovery and transcript only. Formats are documented in
  `docs/AGENT-INTEGRATIONS.md` and pinned by fixture tests.

### Security

- First-run setup accepts `NEXUS_SETUP_TOKEN`. The compose and Portainer stacks pass it through when
  set; without a token the hub accepts setup only from loopback. A public caller can no longer
  become owner by reaching `/api/v1/setup` first.
- `X-Forwarded-For` is honoured only from loopback or an explicit `NEXUS_TRUSTED_PROXIES`
  address/CIDR. A private LAN peer can no longer rotate the header to bypass login and pairing rate
  limits.
- Terminal input is queued with a 2 MiB per-run budget. An agent that stops reading stdin can no
  longer block the daemon or `run.stop` on Unix.

### Fixed

- The external installers create a `maintenance.lock` gate before reading the runtime snapshot and
  stopping the service. A run started in the TOCTOU window is rejected by the daemon instead of
  being killed. A stale gate from a crashed installer is ignored and removed.
- The browser account-boundary regression is now covered by a Playwright test that delays the
  pairing response across sign-out.

### Changed

- `NEXUS_SETUP_TOKEN` is optional at container start. A fresh public deployment must set it
  (`openssl rand -hex 32`) to complete setup through the proxy; without it setup is loopback-only.
  Existing hubs are unaffected.

## [0.1.22] - 2026-11-28

### Fixed

- The host no longer flashes console windows while it polls agent versions. Version output is cached
  by the binary's path, mtime and size, so unchanged CLIs are not executed on every inventory
  refresh, and the remaining helper processes run with a hidden window. OpenCode's `debug paths`,
  staged update checks, cosign verification and structured agent launches are hidden too.

## [0.1.21] - 2026-11-28

### Added

- Grok CLI, Qwen Code, GitHub Copilot CLI and pi are first-class agents: detection, session
  discovery, transcript, search and terminal resume, plus native fork for Grok, Qwen and pi. Qwen
  (`qwen --acp`) and Copilot (`copilot --acp`) also use the generic ACP structured driver. Formats
  are documented in `docs/AGENT-INTEGRATIONS.md` and pinned by fixture tests.
- Agent detection searches package-manager and version-manager install directories (pnpm, yarn,
  volta, mise/asdf, nvm/fnm, Chocolatey, WindowsApps, MacPorts and more) in addition to `PATH` and
  the user `PATH` registry entry.

### Fixed

- Cursor is no longer reported as installed when the only `agent` binary is Grok CLI's; ambiguous
  versions are now checked before an agent is accepted.
- The VS Code `copilot` shim is not reported as GitHub Copilot CLI; the real CLI is identified
  through its `copilot version` output.
- A Cursor or Devin adapter discovered through its store only is replaced once the CLI appears, so
  the agent becomes runnable without a daemon restart.

## [0.1.20] - 2026-11-28

### Added

- Session links in the session list, sidebar and home open the structured chat directly instead of a
  read-only transcript that needed a second click. The transcript stays reachable from the chat
  details panel and from every plain session link, search result and run link.
- Tool cards can load the complete output. The transcript and the live stream carry an 8 KB preview;
  expanding a truncated card fetches the full text from the host by tool-call id in 4 MiB UTF-8-safe
  slices, so large logs arrive in full without exceeding the host link limit.

### Fixed

- An open chat follows writes made in the native OpenCode TUI or desktop: it refreshes when the host
  reports a session change, polls while the run is idle, debounces event bursts and skips an
  unchanged transcript.
- OpenCode 2.x transcripts dropped the output of tool calls because the output is stored on the tool
  call itself while the renderer expected a separate result row. Shell output and other tool results
  now appear in the read-only transcript.
- A host disconnect (update, restart or network) left the chat on "Agent is working": the hub sends
  a plain `run.error` envelope that the chat ignored. It now shows the error with a "Reopen chat"
  action.
- Live OpenCode tool events forward an 8 KB preview of the command input and output. A large shell
  log could exceed the 32 MiB host link limit and drop the event stream, which hid later tool cards
  until a reload.
- Host auto-updates no longer wait forever while a chat tab is open. Idle structured chats do not
  count as active runs; terminal runs and turns that are running or waiting for a decision still
  block the restart. Hosts still on 0.1.19 need one `nexusd update --install --force` for this fix
  to apply.

## [0.1.19] - 2026-11-27

### Added

- The transcript detail level (Chat only, Normal, Full) is stored per user on the hub instead of per
  device, so it follows an account across browsers. The selector sits in the chat status bar and on
  the read-only transcript page; an idle chat rebuilds from history, a live run reveals existing
  reasoning and tool cards immediately. An unset hub preference stays empty so existing per-device
  choices survive the upgrade.
- Gemini transcripts include their recorded thought summaries.

### Fixed

- The host finds agents that were installed after the logon task started or that live only in
  per-user install directories. Binaries are resolved through `PATH`, the current user `PATH` from
  the registry (including `%VAR%` entries) and the usual installer directories, the inventory is
  re-checked every five minutes without swapping running adapters, the discovery watcher is rebuilt
  when an adapter is added, non-executable Unix files are rejected, and Cursor is also found through
  its newer `agent` binary name. ACP commands use the CLI path found during discovery, so Cursor or
  installer-directory agents get structured mode; explicit overrides still win.
- Sessions whose transcript was written in the last two minutes report running, which covers native
  terminals and new terminal runs whose session key never becomes the native id.
- OpenCode 2.4 transcripts showed user prompts but no agent replies or thinking. Assistant text,
  reasoning and tool parts moved to `session_part` while the message content stays empty; both
  layouts are joined and the inline content remains the fallback for older 2.x stores. Assistant
  replies are searchable again, and a transcript parser revision in the index fingerprint reindexes
  existing documents once.
- The web UI guards against stale routes: a newer navigation is no longer overwritten by a late
  settings response. Hub-scoped preferences reload before every route so another device's change
  applies on the next navigation, all supplied settings are validated before any is written, and the
  detail selector stays disabled during its save. Settings load only on pages that render
  transcripts.

## [0.1.18] - 2026-11-25

### Fixed

- A fresh Windows install paired the host as `nexus.exe` instead of the computer name. PowerShell
  variables are case-insensitive, so the archive extraction loop overwrote the `-Name` parameter
  while collecting `nexus.exe`. The loop uses its own variable now, and an already affected host
  self-corrects on the next reconnect because the daemon reports its real OS name.
- The Windows host task heals itself: the logon trigger repeats every five minutes, so a daemon that
  crashed, was killed or was left stopped by a failed update comes back instead of waiting for the
  next logon. A running instance is not touched (`IgnoreNew`). The update helper re-runs
  `service install` with the new binary, so the refreshed definition also reaches hosts that update
  themselves (run `nexusd service install` once to adopt it immediately).
- The install directory is re-added to the per-user `PATH` on every daemon start and on
  `nexusd service install`, and the change is broadcast to Explorer.
- The web UI no longer widens the viewport on host and detail pages. Up to six page actions stay on
  one row above 1200px and move to their own scrollable row below it instead of pushing the
  search/theme/notification tools and the right sidebar past the window edge. Long values in detail
  cards and the agents table ellipsize or scroll inside their card instead of enlarging the page.

## [0.1.17] - 2026-11-24

### Fixed

- A run that the user stopped ends in `exited` instead of `failed`. The host reports the non-zero
  exit code of the process it just killed; the hub now keeps `stopping` sticky (including a stop
  that arrives before `run.started`) and honours it on exit, so a deliberate stop no longer records
  an error or sends an "Agent run failed" notification. A task delegated to the stopped run is
  marked `cancelled` instead of `completed`, so its dependents stay blocked.
- Prompt attachments whose names contain characters that Windows rejects (`< > : " | ? *`, trailing
  dots or spaces) are staged instead of failing the whole prompt on Windows hosts. Long names are
  truncated by rune, never splitting a UTF-8 character, and every prompt stages into its own
  directory so a later prompt cannot overwrite a file an earlier one already referenced.
- The Windows installer no longer aborts on a fresh host. `schtasks /End` and `taskkill` fail while
  the scheduled task or the daemon process does not exist yet, and Windows PowerShell 5.1 turns
  their stderr into a terminating error under `$ErrorActionPreference = "Stop"`; the cleanup calls
  are best-effort now, including the uninstall path. Architecture detection uses
  `PROCESSOR_ARCHITECTURE` and its WOW64 fallback instead of `RuntimeInformation::OSArchitecture`,
  which returned `$null` on some hosts and rejected a normal x64 machine as unsupported.

## [0.1.16] - 2026-11-21

### Changed

- Read-only Git review neutralizes repository-configured helpers before every command that can run
  one: `GIT_*` location/config variables are removed, external diff, textconv and `core.fsmonitor`
  are disabled, and clean/process filter drivers, including those of initialized submodules and
  `include.path` includes, are replaced by `cat`. Filter overrides are refreshed before each
  filter-capable command, and a filter name that cannot be represented safely fails the review
  instead of rewriting another key. HTTPS remote credentials are dropped before the repository URL
  reaches the hub.
- Agent child processes no longer inherit `GITHUB_TOKEN`, `GH_TOKEN` or AgentNexus token/secret/key
  variables from the daemon environment.
- The prompt queue enforces a 64 MiB text-and-attachment budget per run inside the insert and edit
  transaction, counts UTF-8 bytes, includes failed items, and returns `429` with
  `reason: queue_bytes` when full. Ended runs are read-only except for deleting queued items. The
  worker loads only eligible runs, and a hub restart delays dispatch for 30 seconds so reconnecting
  hosts can re-adopt their runs.
- WebSocket run replay, run reads and approval text require the current host grants
  (`read_transcript`, `approve`, `view`), not just run ownership.
- A passkey credential ID that already belongs to another account is rejected with `409` instead of
  replacing that account's public key.
- Fan-out collapses worktree aliases (separators, `.`/`..`, trailing slashes, Windows case), so one
  worktree cannot receive two writers.
- Search-index results are filtered through the live policy and root checks at query time, and
  candidates are paged until the requested number of allowed hits is filled.
- Host update staging accepts only single-component asset and version names; Telegram bot tokens and
  chat IDs are validated, and endpoint errors no longer echo the URL.
- The Release workflow must be dispatched from the signed tag and refuses a missing tag, so the
  cosign identity always matches the installer expectation.
- Visual regression baselines are stored per platform; Linux baselines are committed, the nightly
  job compares against them at a 1% tolerance, and a manual `update_baselines` run uploads a
  refreshed set. The license detector recognizes BSD-4-Clause (including wrapped clauses) and runs
  under a test in CI. `github.com/klauspost/compress` is updated to v1.20.5.

### Fixed

- Git review: smudge-only filter drivers are ignored; empty filter names are rejected; names with
  `/` and `+` are accepted; a required driver without a clean/process command keeps its patch
  visible; submodule pointer updates stay visible while dirty submodule files are not scanned; an
  empty `.gitmodules` manifest no longer blocks the review.
- Deleting a queued prompt after a run ends works without the stale controller lease, while an
  active run still requires the lease atomically in the delete statement; adding, editing,
  reordering and pausing stay blocked on ended runs.
- A blocked PTY write can no longer hang `Run.Stop`; the stop falls through to termination after 500
  ms.
- Device pairing keeps the single-use token in `sessionStorage` instead of the URL, clears it once
  consumed, and stops restoring it after a `401`. A late `/me` or TOTP response is ignored when the
  signed-in account changed. Logout clears tabs, notifications and favourites before best-effort
  push cleanup and warns when the hub could not revoke the session.
- Unknown or prototype-named agent logos no longer crash rendering.

## [0.1.15] - 2026-11-18

### Added

- Host policy `allow_persistent_approvals` (default `false`). It permits the agent's own persistent
  permission option; without it an `always` decision is downgraded to a one-time approval on the
  host and audited.

### Changed

- Persistent approvals require a five-minute step-up confirmation on the hub, and the browser only
  offers "Always allow" when the host permits it. ACP now selects the adapter's persistent option
  for an `always` decision and never selects it for `once`.
- `GET /api/v1/hosts/{id}/update` accepts only the documented `channel` values. Arbitrary strings
  previously created a new cache key and one real host-side release check each.
- Browser tabs, recent-session hints and prompt drafts are bound to the account that created them
  and cleared when another account signs in. A 401 clears them on the account boundary and closes an
  open modal so the login form stays usable.
- The Devin transcript walk is depth-bounded and deduplicated by node, so a corrupt parent cycle
  cannot replay messages or run forever.

### Fixed

- OpenCode discovery reports schema, query and row-decode failures instead of returning an empty
  snapshot. A failed read no longer removes every OpenCode session from the hub and prunes its
  search-index documents; a complete v2 snapshot still wins over a broken legacy table.
- OpenCode search escapes `LIKE` wildcards, so a query containing `%` or `_` no longer selects every
  row.
- The notification and Web Push destination filter blocks shared address space (100.64.0.0/10,
  including the Alibaba metadata service), 192.0.0.0/24, 198.18.0.0/15 and 240/4 in addition to
  loopback, private and link-local addresses.
- A long run of `>` in a transcript message no longer overflows the Markdown renderer's stack;
  blockquote recursion is capped.
- Approval cards stay visible with disabled controls until the hub reports `approval.resolved`, and
  are re-enabled if the decision is rejected. Voice input stops on page teardown and ignores late
  results.
- The installers reject `--require-signature` together with `--development` (development artifacts
  are unsigned) and with `--allow-checksum-only` (contradictory flags).
- CI fuzz smoke uses an execution-count budget instead of wall-clock time. Go 1.26 can report
  "context deadline exceeded" from a timed run without a crashing input (golang/go#82362).

## [0.1.14] - 2026-11-18

### Fixed

- Windows: the host task detaches from its console instead of only hiding the window. The Task
  Scheduler logon trigger could create the console before the desktop was ready, leaving a `nexusd`
  window visible at logon.

## [0.1.13] - 2026-11-17

### Added

- OpenCode API contract test and `Agent contracts` workflow: starts a real `opencode serve` for
  2.0.0, 2.1.0, 2.2.0 and 2.3.0, checks the session, prompt, event, interrupt, permission and fork
  endpoints, and exercises the OpenCode 2.0 fork-boundary fallback.
- CI runs the Go test suite on Linux, Windows and macOS, adds a fuzz smoke job for every fuzz
  target, and `scripts/test-all.ps1` runs the same quality gates locally (core, `-Full` with race
  and fuzzing, `-E2E` with Playwright).

### Changed

- OpenCode structured mode now starts with the v2 API in 2.0.0 instead of 2.2.0; OpenCode 2.0
  requires a `through` fork boundary, which the driver sends as a fallback when the server rejects
  an empty body. OpenCode 1.x remains terminal/discovery/transcript-only.

### Fixed

- Windows host updates no longer fail when the scheduled task has already stopped the daemon before
  `taskkill` runs; a missing process is ignored during replacement and rollback.

## [0.1.12] - 2026-11-17

### Added

- Cursor adapter: discovers agent transcripts under `~/.cursor/projects/*/agent-transcripts`,
  renders transcripts and search hits, resumes with `cursor-agent --resume <id>` and uses ACP
  through `cursor-agent acp` when the binary is on `PATH`. Cursor does not record a reliable
  workspace path in every transcript, so the adapter recovers it from terminal metadata and marks
  folder-name fallbacks. Cursor desktop stores are discovered read-only even when the CLI is not on
  `PATH`.
- Devin CLI and Devin Desktop adapter: reads the shared SQLite session store
  (`%APPDATA%\devin\cli\sessions.db` on Windows, `$XDG_DATA_HOME/devin/cli/sessions.db` elsewhere),
  follows the active `message_nodes` chain, renders reasoning/tool calls/results, resumes with
  `devin --resume <id>` and uses ACP through `devin acp`. Devin Desktop shares the CLI session store
  and is discovered without the CLI as well.
- Web: Cursor and Devin brand marks, labels and glyph colours in the agent lists, session/usage
  filters and fan-out targets.
- Web: a transcript detail setting (chat, normal, full); full mode shows reasoning blocks for
  OpenCode legacy, Claude and Codex.
- Web: session transcripts refresh from the host without a manual page reload.

### Changed

- Session detail joins an existing writable chat instead of offering a read-only transcript, and
  reclaims the write lease before each prompt.

## [0.1.11] - 2026-11-17

### Changed

- Host policy: `allow_all_roots` now defaults to true for new installations and for existing
  configurations that still use the old home-directory-only default. `allowed_roots` remains
  available as an opt-in exposure filter by setting `allow_all_roots` to false. The host still
  enforces the flag locally; it is not a sandbox and does not limit what a running agent may read.

### Fixed

- Web: the read-only session transcript reloads when the host reports a session change, such as a
  message written in the native OpenCode client, instead of waiting for a manual refresh.

## [0.1.10] - 2026-11-17

### Fixed

- OpenCode chats now reuse the HTTP service an already running OpenCode desktop or TUI client uses.
  The host previously started a private server per run; it wrote the same SQLite store, but the
  native client never received those events, so messages sent through AgentNexus only appeared after
  the native chat was reopened. If no native service answers, the host still starts a private server
  as before.

## [0.1.9] - 2026-11-17

### Fixed

- Host: sessions whose working directory is outside `allowed_roots` are no longer advertised to the
  hub. The web UI used to list them and then failed every transcript read, run start and git view
  with "session is outside the allowed roots". Codex sessions under the home directory worked while
  OpenCode sessions in project roots did not, which made the failure look agent-specific. The policy
  itself is unchanged; the snapshot now matches it.

## [0.1.8] - 2026-11-16

### Fixed

- Windows: `GetConsoleWindow` is loaded from `kernel32.dll` instead of `user32.dll`. The 0.1.7
  daemon panicked when the scheduled task started it with `run --hidden`, leaving the host offline.
  The hidden-start path now works and the task action remains `nexusd.exe run --hidden`.

## [0.1.7] - 2026-11-16

> **Withdrawn:** `GetConsoleWindow` was loaded from `user32.dll`, so the Windows hidden-start task
> panicked. Use `v0.1.8`.

### Fixed

- Windows: the host task now runs `nexusd.exe run --hidden` directly instead of through a PowerShell
  wrapper. The wrapper could leave the daemon running when Task Scheduler stopped the task, which
  kept the binary locked during updates. The daemon hides its own console window, and the
  update/uninstall helpers stop a stray daemon before replacing files.

## [0.1.6] - 2026-11-16

### Fixed

- Windows: the per-user `AgentNexus Host` task now starts `nexusd` through a hidden PowerShell
  launcher. No console window opens, so closing a terminal window can no longer disconnect the host.
  Existing installations can switch the task once with `nexusd service install`.

## [0.1.5] - 2026-11-16

### Added

- Hub/Web: hosts can be checked and updated from the Hosts page. A per-host action installs an
  available `nexusd` update, and "Update all" checks every online host and offers to update them
  together.
- Hub/Host: an admin with host manage permission can enable or disable
  `updates.allow_remote_install` from the host page (step-up confirmation). The host still verifies
  checksums and optional signatures, waits for idle runs and keeps the channel, signature policy and
  release source local.
- Host: Command Code is detected as `commandcode` when `command-code`, `cmdc` or `commandcode` is
  installed. Discovery and transcript read `~/.commandcode/projects`, terminal mode resumes/fork
  with `command-code --resume`, and structured mode uses `command-code acp` through the generic ACP
  driver.
- Host: OpenCode 1.x is now a recognized terminal/discovery/transcript band. Structured mode remains
  limited to OpenCode 2.2+ because the HTTP server API differs; `allow_untested_agent_versions` can
  override this explicitly.

### Changed

- Host updates no longer require the external `cosign` binary. SHA-256 is always verified; when
  `cosign` is installed the signed bundle is verified too, and `updates.require_signature=true`
  makes that mandatory. This lowers the default trust mode for hosts without cosign from signed to
  checksum-only.

### Fixed

- Windows: the installer now adds `%LOCALAPPDATA%\AgentNexus` to the user PATH, so `nexusd` and
  `nexus` work in a new terminal without the full path.
- Windows: host updates now run the binary replacement in a separate on-demand task
  (`AgentNexus Host Update`). This avoids the Task Scheduler job object blocking the helper with
  `Access is denied` when it tries to break away.
- Web: a host whose update failed because `cosign` is missing now shows the host-local remediation
  command instead of only the raw error.

## [0.1.4] - 2026-11-16

### Changed

- Web: the boot screen, the sign-in card and the sidebar show the app icon instead of a plain letter
  tile, so the brand matches the favicon and the installed PWA icon.

### Fixed

- Hub: a host that missed a read deadline was reported as a bare `502` whose body was the raw Go
  error, with no log line, so a busy host looked like a broken hub. Host round-trips now answer
  `504` with `reason=host_timeout` when the deadline trips and `503` with
  `reason=host_offline`/`host_busy` when the link cannot take the request; every failure is logged
  with host, method and timeout, and the message is readable in the browser.
- Web: the session view awaited the transcript round-trip without a catch, so one timed-out request
  replaced the whole page with an error. The metadata, actions and tabs stay usable and only the
  transcript box shows the failure.
- Host: the incremental search index re-read the transcript of a session that a live turn was still
  writing on every refresh, competing with the transcript read the hub serves. Sessions changed
  within the last 30 seconds are skipped and indexed once the turn goes quiet.
- Host: an OS hostname change now updates the name the host reports, and the hub follows it unless
  an admin renamed the host. The reported name is stored separately, so the next reconnect no longer
  overwrites a rename.
- Windows: the host installer no longer aborts on PowerShell 5.1 when the status probe writes to
  stderr before the pairing check.
- Web: the install one-liner generated by the Pair-a-host dialog pins the hub's release tag (`main`
  for development builds) instead of resolving the newest stable release through the GitHub API,
  which failed on rate limits and blocked networks.

## [0.1.3] - 2026-11-16

### Fixed

- Host: a transcript that filled the search-index body limit could panic `transcriptBody` with a
  negative slice bound, killing `nexusd` while the background index was building and leaving the
  host offline. The body is now clamped to the limit, and index-refresh panics are recovered so a
  malformed transcript cannot take the host down.
- Web: the last host row's action menu was clipped by the list container, hiding rename and revoke.
  The host list no longer clips its overflow.

## [0.1.2] - 2026-11-16

### Added

- The hub's Pair-a-host dialog now shows install-and-pair one-liners for Linux, macOS and Windows.
  Each command downloads the official installer, pairs the host with this hub and installs the
  per-user service. The installer is pinned to the hub's release tag (`main` for development
  builds); the manual `nexusd pair` command remains available for existing installations.

### Changed

- Release automation: the Release workflow creates and pushes the annotated tag itself and publishes
  the GitHub release directly, without a draft stage or confirmation input.
- Container builds once and pushes the same multi-arch manifest to GHCR and Docker Hub. Release
  dispatches check out the tagged commit even after `main` moved and no longer attach a misleading
  `sha-` tag.

## [0.1.1] - 2026-11-15

### Fixed

- Home, Hosts and the new-session picker no longer crash on a fresh hub. The hosts API returns an
  empty array instead of `null`, which previously failed on `hosts.sort(...)` in the browser.
- Host: an explicitly empty `allowed_roots` list fails closed for transcript reads; structured runs
  bind to the native session reported by the driver; adapter search results respect the 1..100
  bound; a hub signing key that is not 32 bytes is rejected before pinning; the process list is
  lowercased once per snapshot instead of once per session/process pair.
- Hub: task status changes are guarded by the delegated run id, so a late status report from another
  run cannot overwrite a finished task.
- Web: diff hunks keep patch-like content such as `-- old` followed by `++ new`; large terminal
  pastes are chunked instead of dropped; the live-event cursor resets after a hub restart; modals
  close on navigation; the highlighter keeps its capture groups; the clipboard falls back to
  `execCommand`.
- Web: the command palette reopens after navigation, and buffered events from a previous hub epoch
  are dropped.

### Changed

- Web: the TOTP secret popup after first-run setup was removed. The secret it displayed could not be
  confirmed and was replaced on enrollment. TOTP is enrolled under Settings -> Devices, which issues
  and verifies a fresh secret.

## [0.1.0] - 2026-11-15

First official release: hub, host daemon, SAS host pairing, session discovery and native resume,
structured OpenCode/Codex/ACP chat, projects, pinned sessions, tasks, usage, fan-out, multi-user
grants, passkeys, Web Push, signed host auto-updates with rollback, the read-only MCP endpoint and
the `nexus` terminal client.

[0.1.16]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.16
[0.1.15]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.15
[0.1.14]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.14
[0.1.13]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.13
[0.1.12]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.12
[0.1.11]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.11
[0.1.10]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.10
[0.1.9]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.9
[0.1.8]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.8
[0.1.7]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.7
[0.1.6]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.6
[0.1.5]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.5
[0.1.4]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.4
[0.1.3]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.3
[0.1.2]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.2
[0.1.1]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.1
[0.1.0]: https://github.com/AlexanderWagnerDev/agent-nexus/releases/tag/v0.1.0
