# Three Windows hosts with one hub

This is the concrete deployment for the primary scenario: one self-hosted hub in Portainer, three
Windows machines running `nexusd` and OpenCode, accessed from a MacBook or phone browser. Hosts
connect outbound; no inbound host ports, SSH or WSL are required.

## 1. Hub (Portainer)

1. Create the hub network in Portainer or Docker:
   - use `deploy/portainer-stack.yml` when the reverse proxy is on the same host and reaches
     `127.0.0.1:8787`;
   - use `deploy/portainer-stack-proxy.yml` when Nginx Proxy Manager already runs in a Docker
     network. Set `PROXY_NETWORK` to that exact network name.
2. Set at least:

   ```dotenv
   HUB_DOMAIN=nexus.example.com
   NEXUS_TAG=latest
   WUD_WATCH_DIGEST=true
   HUB_BIND=127.0.0.1
   HUB_PORT=8787
   ```

3. Deploy. In Nginx Proxy Manager create a Proxy Host:
   - Forward hostname: `agentnexus-hub` (proxy-network variant) or the Docker host address (port
     variant).
   - Forward port: `8080` (proxy variant) or `8787` (port variant).
   - Enable **WebSockets Support**, request a Let's Encrypt certificate and force SSL.
4. Open `https://nexus.example.com`, create the owner, register a passkey and enable TOTP.
5. Back up `hub.db`, `secret.key` and `hub-signing.key` from the `agentnexus-data` volume. Use
   **Hosts → Pair a host** for each machine. Disable or rename a host from the same page; disabling
   stops active runs and blocks new ones until it is enabled again, while sessions stay visible.

The IPv6 bridge requires IPv6 enabled in the Docker daemon. If your engine does not support it,
remove the IPv6 `ipam` entry and set `enable_ipv6: false`.

## 2. Each Windows host

Run in an elevated-free PowerShell as the **same user** that uses OpenCode. The per-user service
inherits that profile, so OpenCode logins, models, skills and MCP config are available.

```powershell
# 1. Install or update from the official release archive. For an unreleased
#    main build, add -Development to use the authenticated workflow build.
#    The installer verifies the archive checksum and executable, refuses while
#    runs are active, and only interrupts them after -Force plus typing FORCE.
#    No Go toolchain and no GitHub CLI are required for a release.
git clone https://github.com/AlexanderWagnerDev/agent-nexus C:\AgentNexus
powershell -ExecutionPolicy Bypass -File C:\AgentNexus\scripts\install-host.ps1 `
  -Hub https://nexus.example.com -Code XXXX-XXXX -Name win-1

# 2. Compare the printed SAS in Hosts and confirm it there.
#    The script installs the per-user Task Scheduler service and runs doctor.
```

Repeat with `--name win-2` and `--name win-3`.

Do not open firewall ports on the hosts. `nexusd` only dials out to the hub.

### Optional update token

The repository is public. Tokens may still be needed for authenticated API requests or restricted
development artifacts; if used, set them before starting the task:

```powershell
setx NEXUS_GITHUB_TOKEN "github_pat_..."
```

Restart the task once (`schtasks /End /TN "AgentNexus Host"` and `/Run`) so the new environment is
visible. The public repository needs no token for normal release checks.

Install cosign on hosts that should verify the signed checksum bundle. It is optional: SHA-256 is
always verified, and the cosign bundle is verified when cosign is installed. Use
`nexusd update --configure --require-signature` to make the signature mandatory.

## 3. Native OpenCode sessions

- Sessions are discovered from each host's own OpenCode store within a few seconds (mtime
  fingerprint, 500 ms debounce, 15 s safety rescan). New sessions created in a native terminal
  appear automatically.
- Open **Sessions** and filter by project, host or agent. Identical repository remotes are grouped
  across hosts; worktrees are counted separately.
- Open an existing session in **Structured chat** to continue the same native session. The session
  ID, working directory and agent configuration stay native; the original CLI can reopen it
  afterwards.
- A session already running in a native terminal is marked **Open in native terminal**. The
  dashboard asks before a forced resume: attach to an existing AgentNexus run, read the transcript
  without writing, fork where the agent supports it, or confirm a step-up-protected resume. Forced
  resumes are audited.
- The hub prevents two AgentNexus runs for one native session and keeps a controller lease per
  browser device.

## 4. Verify the three-host setup

Use this as a repeatable drill checklist. Record the date, hub image digest, daemon versions and the
observed result for each line in [VERIFICATION.md](VERIFICATION.md) after the drill.

- [ ] **Inventory:** **Hosts** shows all three as online with the expected daemon version and the
      agents each machine should expose.
- [ ] **Discovery:** **Sessions** shows sessions from all three even when titles repeat; the project
      path and host distinguish them.
- [ ] **Cross-host repository:** open **Projects → Repositories** and confirm a repository that
      exists on two hosts appears once with both host names.
- [ ] **Split streaming:** open two different sessions on two hosts in **Split workspace**. Both
      stream independently and keep separate drafts, approvals and model/reasoning selectors.
- [ ] **Native continuity:** start a prompt on a newly discovered session and verify the native
      OpenCode CLI can reopen the same session afterwards.
- [ ] **Approval round-trip:** trigger a permission request and answer it from the browser; the host
      continues and the audit log records the decision.
- [ ] **Disable:** disable one host in **Hosts**. Active runs stop and new runs are refused;
      sessions remain visible. Enable it again and watch it reconnect.
- [ ] **Network drop:** stop the daemon task (not the machine). The hub marks it offline; other
      hosts stay usable. Restart the task and watch it reconnect.
- [ ] **Hub restart:** restart the hub container. Browsers reconnect, run state resynchronizes,
      hosts reconnect automatically, and terminal output produced during the outage is replayed from
      the 1 MiB host buffer.
- [ ] **Revoke:** revoke one host from the overflow menu after confirmation. Its link closes,
      further connection attempts fail, and re-pairing is required.
- [ ] **Evidence:** capture the Hosts page, one split workspace and the audit entry; attach them to
      the verification record. Do not include real transcript content.

## 5. Updates and rollback

Each host checks at startup and every six hours on the configured channel and installs an update
automatically when no agent run is active. The host page shows the current phase, channel, signature
mode and last error. Manual commands when needed:

```powershell
cd C:\AgentNexus
.\nexusd.exe update --status
.\nexusd.exe update --check
.\nexusd.exe update --install
.\nexusd.exe update --rollback
```

The updater verifies the archive checksum and, when cosign is installed, the cosign bundle; it
preserves the host identity and keeps `nexusd.exe.previous`. The Windows helper verifies that the
expected version starts before it reports success, and restores the previous binary when it does
not. Logs are written to `%APPDATA%\AgentNexus\update.log`. A failed version is blocked after
repeated attempts:

```powershell
.\nexusd.exe update --configure --unblock 0.1.1
```

`allow_remote_install` is off by default. An admin with host manage permission can enable it from
the host page (step-up required, audited), or locally. The hub can never change the channel,
signature policy or release source.

## 6. Troubleshooting

| Symptom                          | Check                                                                                                                                                    |
| -------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Host offline                     | `schtasks /Query /TN "AgentNexus Host" /V /FO LIST`, `nexusd doctor`, hub URL and TLS certificate                                                        |
| No sessions                      | OpenCode store exists in the host user profile; `nexusd doctor` shows `opencode` detected; allowed roots include the project path                        |
| Update check fails               | `NEXUS_GITHUB_TOKEN`, repository access, clock, and `nexusd update --check --channel prerelease`                                                         |
| Signature rejected after upgrade | The host must re-pin the hub key: remove `hub_public_key` from `nexusd.json` and reconnect, or pair again; never silently fall back to unsigned commands |
| WebSocket/proxy errors           | WebSockets enabled, `NEXUS_PUBLIC_URL` matches the external HTTPS hostname                                                                               |
| Hub data loss                    | Restore `hub.db`, `secret.key` and `hub-signing.key` together; see OPERATIONS.md                                                                         |
