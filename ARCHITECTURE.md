# James Architecture

## Architectural Decision: Single Responsibility Per Binary

James favors **single responsibility per binary**. The core binaries own their
respective orchestration boundaries: MI6 transports authenticated remote
messages, Moneypenny owns agent-session state and execution, Hem owns
orchestration state and user-facing command semantics, and Qew owns web access.
The `gadgets` binary is a thin agent-facing HTTP client; Moneypenny, not the
client, owns its session identity, capability checks, and tool execution.

Provider-specific integrations that need their own authentication, SDKs,
long-lived connections, platform dependencies, or independent restart lifecycle
are extracted into dedicated plugin binaries rather than embedded in
Moneypenny. A plugin communicates only with its parent over line-delimited JSON
on stdin/stdout. It owns provider mechanics such as token refresh,
subscriptions, reconnects, and send/reply delivery; Moneypenny retains durable
channel configuration, authorization and mention policy, session routing,
queueing, and agent execution.

The plugin protocol is provider-neutral and command/event based. Moneypenny
sends correlated provider operations; plugins return results or structured
errors and may emit lifecycle `status` and coalesced `activity` events.
Provider bearer tokens stay in the plugin's local credential context and are
never persisted in Moneypenny's database or sent over this protocol. EOF fails
pending requests and resets initialization; the child is restarted lazily on
the next operation without interrupting active agent sessions.

This is the required shape for future channel integrations and for extracting
existing embedded provider adapters when their lifecycle warrants it. The
`james-teams-trouter` binary owns Teams delegated authentication and
ChatSvc chat delivery, while Moneypenny keeps
the existing channel gates and dispatch behavior.

The first implementation of this boundary is `james-teams-agency`. It is an
opt-in compatibility adapter that runs the existing `agency mcp teams` provider
behind the JSONL plugin protocol (`MONEYPENNY_CHANNEL_PLUGIN`). This keeps the
default embedded Agency path unchanged while validating process supervision,
request correlation, credential isolation, and packaging. The adapter exposes
the existing search, resolve, list, send, cursor, and self operations.

`james-teams-trouter` extends the original probe with a native commercial-cloud
chat provider. Azure CLI on macOS requests the Teams delegated resource
`https://ic3.teams.office.com`; a `JAMES_TEAMS_AUTH_COMMAND` helper can supply
`account` and `access_token` instead and is required on Windows. The plugin
uses that token directly as a Bearer credential against
`https://teams.cloud.microsoft/api/chatsvc/<region>`, retaining credentials only
in memory. The old Skype authsvc exchange rejects Azure CLI client tokens, so
chat operations do not depend on it. Trouter push is not enabled; the historical
binary name remains for compatibility. Existing channel polling owns delivery
and catch-up from persisted cursors. Owner IDs normalize to the same MRI form
as ChatSvc senders; shared mention/echo gates, queueing, outbox and Markdown
formatting are unchanged.

Automatic HTTP redirects are disabled. Bounded explicit geo redirects accept
only the HTTPS `teams.cloud.microsoft` origin and ChatSvc regional path,
preserving the operation and request body. Pagination cannot change origin or
message path; responses and catch-up content are bounded. Errors omit response
bodies and bearer tokens. Credentials renew before JWT expiry (at most 45
minutes) on the next operation; HTTP 401/403 clears them. Failed renewal,
reconfiguration and shutdown clear identity. Dry-run never performs message
operations. Live search, conversation resolution, cursor-based reads and
self-chat send/read-back without cursor replay are verified. Agent dispatch
and reply-outbox delivery have local integration coverage; a live bound-session
roundtrip remains unverified. The adapter remains opt-in and experimental;
search is limited to 100 recent conversations and sends are chat-level, not
threaded replies. No sovereign-cloud or attachment support is implied.

## MI6 - Agent Communication Relay

MI6 is a transport layer for remote agents to communicate via sessions. It consists of two binaries: `mi6-client` (local) and `mi6-server` (remote/container).

### Project Structure

```
mi6/
├── go.mod
├── cmd/
│   ├── mi6-client/main.go
│   └── mi6-server/
│       ├── main.go        # Server entry point, connection handling
│       └── admin.go       # Admin session handler, key management
├── pkg/
│   ├── protocol/     # Wire protocol messages and codec
│   ├── auth/          # SSH key auth, challenge-response, ECDH key exchange
│   ├── session/       # Server-side session management
│   └── transport/     # Encrypted connection wrapper
├── internal/
│   ├── batch/         # Stdin batching for client
│   └── config/        # CLI flags and configuration
└── Dockerfile
```

### Key Technical Decisions

**Relay monitoring.** MI6 uses a dedicated Prometheus registry and HTTP listener
only when `--metrics-listen` is configured. Active connections count occupied
admission slots (including handshakes). Traffic counters count inbound relay
data and successful outbound recipient sends, excluding control and admin
traffic. Forward drops count recipients skipped at capacity, not failed socket
writes. Payload-byte counters exclude framing and compression. Outbound gzip
attempts include raw fallback but not frames below the compression threshold.
Gzip duration is cumulative wall time across concurrent attempts, not CPU time.

The opt-in top-talkers sampler counts data frames and uncompressed payload
bytes per active relay connection, excluding control and admin traffic. Every
30 seconds it logs the union of the top three in each direction and unit (at
most twelve lines, no lines for idle windows). Connection IDs match the relay's
join logs. Session IDs stay in operator logs, not Prometheus labels. Disconnected
connections are removed; this snapshot is not a record of short-lived traffic.

The Docker deploy script can opt in via `MI6_METRICS_PORT=9090` in the deployment
environment. It publishes only to the Docker host's IPv4 loopback; use a current
Docker release and trust the container network, where the endpoint is reachable
without authentication. Scrape `127.0.0.1:9090` from host-side Prometheus. For
containerized or remote Prometheus, keep the scrape path on a trusted private
network or authenticated proxy rather than publishing it publicly.
If the metrics-enabled Docker startup fails, the deploy script retries
without metrics and logs a warning. The previous container is kept until
the replacement starts and is restored if neither startup succeeds.

The MI6, James (Hem/Qew), and Moneypenny deployment scripts accept
`DOCKER_NETWORK` in their deployment environment. Each checks that the
network exists before stopping the old container. MI6 uses the same network
on its metrics-disabled retry. James retains its `james` network alias for
the reverse proxy; without an override it still joins `caddy`. The other
containers use the default Docker network when no override is set.

In Grafana, compare `rate(process_cpu_seconds_total[5m])` (cores, on Linux),
`rate(mi6_received_frames_total[5m])`, `rate(mi6_forwarded_frames_total[5m])`,
and `rate(go_memstats_alloc_bytes_total[5m])`. For compression cost per 1,000
attempts, use `1000 * rate(mi6_gzip_duration_seconds_total[5m]) /
sum without (outcome) (rate(mi6_gzip_attempts_total[5m]))`. Compare with
`rate(mi6_gzip_saved_bytes_total[5m])` and the rate of raw fallbacks.

1. **Transport**: Raw TCP with custom binary framing (length-prefixed). Simpler than HTTP/WebSocket for a stdio relay.

2. **Authentication**: SSH keys (RSA + ECDSA) for identity via challenge-response. Uses `golang.org/x/crypto/ssh` for key parsing and signature verification.

3. **Encryption**: Ephemeral X25519 ECDH key exchange during auth handshake, deriving AES-256-GCM symmetric key via HKDF. Provides forward secrecy.

4. **Wire Protocol**: Binary framed messages. Pre-auth messages are plaintext; post-auth encrypted with AES-256-GCM. Frame: `[length:4][nonce:12][encrypted_payload][tag:16]`.

5. **Compression**: Per-message gzip, negotiated during handshake via capability flags in MsgHello/MsgServerHello payloads (byte 33+). Both sides advertise capabilities; intersection is used. When enabled, plaintext is prefixed with a 1-byte flag (`0x00`=raw, `0x01`=gzip) before encryption. Messages under 128 bytes skip compression. Falls back to raw if gzip doesn't reduce size. A shared pool reuses gzip writers, resetting each writer for an independent stream and detaching the completed output buffer before returning it to the pool. Backward compatible: old clients send 32-byte hello payloads (no capabilities), new peers detect this and disable compression.

6. **Sessions**: Lazy creation (first client join creates session). In-memory only (no persistence). Server broadcasts data to all OTHER connected clients in the same session.

7. **Batching**: Raw client mode batches stdin with triple trigger: newline, buffer size (4KB), or idle timeout (100ms). James JSON senders use `--line-mode` (v1.77.1), implemented by `batch.RunLines`, to send a whole newline-delimited record as one `MsgData` frame. The former size/idle fragmentation let other relay senders splice data into long responses; per-request clients could also join halfway through a record. Atomic frames solve both without changing the relay wire protocol or hiding JSON parse errors. Line-mode input is bounded to `MaxMessageSize-64` bytes including the newline, reserving framing/encryption overhead; overflow and incomplete EOF fail explicitly without flushing a fragment. All James subprocess transports opt in: Moneypenny, Hem's MP client, Hem control listener, CLI/TUI MI6 sender, and Qew. Install the updated local mi6-client with each component; legacy senders continue raw fragmentation until upgraded. Slow-consumer dropping can still lose whole frames (causing timeouts), but cannot splice line-mode records.

8. **authorized_keys**: Standard OpenSSH format, reloaded on SIGHUP.

9. **Admin key management**: A separate `admin_keys` file (same OpenSSH format, same directory) grants admin access. Admin clients join the reserved `__admin__` session, which the server intercepts before the normal session join flow. Admin commands (list/add/delete authorized keys) are JSON over MsgData. File writes use atomic temp-file-rename to prevent corruption. After modifications, authorized_keys are reloaded in-process (same as SIGHUP). The mi6-client `--admin-command` flag provides single-shot admin request/response mode. Hem wraps this as `list/add/delete mi6-key` commands.

10. **MI6 server fingerprint pinning**: Every MI6 client handshake requires a configured SHA-256 fingerprint for the relay server's SSH signing key. The client verifies this pin after verifying the server's signed ephemeral-key transcript and before authenticating itself, eliminating unattended trust-on-first-use. `known_hosts` remains a second local consistency check and is still populated after a pinned success. `mi6-client --display-server-fingerprint --server HOST:PORT` reads an existing trusted fingerprint without opening a connection, enabling safe migration to explicit pins. Moneypenny, Hem's MI6 control listener, direct `hem --hem` clients and MI6 key administration, registered MI6 moneypennies, and Qew pass pins to every spawned client. `MI6_SERVER_FINGERPRINT` configures the pin for direct Hem clients and Docker entrypoints, and serves as a migration fallback for legacy MI6 Moneypenny registrations that have no saved pin; a saved per-Moneypenny value takes precedence.
11. **Windows service task wrapper and watchdog**: Windows Task Scheduler limits an action command to 261 characters. Moneypenny service installation generates a `moneypenny-service.cmd` wrapper in the configured data directory containing the fully quoted Moneypenny command, a `moneypenny-service.vbs` launcher, and a UTF-16LE-with-BOM Task Scheduler XML definition. The native encoding avoids `schtasks` code-page switching failures on Windows installations that reject UTF-8 task files. User-level definitions use the current account SID obtained from `whoami /user`; using only `USERNAME` can cause Task Scheduler to reject an interactive-token import with access denied. The user logon trigger is scoped to that same SID and uses `StartWhenAvailable` so a missed login trigger is caught up. The wrapper records the command's exit status; after a nonzero exit it copies the now-closed daemon log to `crash-logs/moneypenny-crash-YYYYMMDD-HHMMSS-exit-N.log` and retains the ten most recent snapshots. It then returns the original exit status. The task invokes `wscript.exe //B` on that launcher: WScript starts `cmd.exe` with window style `0` (hidden), waits for it, and returns its exit code so Task Scheduler can distinguish an unexpected failure from a clean shutdown. Task Scheduler restarts a nonzero exit after one minute up to 999 times and disables its execution-time limit; zero exits are not restarted, so Moneypenny's auto-update helper can replace and launch the binary without a competing stale process. User services use a SID-scoped logon trigger; system services use a boot trigger and the LocalSystem account. This preserves long MI6 addresses, fingerprint pins, binary paths, and log paths without truncation.
12. **Session directory containment and safe Qew links**: Moneypenny accepts only canonical UUID session IDs for create/import operations, and validates the resolved relative path remains inside its `<data-dir>/sessions` root before creating or removing a persistent session directory. This prevents request-controlled IDs from reaching filesystem operations. Qew validates Markdown link destinations with the browser URL parser, permits only `http:` and `https:`, and attribute-escapes accepted URLs before rendering them.
13. **Mutable session hierarchy**: Hem stores the parent relationship in `sessions.parent_session_id`, so adopting (`adopt session --parent`) or promoting (`promote session`) a session is a local relationship update only. Adoption requires the same Moneypenny and walks parent links to reject cycles; promotion clears only the selected session's parent, retaining its children. No Moneypenny state, history, memory, schedules, or active agent process changes.
14. **Coordinated gadget client updates (v1.78.0)**: Moneypenny's updater stages matching `moneypenny`, `mi6-client`, `hem`, and `gadgets` binaries from the release archive. The idle update transition installs `gadgets` even when absent from an older installation. Agents invoke the new scoped client, not Hem; daemon→Hem MI6 routing still requires the matching relay client. Top-level build/test/install and release packaging include the standalone, CGO-free `gadgets` binary.
15. **Non-interactive service provisioning**: `moneypenny install --non-interactive` uses the same platform service backends as the interactive wizard but validates all provisioning choices from explicit flags. It requires a selected service level and transport, requires a MI6 relay fingerprint for remote transports, and refuses to replace an existing service unless `--force` is explicit.
16. **macOS launchd provisioning**: Darwin service installation writes a LaunchAgent or LaunchDaemon plist with native `ProgramArguments` entries. It launches `$SHELL` (default `/bin/zsh`) with `-l -c 'exec "$@"'`, a fixed shell argument zero, and separate daemon binary/argument entries. This restores login-profile PATH inheritance for agent/MCP children without interpolating configuration into shell code. Existing direct-launch plists require installer replacement with `--force`; binary updates do not rewrite them. The installer explicitly enables its fully qualified label, bootstraps it into the `gui/<uid>` or `system` domain, and verifies registration with `launchctl print`. User-level installation rejects `sudo` so the LaunchAgent remains owned by its login user and can join that user's GUI domain; system-level installation uses the system domain. Uninstall uses the matching `bootout` operation and surfaces failures that are not caused by an already-absent service; the documented `No such process`/missing-service response is tolerated during replacement. This avoids shell quoting issues and the deprecated `load`/`unload` behavior that can report a misleading success after launchd rejects a service.
17. **Qew MI6 registration defaults**: Hem's authenticated `diagnose` response includes its configured MI6 control address and relay fingerprint. Qew reads these values when opening the Add Moneypenny modal, pre-filling the relay endpoint (but not Hem's control-session ID) and fingerprint. This avoids duplicated relay configuration and prevents session collisions while preserving editable inputs.
18. **Guided remote Moneypenny setup**: Qew extends the existing Add Moneypenny modal rather than introducing a parallel provisioning component. Hem's `setup moneypenny` command uses the Moneypenny updater's release API, signature verification, and embedded public key to return authenticated archive URLs and SHA256 digests (20-second overall timeout). Qew builds shell-quoted macOS Apple Silicon or PowerShell Windows x64 commands; the target checks the pinned digest before extraction/execution and delegates service configuration to the existing non-interactive user installer. macOS installs Moneypenny and the three companion binaries updated alongside it in `~/.local/bin` without overwriting existing files; Windows uses a fresh user-owned directory. The replacement checkbox emits `--force` for service registration only. Existing data and keys are preserved. No downloaded bootstrap script is evaluated and no relay credentials/private keys are embedded. Optional public-key authorization delegates to `add mi6-key` using Hem's admin identity and the supplied relay pin, then invokes normal Add with its existing connectivity validation and failed-registration rollback. Trust is retained on later failure rather than revoking a possibly shared key. The modal stays open to show results, and blank keys preserve existing trust. Agent CLI/provider setup remains external.

### Auth Flow

```
Client                              Server
  │── MsgAuth {public_key} ──────────>│  (server checks authorized_keys)
  │<── MsgAuthChallenge {challenge,   │  (generates challenge + ephemeral ECDH key)
  │     server_ecdh_pub} ────────────│
  │── MsgAuthResponse {signature,     │  (client signs challenge, generates ECDH key)
  │     client_ecdh_pub} ───────────>│  (server verifies, derives shared secret)
  │<── MsgAuthOK ────────────────────│
  │     [encrypted from here]         │
```

### Implementation Phases

1. Protocol & codec
2. Auth package (key loading, challenge-response, ECDH)
3. Transport layer (encrypted conn)
4. Session management (server-side)
5. Stdin batcher (client-side)
6. Client binary
7. Server binary
8. Dockerfile

## Moneypenny - Agent Session Manager

OpenCode's streaming argument builder terminates options with `--` before the
prompt. Its `--file` option is array-valued and otherwise consumes the trailing
prompt as a filename, exiting before producing JSON events. This boundary is
shared by fresh and resumed runs.

### Gadgets platform and capability boundary (v1.78.0)

Conversation gadgets read the authenticated caller's transcript directly on
Moneypenny. Peer requests require the independent `peer_conversations` grant
on the caller's daemon and a fresh grant check in Hem before it routes to
the tracked target's host. Every page repeats authorization; cursors are not
credentials. The target runs a bounded SQL query in a read snapshot over
user/assistant rows only. Keyset cursors bind the caller, target, filters and
ordering, cap traversal at the initial maximum turn ID, and detect history
resets using the session generation. Long reads resume at UTF-8 byte
boundaries; searches return short literal-match excerpts. This does not use
the paginated UI history or the daemon logs.

`gadgets/` is a standalone dependency-free Go module with
`cmd/gadgets`, built and installed alongside Moneypenny. It only parses commands,
reads stdin, posts JSON, and prints structured results; daemon code implements
all authorization, persistence, atomicity, and routing. See
[`gadgets/README.md`](gadgets/README.md) for the wire/CLI contract.

`handler/gadgets.go` binds `127.0.0.1:0` and serves non-browser POST requests at
`/gadgets`. `prepareGadgets` creates random session-bound bearer credentials,
keeps the credential maps in daemon memory, and injects `JAMES_GADGETS_URL` and
`JAMES_GADGETS_TOKEN` into the child environment. The daemon prepends its binary
directory to PATH so agents find the installed client. Credentials are neither
prompt content nor editable configuration; agent requests cannot specify source
identity. Closing the listener discards credentials, and a removed session is
rejected on the next capability lookup.

The endpoint accepts `{method,data}` and emits
`{success:true,data}` or `{success:false,error:{code,message}}`. It rejects
unknown request fields, trailing JSON, browser Origin headers, unauthenticated
requests, and unsupported methods; bodies and responses are bounded to 1 MiB
and 4 MiB respectively. The thin client's loopback-only HTTP transport rejects
proxies and redirects, pins `localhost` to `127.0.0.1`, has a 30-second request
deadline, and never retries writes. Client-side restrictions are defense in
depth, not the source of session authorization.

`sessions.gadget_capabilities` in the **operational** database persists
`memory`, `subagents`, `agents`, `create_agents`, `edit_sessions`, `edit_own_session`, `edit_own_subagents`, `moneypenny_logs`, `channels`, `hem`, `traits`, and `scheduling`; typed envelope fields carry
these through create/update/detail. Missing legacy values use defaults:
Memory, Subagents, and Scheduling true; all others false. Every gadget request reads
current capabilities, so revocation does not wait for a new agent invocation.
`notify` is always allowed for a valid session. Agents is a single list/message/artifact-read
grant across Hem-tracked agents, **never** session edit/delete authority.
Subagents permits creation plus direct-child/parent list and messaging, not
arbitrary siblings or descendants. Created children inherit the parent's current
capabilities; scoped gadgets have no agent-controlled permission override or implied
recursive revocation of already-created children.

Hem's shared capability flag helper and the existing TUI/Qew form components
expose explicit `--gadget-memory`, `--gadget-subagents`, `--gadget-agents`,
`--gadget-create-agents`, `--gadget-traits`, `--gadget-scheduling`, `--gadget-moneypenny-logs`, `--gadget-channels`, and `--gadget-hem` true/false controls. Copy inherits the source values
unless overridden; updates apply only specified settings. Notifications have an
always-available hint rather than a toggle. There is no master Gadgets toggle or
`--gadgets` flag; the daemon supplies tooling directly, gated by each capability.

`channels.*` is a default-off daemon-to-Hem capability for the caller's own
channel bindings. The daemon binds source identity; Hem rechecks current grants,
strictly decodes typed fields and derives session/host from that source. It
verifies channel ownership before set/enable/disable/delete, then reuses existing
channel commands with equals-form arguments. Providers/search/list/create are
likewise source-scoped. Credentials, plugin configuration, other sessions and
permission editing are outside this grant; the separate Hem administrative
proxy retains its existing broader authority. Capabilities are inherited like
other grants, without upgrading legacy sessions.

`moneypenny.logs` (v1.85.0) is an allowlisted daemon-to-Hem gadget route,
gated by the separate default-off `MoneypennyLogs` capability. Hem re-reads
the source session's current capabilities, strictly decodes only `name` and
`lines`, defaults the name to the tracked source host, and reuses
`GetMoneypennyLogs` with equals-form arguments. Target routing comes exclusively
from Hem's registry (FIFO/MI6); no agent-supplied file path, source identity,
or transport configuration is accepted. Existing `get_logs` line/byte limits,
error propagation, and truncation notices remain unchanged. The gadget response
uses the existing `TextResult` (`data.message`), subject to the gadget transport's
4 MiB encoded-response cap. The opt-in grant covers daemon-wide logs on any
registered host, potentially including other sessions' content; it is inherited
by gadget-created agents and copies like other capabilities. Scoped gadgets cannot
self-grant it; the administrative Hem proxy is the explicit broader exception.

For `subagents.message`, the literal target `parent` is resolved from the
authenticated source's current Hem tracking record before existing relationship
checks and callback delivery. No parent identity is copied into MP state or
required in agent prompts, and no discovery grant is needed. Missing/deleted
parents fail explicitly; explicit targets retain existing authorization.

`agents.create` has a separate opt-in `CreateAgents` capability; neither the
global discovery/message grant nor Subagents authorizes it. It shares the
strict `envelope.DecodeCreateAgentGadget` payload decoder with `subagents.create`
at the daemon and Hem boundaries. The payload allows only
prompt/name/nick/agent/model/path/moneypenny/traits/yolo.
Nickname values are forwarded as equals-form arguments to the existing creation
commands; both use `prepareSessionNick` to trim, check case-insensitive uniqueness
and compose the identity before creation. Successful creation persists the alias
through the existing store API.
The optional traits string preserves omitted versus explicit empty selection;
Hem forwards it as an equals-form `--traits` argument, never parses its value
as flags. Both creation paths reuse `resolveTraits` and `traitsSystemPrompt`.
Subsession creation now persists selected IDs in `session_traits` after successful
daemon creation, like top-level creation. Unknown traits fail before session
creation. Omitted traits retain existing behavior (top-level defaults, no subagent
traits); explicit empty selects none. Selection does not grant trait management.
Both creation routes fetch fresh permissions from the source Moneypenny and
inherit all current gadget permissions without request-controlled overrides.
Top-level creation calls the existing `CreateSession` with the source Moneypenny
by default (or the user-supplied registered `--moneypenny` target), `--async`,
and `--from=<authenticated-source-id>`, rather than `CreateSubSession`.
Its ordinary session defaults do not inherit a parent, project, or yolo setting.
`CreateSession --from` sets `source_session_id` and resolved `source_name` on the
existing create envelope; Moneypenny persists them on the first conversation
turn for existing chat attribution rendering. It does not set `parent_session_id`.
The same fresh source-session detail is the authorization source for optional
`--yolo`: gadget creation forwards it only when that authenticated source is
already yolo. Daemon runtime instructions advertise the flag only in that case.

Questionnaires live in the owning MP's conversation store. The authenticated
publish gadget validates the definition and checks the pending limit inside
the normal conversation-insert transaction. Qew requests pending cards via
`show session --questionnaires`, independently of the transcript page, and
keeps their DOM separate from transcript refreshes so typing is not interrupted.
An authenticated operator's resolution is routed by Hem to the tracked session.
MP checks the session and pending card, validates answers against the stored
questions, and closes the card and enqueues the answer in one SQLite transaction.
Submission claims an idle queue runner or waits behind existing work. The queue
drains questionnaire answers as standalone human rounds; discard just updates
the card and conversation revision. No separate attention request or storage
lifecycle is introduced; conversation deletion removes the cards.

Conversation artifacts are MP-owned snapshots with stable IDs. The session-authenticated
`artifacts.publish` and `artifacts.update` gadgets resolve relative paths against
the stored working directory, serialize writes/capacity checks with session
deletion, copies a bounded regular file, hashes it, and saves metadata/content
under `sessions/<id>/artifacts/<artifact-id>/`. Interrupted staging directories
are removed before the next write. Update stages new bytes and commits them by
atomically replacing metadata that points at the active content file, then
unlinks superseded bytes. A normal `artifact` conversation turn contains
publication metadata only; updates preserve the displayed card fields and
do not create conversation turns.
Artifacts survive provider session replacement and daemon restarts. Session
deletion removes artifact storage before deleting its database record; cleanup
errors are surfaced.

The shared `moneypenny/pkg/artifact` package owns wire types, quotas, preview
classification and bounded ZIP extraction. Qew imports this local module alongside
Hem to avoid separate archive rules/limits. Both Docker builder stages preserve the
sibling module layout, copying Moneypenny manifests before dependency download
and its source before compilation. `read_artifact` serves at most 192 KiB
per operator request, or metadata only; `read artifact` on Hem routes only
tracked sessions to their registered MP. Neither accepts arbitrary source paths.
Files are never pushed through the conversation/event channel.
Qew's conversation artifact list requests metadata on open via Hem's operator
`list artifact SESSION_ID` command, reusing MP's `list_artifacts` and the same
tracked-session routing as reads, independently of transcript pagination.
The list gets original send times from artifact turns, retaining fractional
seconds; replacing snapshot bytes does not change that date. The conversation
`A` shortcut reserves a tab during the key gesture, then selects the latest
non-project artifact from the same metadata listing and opens its existing View URL.
Operator-only `delete artifact SESSION_ID ARTIFACT_ID`
uses the same routing and serializes with MP artifact reads and writes. It
removes the snapshot directory, then deletes the card and bumps the conversation
revision. Retrying can finish card cleanup if the snapshot is already gone.
Cached previews stop serving the artifact when their existence check fails.

Qew fetches Copilot composer suggestions on demand through Hem's `list skill
SESSION_ID`. Hem routes to the owning Moneypenny, which runs the bounded
`copilot skill list --json` command with the session's working directory and
configured environment. Only enabled skill names and descriptions
cross the wire. Qew reuses the result for the current conversation visit and
ignores stale replies. The picker edits the draft without changing prompt dispatch.

Agent artifact list/download calls use the authenticated gadget relay, not
the administrative proxy. The caller MP and Hem check the existing Agents
grant on each request. Hem resolves the specified target against tracked
sessions, then relays metadata listing or bounded `read_artifact` chunks from
the owning MP. The CLI keeps the destination path local and stages bytes beside
it, validates the manifest and SHA-256, then publishes without overwriting.
Injected gadget instructions distinguish the daemon-bound caller from the
publishing session passed as the target and direct agents to use this relay
before requesting a manual copy.

Personal gadget deletes bind the target to the authenticated session on
Moneypenny. Project snapshots instead live in Hem's SQLite database, indexed by
project and artifact ID, independently of the publisher. Hem derives project
scope from the authenticated session and rechecks membership in SQLite when
accessing or changing bytes. It pulls a bounded temporary snapshot from the
caller's MP in verified chunks, then writes metadata and content atomically
under per-project quotas. The MP does not publish a card for staged content;
an interrupted transfer leaves at most one stage per session, replaced by the
next transfer or removed with the session. Project deletion removes its
snapshots in the same transaction. The operator's `project:ID` artifact scope
uses the existing Qew viewer and list without exposing project access to
agents outside the project.

Qew's authenticated View page keeps a stable URL and frames the authenticated
preview endpoint, which reuses a temporary preview only if its checksum still
matches MP metadata. Preview and Download retrieve the snapshot into private
temporary cache storage and verify a stable manifest and SHA-256 across chunks.
Downloads serve the original bytes with attachment disposition and discard the
cache. View independently inspects eligibility; ZIP extraction rejects unsafe
paths, special files, collisions and expansion beyond shared limits. Existing
chat rendering supplies cards; TUI chat supplies a textual summary.
Artifact action links override message-link text styling to preserve button contrast.

HTML/static assets use short-lived, random 192-bit capability URLs bound to a
single preview. Those asset URLs intentionally do not require Qew cookies:
opaque-origin HTML sandboxing strips same-origin access, and CORS permits bundled
module scripts to load without credentials. CSP allows bundled resources only,
not APIs/remote subresources/forms/frames/plugins; HTML cannot access Qew storage.
Qew renders up to 1 MiB of Markdown source with Goldmark's raw HTML disabled
and serves UTF-8 text literally as `text/plain`. Both use a stricter sandbox
without scripts or remote subresources. For historical Markdown/text cards that
lack a preview type, Qew offers View based on the stored filename and still
checks eligibility server-side.
PDF responses instead permit the native embedded PDF renderer. Capability paths
are never logged by the API logger, use no-referrer/no-store, and revalidate
session/artifact existence through Hem before serving cached content. They are
read-only bearer URLs, not a new account/session credential. Browser sandboxing
does not prevent an active document from navigating its own tab.

Artifact review reuses the verified preview cache but derives a separate
passive document from its entry file. Qew escapes plain text and rebuilds
HTML from allowlisted elements and presentation attributes. HTML and ZIP
reviews retain inline CSS and embedded images and fonts. ZIP stylesheet
links and image paths are restricted to the bundle, with CSP limiting
stylesheet, image, and font requests to that preview's cache URL path. The
review iframe permits same-origin selection reads from the trusted viewer,
but sandboxing and CSP block scripts, forms, and external requests; the
markup contains no navigable links or embedded frames. The normal preview
is unchanged.
The viewer highlights draft quotes using selection ranges in the review frame,
without modifying the reviewed text.
The authenticated, CSRF-protected review endpoint validates the bounded comment
batch and optional general comment, and checks the checksum against current MP
metadata at submission.
It sends one ordinary async `continue session` request to the publishing
session with a retry operation ID; review data does not require separate storage.

Four Qew admission slots bound concurrent transfers and retained previews;
oldest-preview eviction and 30-minute timers release files/slots. Active file
serves finish before deletion, shutdown clears retained previews, and subsequent
transfers sweep expired directories left by an interrupted process. Hem retains
no artifact cache. No report-specific MP listener or external application server
is started.

Shared traits use only `traits.list`, `traits.get`, and `traits.edit` on the
existing daemon-to-Hem `gadget route`. The daemon binds source identity from
credentials and validates the narrowly typed data. `traits.list` and
`moneypenny.list` require no capability grant: Hem returns metadata-only tables
(trait ID/name/default; host name/default/enabled), never trait prompts or host
addresses. Discovery requires a tracked authenticated source and a trusted Hem
route, but no live source-daemon permission lookup. Other list operations retain
their existing grants and scope.

For trait get/edit, the daemon checks the current Traits grant before forwarding.
Hem's `gadget_traits.go` repeats strict validation using
the shared `envelope.DecodeTraitGadget` decoder and requests fresh `get_session`
capabilities from the source's registered Moneypenny; missing/disabled grants and
lookup failures fail closed. No cached or request-asserted grant authorizes an
edit. Hem treats a trait assigned through `session_traits` as owned by that
session and permits agent-facing edits only for those traits; get remains
permission-gated read-only access to all definitions. This extends the existing trusted
operator-transport boundary, not a general trait-management route.

Trait showing reuses the existing command and name/ID resolution; body-only
edits call the existing `Store.UpdateTrait` with name/default pointers unset.
Bodies are not interpreted as CLI flags. The body is required, empty strings
explicitly clear it, and additional fields are rejected. Names, creation times,
default-enabled flags, and session mappings are preserved. Compose-at-write
semantics remain unchanged: editing a shared definition affects future trait
composition, not prompts already injected into running or stored sessions.
Runtime prompts and CLI/TUI/Qew controls identify this shared impact.

`prepareGadgets` replaces obsolete stored direct-Hem instructions with a
runtime, permission-filtered `<gadgets>` block and always adds notification
guidance. Scheduling exposes only session-local list/create/delete. Create
forwards `mark_ready` to the existing scheduler without requiring the Hem grant. Global
agent discovery/messaging and subagent operations route through Hem as described
below. Agents are instructed to use gadgets, never direct Hem, native memory
files, or direct database access. `agent/gadgets.go` grants non-yolo Claude only
`Bash(gadgets:*)`, and Copilot only `shell(gadgets:*)`, rather than the former
memory-directory/file-write grants. Native agent deny rules remain effective;
these grants do not promise every compound shell command or provider's permission
policy will allow execution. OpenCode retains its native permission behavior.

This is a **daemon API capability boundary, not an OS sandbox**. It does not
promise isolation from another process running as the same OS user or from a
yolo agent with broad native access. Operator Hem and the existing administrative
transports remain administrative; gadgets are not a retrofit of agent-scoped
authorization onto every Hem or Moneypenny command.

### Authoritative session memory (v1.78.0)

`moneypenny/pkg/memory` now stores each session's memory in
**`<sessionDir>/memory.db`**, independent of the daemon's operational database.

Note timestamps and optional `review_after` live in `memory_nodes`. The
additive migration leaves historical timestamps unknown. Normal writes set
the modification time and preserve an omitted review date; snapshot imports
restore the dates as stored. Note review queries reuse bounded, cursor-based
note listing with a subtree predicate. Qew claim review goes through Hem's
operator read commands to the session's owning Moneypenny, reusing the
bounded claim query and full claim lookup without expanding gadget access.
Its historical `<sessionDir>/memory` argument is retained internally only to
resolve the sibling database; that directory's README files are inactive,
unmanaged backups, not live storage. No importer, exporter, or synchronization
process reads or writes those trees. Each database has `memory_nodes`
(`path` primary key with binary collation, `title`, `description`, `body`,
`revision`). SQLite uses WAL,
`synchronous=FULL`, a 5-second busy timeout, and immediate write transactions.
Per-operation connections are closed promptly, with at most 16 databases open
concurrently and one SQL connection per handle. A fixed 64-lock stripe array
serializes operations per database without unbounded per-session bookkeeping,
avoiding SQLite journal/schema initialization races.
Gadget note reads use Unicode-offset SQL slices (requested limit at most 64,000),
then shrink the body to fit a 16,000 serialized-Unicode-character response budget,
including JSON escaping, metadata and envelope allowance. Total size and next
offset preserve access to large imported notes without changing stored content.
Runtime prompt inspection reads
only the bounded root slice and oversized-path/size metadata, not descendant bodies.

The empty path (`""`) is root; whole-tree listing returns root first, then
case-sensitive path order. `Children` selects immediate children. The logical
path normalizer rejects traversal segments, controls, invalid UTF-8, and
segments longer than 64 Unicode code points. Ordinary note writes additionally
cap total path length at 1,024 characters; copying preserves imported keys.
Descriptions are retained when
present or derived from the first non-empty body heading/line. Search is
Unicode case-insensitive substring ranking over paths, body, and metadata,
not FTS or a vector index.

`Set` delegates to `SetBatch`. All incoming paths and bodies are validated
before a transaction: duplicate normalized paths, invalid UTF-8, or a body
over **4,000 Unicode characters** fail the entire batch. Replacements and
missing ancestor creation commit together. Each successful replacement
increments that node's **current** revision in SQL; caller-supplied revisions
are ignored. `memory.revisions` returns only `{path,revision}`. There is no
historical body store, historical revision replay, or optimistic
compare-and-swap API for notes. Root deletion is refused; descendant checks and recursive
deletion happen in one transaction. Topics/subtrees containing structured claims
must have those claims moved or explicitly erased before topic deletion.

Structured records live alongside notes in `memory_claims`, with stable random
128-bit IDs, topic path, title/body, kind/status, categorical confidence/importance,
recorded/verified/review timestamps, JSON provenance and current revision.
Its topic foreign key restricts deletion of referenced notes.
`memory_links` stores directed typed edges with cascading foreign keys for
permanent erasure; FK enforcement is enabled on every connection. Replacements
check current revision and atomically validate the topic and replace outgoing
links. Corrections use retained disproven/superseded records rather than deletion;
there is no historical version log. Freshness derives from `review_after`, not
automatic probability decay. Existing notes are neither rewritten nor assigned
fabricated metadata. The stable claim IDs also survive topic moves and duplication.

`query.go` implements count- and serialized-size-bounded deterministic retrieval.
Claims use indexed ID ordering, subtree and category filters, JSON evidence
filters, and bidirectional typed-link exploration. A connection-local SQLite
function reuses Go's Unicode lowercase/substring semantics for text matching,
without FTS/vector dependencies. Note gadget searches/listings select bounded
metadata summaries directly rather than materializing the whole note tree.
Pages default to 10, cap at 50, and include a query-bound keyset cursor/has_more.
Cursors are continuations, not cross-request snapshots. Claims return qualified
240-character previews; full get includes provenance and up to 16 titles in
each link direction (plus an incoming-more marker), never recursive bodies.
Encoded claim validation reserves space for those derived titles so complete
records remain retrievable within the 16,000-character budget.
The memory gadget permission gate and session-bound credentials cover every
claim/query operation, including live revocation. Shared prompts teach search
plus hierarchy, source attribution, retained corrections and bounded unresolved
questions/negative results; compaction/distillation preserve the same distinctions.
Ponsonby uses these same APIs for host-owned shared stores.

#### Ponsonby ownership and execution

Hem owns the named-store registry, selected host/provider/model, defaults, and
per-session assignments. Moneypenny owns each store's
`<dataDir>/ponsonby/<storeUUID>/memory.db`, durable request queue, temporary
curator sessions and source transcript cursors. Operational tables are added
automatically; existing session memory and assignments remain unchanged.

Lifecycle requests carry trusted attachment descriptors and cached introductions
alongside existing gadget routing. Hem checks its authoritative assignment on
every scoped list/ask/result and internal publication route; source identity
comes from authenticated routing, never caller-supplied payload fields.
Explicit operator assignment changes persist before remote lifecycle requests,
so revocation remains authoritative even if the remote update fails.
Defaults apply only on creation, copies preserve source assignments, and imports
do not acquire sharing implicitly. TUI/Qew reuse their current session forms.
Dedicated Ponsonbies management screens use the same Hem commands as the CLI,
not new HTTP endpoints or a second registry. Qew reuses management rows, keyboard
selection and wizard modals; TUI reuses formField/createModel editing through a
custom submit callback, preserving the existing session submission path.
List views expose host/provider/model/default; details fetch the live introduction
and bounded retained jobs, with failed-job retry and confirmed deletion.
Edit forms exclude immutable name/host fields; backend errors preserve form input.
Qew curator selectors reuse `loadModels`/`modelOptionsHtml`, refreshing on host or
provider changes and generation-fencing stale discovery responses. Shared-store
assignment controls reuse one renderer/serializer across create, copy, subagent
and edit forms, backed by `list ponsonby`. Each store has off/read/publish modes,
serialized to the existing `--ponsonbies` flag; no backend configuration changes.
Unavailable assigned stores remain visible, and load errors require retry before
submission rather than interpreting failed discovery as an empty selection.

Consultation submits an asynchronous request rather than holding the existing
short-lived gadget transport open for an LLM turn. Result lookup is bound to
source session and store. Live list refreshes the store's root introduction and
caches it in Hem for later prompt injection; there is no per-message all-store
preflight. Agent-scoped gadgets cannot list unassigned stores or publish arbitrary
content. Store creation requires an explicit model rather than silently choosing
an expensive default.

One Moneypenny worker serializes curator runs and periodically publishes up to
16 unprocessed transcript turns. Publication uses attributed UTF-8 fragments and
stable per-store/source/turn/fragment request IDs with content digests. A source
cursor advances only after every selected publishing store accepts delivery.
Retries deduplicate retained requests; interrupted running requests become
pending after abandoned temporary sessions are cleaned up on startup. Curator
execution is at-least-once: a crash after a memory write can repeat that write,
so instructions require updating existing qualified claims rather than cloning
them. Read-only attachments receive no transcript jobs. Removing an assignment
does not retract accepted jobs or delete shared knowledge.
Store deletion still requires removing Hem assignments first. Moneypenny
serializes command handling and curator admission so deletion cancels and joins
the selected store's active run, including temporary-session cleanup, before
removing its memory. All associated job rows and the store definition are then
deleted in one transaction, regardless of job status. Already-selected work
cannot start after deletion; jobs for other stores remain intact.

The queue retains at most 64 records, never evicts active work, and evicts oldest
terminal records for admission or after 24 hours. Successful raw inputs are
cleared; failed inputs remain for explicit operator retry. Inputs cap at 32 KiB,
answers at 8,000 characters and the encoded memory-response budget. Errors and
cleanup failures surface explicitly; logs identify jobs rather than transcripts.
Shutdown cancels and joins the worker before closing SQLite, including updater
restart. A failed result write leaves recoverable running work until restart.

Each job creates a fresh provider session with only the Memory capability,
without permission bypass or persisted intermediate turns. Its session-bound
memory root maps to exactly one shared store; query-mode memory mutations are
denied. Tokens, temporary metadata and directories are removed after completion.
The provider's native tool process is not OS-sandboxed; the memory-gadget boundary
must not be described as filesystem/process isolation. Purpose and untrusted
transcripts are separated in curator instructions, which reuse the qualified
memory contract and maintain a concise root introduction.

All existing Hem/TUI/Qew memory operations still use
`show/list/search/update/delete_memory`, whose handlers now delegate to these
same SQLite APIs. Thus operator and gadget edits share the 4,000-character
validation and transaction semantics, rather than maintaining competing stores.
The existing tree browser, single-note editor, search, and synthetic root row
are reused. The Markdown note field no longer implies direct README file access;
the TUI accepts the empty root path when saving an existing root note.
Same-host duplication calls `CopyTree` on the authoritative snapshot, never
backup files. Cross-host duplication exports the same logical SQLite snapshot
as bounded JSON (4 MiB), without sending SQLite files or shared stores.
The source reads notes, claims and links in one transaction; the destination
restores them transactionally to a new memory database before registering the
session. The dedicated create RPC also accepts the optional transcript and
prevents older targets from silently dropping memory. Existing operator editors still manage notes only; claim CRUD
and deterministic queries are exposed through gadgets. Migration and copying preserve imported oversized bodies; ordinary
replacement writes must meet the limit.

### Legacy memory backups

The former files-to-SQLite importer and SQLite-to-files exporters are retired.
Legacy README trees remain untouched inactive, unmanaged backups only. No boot
hook, lazy retry, operational-database fallback, importer, exporter, or
synchronization process reads or writes them. The session-local `memory.db`
created by the authoritative memory APIs is the sole runtime store; previously
imported SQLite data remains usable. The documented rollout evidence supports
this repository-wide retirement, without asserting that every historical host
has been inspected.

### Root-first memory prompt

`handler/memory_prompt.go` owns the shared contract for normal runs,
compaction, and distillation. `prepareRunInstructions` first prepares gadgets,
then consults Memory capability (not the former provider/yolo memory gate).
Disabled memory adds explicit no-access guidance, compaction summarizes only,
and standalone distillation rejects the request before entering working state.
Custom compaction bootstraps a fresh agent with `NoPersistTurns` and no
schedule/channel metadata, commits the handoff atomically, then performs the
real continuation with `Resume=true`. Distillation progress is stored in a
separate keyed table (snapshot max turn id, configuration, chunk index), so
retries do not pollute the transcript or repeat completed chunks.
Enabled memory seeds a knowledge-only root if absent and reloads the actual root
body into `<root-memory>`. Initialization and read errors are surfaced.

Only the authored root is injected, not the recursive outline or descendant
bodies. The root target is **2,000 characters**, and its injected body is capped
at **4,000 Unicode characters**. Oversized imported roots are clipped only in
the prompt, with a `gadgets memory get` pointer to their complete stored content.
The separate `oversizedMemoryWarning` scans node sizes and emits an at-most
**2,000-character warning** identifying individual over-limit nodes and their
counts, with bounded paths and an omitted-count/navigation footer. It is not an
aggregate-tree limit and does not warn merely because many small notes sum to a
large total. Neither injection nor warnings truncate persisted notes.

System rules tell agents to follow relevant branches, repair incomplete indexes
using immediate-child listing, split large notes into focused children, and
update parent/ancestor summaries atomically while retaining knowledge. The root
is a navigation snapshot, not a transcript or a promise that memory contains all
prior history. Instructions are not stored as memory content. Adapter delivery
remains Claude's system-prompt flag, Copilot's custom instructions file, and
OpenCode's task prefix. Notifications are independent of Memory; legacy
`schedule-system-prompt` is not an authorization control and the compatibility
schedule-tag parser remains, without advertising direct Hem commands.

**Nonblocking snapshot requests**: A daemon-lifetime dispatcher owns one ordered
command worker and two independent workers for local read-only snapshots
(`list_sessions`, session detail/history/activity, schedule/channel lists,
version, daemon logs, and update status). Each queue holds at most 64 waiting requests;
overflow returns an explicit error without blocking admission to the other lane.
Subprocess-backed handlers are kept out of the snapshot lane. The dispatcher
survives MI6 reconnects, preserving mutation ordering even if an old handler is
still running. Disconnected connections cancel queued requests and suppress late
replies; ordinary piped stdio drains replies after input EOF. Responses and
notifications share a message-level writer lock to prevent JSON interleaving.
Running agents retain a stable notification writer whose transport is switched
under a lock on reconnect. Verbose logs record queue wait and durations of
handlers taking at least one second, with method/request IDs to distinguish
handler stalls from transport failures without extra per-poll completion logs.

**Hem MI6 request concurrency**: Each request uses its own relay client and
filters broadcast envelopes by both `type: "response"` and its unique
`request_id`. Hem no longer holds a shared MI6 mutex while waiting for a reply,
so slow commands cannot prevent dashboard snapshots from reaching Moneypenny's
read workers. Request IDs include time, process ID, and an atomic sequence;
connection checks use the same generated IDs. The local FIFO client remains
serialized because independent readers cannot safely demultiplex its shared
response pipe.

Streamed agent activity is the boundary for user-intervention markup. The
handler recognizes complete bounded `<NOTIFY_USER>` tags in persistent
thinking/text events, removes them from the activity turn, and creates a
separate durable `notification` turn plus a `chat_user_notification` event.
This keeps provider stream parsers independent from the UI while letting
Hem/Qew display Action needed before agent completion. It is a human-only
intervention path, never an agent-to-agent callback: prompt guidance directs
completion reports, review results, and blockers to the parent with
`gadgets subagents message`.

Moneypenny is a per-host daemon that manages Claude Code agent sessions. It receives JSON commands via stdio (directly or through MI6) and orchestrates agent subprocesses.

### Project Structure

```
moneypenny/
├── go.mod
├── cmd/moneypenny/main.go      # Entry point: stdio/MI6 modes, key management
├── pkg/
│   ├── envelope/               # JSON protocol types (command/response envelopes, error codes)
│   ├── store/                  # SQLite persistence (sessions, conversation history, schedules)
│   ├── agent/                  # Agent subprocess runner (claude CLI invocation)
│   └── handler/                # Command dispatch and method handlers
└── Makefile
```

### Key Technical Decisions

1. **Protocol**: Line-delimited JSON envelopes over stdio. Commands have `{type, method, request_id, data}`, responses have `{type, status, request_id, error_code?, data}`.

2. **Storage**: SQLite with WAL mode. The operational store owns session metadata/parameters/state/capabilities, ordered conversation history, queues, schedules, and other daemon records. Authoritative memory is separate: one `<sessionDir>/memory.db` per session, accessed through `pkg/memory`. Legacy operational memory rows are temporary import inputs, not a second live store. Operational connections use a five-second busy timeout, foreign keys on every connection, and immediate write transactions to avoid deferred read-to-write snapshot upgrades. The pool is bounded to four connections (one for in-memory stores).

3. **Agent invocation**: Supports multiple agent types. Claude: shells out to `claude` CLI with `--output-format json --session-id <id> -p <prompt>`, parses JSON output. GitHub Copilot: shells out to `copilot` CLI with `--resume <id> -s` and the prompt piped via **stdin** (no `-p`), uses `--yolo` for permissions, parses JSON stream output. Agent type is dispatched via `buildArgs()` and `parseOutput()` functions. Processes are tracked for stop/kill support. Copilot prompts go through stdin rather than an inline `-p` value because on Windows, npm installs the CLI as a `.cmd`/`.ps1` batch shim that Go runs through `cmd.exe`, which truncates the command line at the first newline — silently dropping everything after the first line of a multi-line `-p` prompt (observed as agents receiving only the first line of review comments). Copilot reads its prompt from a non-TTY stdin when `-p` is omitted, so piping sidesteps argv entirely (also avoids the Windows ~32KB argv limit). The `@file` form is unusable — copilot treats `@` as an attachment, not prompt text.

4. **MI6 integration**: Spawns `mi6-client` as a subprocess, piping stdio through it. Moneypenny auto-generates an ECDSA key on first MI6 use, stores it in `~/.config/james/moneypenny/`. Use `--show-public-key` to get the key for adding to mi6-server's authorized_keys.

5. **Session states**: `idle` (ready for commands) and `working` (agent running). `stop_session` cancels the handler-owned run and waits for the runner reservation to be released before draining queued prompts and returning to idle. Agent commands share process-tree cancellation: dedicated process groups on Unix, and PID-scoped `taskkill /T /F` on Windows. The same cancellation applies to context deadlines, shutdown, and one-shot calls, so killing an npm/Node launcher does not leave native Copilot holding its session lock. Reservations remain owned until execution exits, including cancellation before process startup; stop/delete errors surface rather than clearing tracking or deleting session state after a cleanup timeout. Process-tree termination errors are logged. A canceled run cannot publish a late response, retry recovery, or continue queued work. `continue_session` rejected unless idle.

6. **Error handling**: Standardized error codes (SESSION_NOT_FOUND, SESSION_ALREADY_EXISTS, etc.) returned in the response envelope's `error_code` field.

### Methods

- `create_session` - Create new session, run initial prompt, store result
- `continue_session` - Send new prompt to existing idle session
- `list_sessions` - List all sessions with status and agent
- `get_session` - Full session detail with conversation history
- `update_session` - Update session parameters (name, system_prompt, yolo, path)
- `delete_session` - Kill agent if running, remove session
- `stop_session` - Kill running agent, set session back to idle
- `queue_prompt` - Queue a prompt for a working session (auto-drained on completion)
- `import_session` - Create session with pre-existing conversation (no agent run)
- `summarize_session` - Invoke the session's agent as a one-shot over the full transcript and return a standalone summary. Reuses `CompactSession` (also used by the agent-side recovery path when the upstream session is lost). Exposed to hem so users can drive compaction explicitly via `hem summarize session` and bootstrap copies via `hem copy session`.
- `git_diff` - Run git diff in session's working directory, return output
- `git_commit` - Stage all changes (git add -A) and commit with a message
- `git_branch` - Create and switch to a new branch (git checkout -b)
- `git_push` - Push current branch to origin with -u
- `execute_command` - Run arbitrary shell command on the host (`sh -c`), return output + exit code
- `list_directory` - List directory entries (name + is_dir) at a given path, skipping hidden files
- `create_directory` - Create a new directory (parents included) at `path`/`name`, returning its resolved absolute path
- `get_version` - Return the moneypenny version
- `schedule` - Schedule a future continuation for a session (prompt + time)
- `list_schedules` - List all schedules for a session (pending, fired, cancelled)
- `cancel_schedule` - Cancel a pending schedule by ID

## Hem - Agent Orchestration CLI

Hem no longer stores a gadgets notice or exposes a master Gadgets session field.
Legacy markers remain recognized when displaying/copying stored prompts and
recomposing traits; Moneypenny strips obsolete tooling instructions and injects
current capability-filtered instructions on every invocation.
Trusted routing is persisted in the hidden `sessions.gadget_route`
field—not the editable agent environment—as `JAMES_HEM_ADDRESS` plus
`JAMES_HEM_FINGERPRINT` for MI6, or `JAMES_HEM_SOCKET` for a local server.
Create/copy/subsession and daemon-level updates overwrite the route from executor
configuration rather than caller environment values. Hem includes operator-only
`gadget_route` metadata with lifecycle commands so existing sessions acquire the
internal route when next opened or used. Moneypenny reads this hidden metadata
for routing and supplies the agent only its local gadget endpoint/credential.

Moneypenny's scoped endpoint routes agent operations using an internal `gadget
route` Hem request with one JSON argument `{source_session_id, method, data}`.
The source is bound by the authenticated daemon endpoint, not supplied by the
agent. A small wire client avoids a Moneypenny→Hem module dependency: local
requests use newline-delimited JSON over a Unix socket; remote requests use
`mi6-client --line-mode` with the daemon's `moneypenny_ecdsa` identity and the
persisted relay pin. Requests have a deadline, bounded responses and unique
correlation IDs; broadcasts are ignored and writes are not retried.

Hem strictly decodes method-specific data and consults its own current session
hierarchy. `subagents.list/message` include only direct children and the parent
(parent messages use the callback role); no sibling or descendant scope is
inferred. `agents.list/message` cover all tracked sessions but expose no
edit/delete operations. `subagents.create` fixes the parent/source server-side
and fetches the parent's current capabilities before using existing asynchronous
subsession creation. Agent-controlled prompt text is separated from operator
flags; callers cannot supply source identity, permission or route overrides.
For `copy session` through the Hem proxy, dispatch passes the authenticated
caller separately from CLI arguments. Hem places that caller's ID and display
label on the destination create envelope so the existing conversation
renderers attribute the handoff prompt correctly.

Hem is the top-level CLI that manages moneypenny instances and orchestrates sessions across them. kubectl-style verb+noun commands.

### Architecture: Client/Server

## Durable session watermarks and push recovery

The Moneypenny operational SQLite database is the sole authority for recoverable
conversation state. Each session has a monotonic `revision` and a
`generation`. Turn insertion/deletion and visible session-state mutations
increment the revision atomically with their SQLite transaction. Notifications
are emitted only after commit and contain the resulting watermark; notification
queues and event brokers are bounded and nonblocking.

The recovery path is intentionally not a second event journal. Hem forwards the
`reconcile session` command over the existing local/FIFO and persistent MI6
client seams; tests cover the store-to-handler-to-Hem broker path and the Qew
response handling, not a full subprocess MI6/browser deployment.
Moneypenny returns the current watermark plus at most 100 recent turns / 1 MiB,
bounded by incrementally marshaling the encoded JSON response (including UTF-8
escaping). History and reconcile pages carry a versioned URL-safe cursor with
generation, end-relative turn offset, and last turn ID; malformed or
stale-generation cursors are rejected. `next_cursor` and `has_more` propagate
through Hem to Qew. Generation changes request a reset; if a cursor gap cannot
be replayed from a journal, clients apply the bounded recent snapshot and use
existing history pagination for older turns. Qew maintains per-session
watermarks, suppresses stale hints, and triggers reconciliation on reconnect or
explicit overflow markers. Polling remains enabled and authoritative.

Hem uses a client/server architecture over a Unix domain socket (`~/.config/james/hem/hem.sock`).

- **Server** (`hem server`): Long-running daemon that owns SQLite, moneypenny transport connections, and all orchestration logic. Accepts line-delimited JSON requests on the Unix socket. Each connection handles one request/response.
- **CLI** (all other commands): Thin client that parses verb+noun, sends a JSON request to the server, receives a structured JSON response, and formats it for display.
- Commands return structured data (not formatted text). The CLI handles output formatting (`-o json/text/table/tsv`).

### Project Structure

```
hem/
├── go.mod
├── assets/
│   ├── embed.go             # go:embed for notification.wav
│   └── notification.wav     # Notification sound (embedded at build time)
├── cmd/hem/main.go          # Entry point: thin CLI client + server startup + chat REPL
├── pkg/
│   ├── cli/                 # Verb+noun command parser, plural/alias normalization
│   ├── protocol/            # Shared types: Request, Response (used by both client and server)
│   ├── server/              # Unix socket server, connection handling
│   ├── hemclient/           # Thin client that connects to the server socket
│   ├── store/               # SQLite (moneypenny registry, session tracking, projects)
│   ├── transport/           # FIFO and MI6 client for talking to moneypennies
│   ├── commands/            # All command implementations (return structured data)
│   │   ├── commands.go      # Core dispatch, session/project/moneypenny commands
│   │   └── notification.go  # Sound notification (embedded wav, afplay/aplay)
│   ├── output/              # Output formatting (json, text, table, tsv)
│   └── ui/                  # TUI (bubbletea + lipgloss)
│       ├── ui.go            # Top-level model, view routing, key bindings
│       ├── client.go        # Server communication wrapper
│       ├── styles.go        # Colors and style definitions
│       ├── dashboard.go     # Attention-based session dashboard
│       ├── sessions.go      # Full session list view
│       ├── projects.go      # Project list + create project form
│       ├── chat.go          # Conversation view with markdown rendering
│       ├── create.go        # Create session form
│       ├── edit.go          # Edit session form
│       ├── diff.go          # Git diff viewer
│       ├── importform.go    # Import session form
│       ├── shell.go         # Remote shell (execute_command)
│       ├── wizard.go        # 3-step create session wizard (mp, path, form)
│       └── moneypennies.go  # Moneypenny management view
└── Makefile
```

### Key Technical Decisions

1. **Client/server split**: Server maintains persistent state and connections. Clients connect via Unix socket or MI6 transport (using the `Sender` interface: `SocketSender` for local, `MI6Sender` for remote). The server can also accept commands from an MI6 control channel (`--mi6-control` flag, implemented in `server/mi6.go`). Server startup is dispatched before any client sender is constructed, so its own MI6 control fingerprint is parsed independently of a persisted remote default. CLI `set-default`, `get-default`, and `list defaults` also dispatch before sender construction and use the local Hem database. Qew and TUI default requests still use their connected server's store. The default connection can be persisted with `hem set-default server --hem ADDR` (MI6) or `--local` (Unix socket). The `--local` global flag overrides any stored default.

2. **Internal protocol**: Line-delimited JSON over Unix socket. Request: `{"verb":"create","noun":"session","args":[...]}`. Response: `{"status":"ok","data":{...}}` or `{"status":"error","message":"..."}`. One request/response per connection.

3. **CLI pattern**: verb+noun (e.g., `hem add moneypenny`, `hem create session`). Nouns accept singular and plural. Custom parser, no external CLI framework.

4. **Transport**: Server talks to moneypenny via FIFO (local named pipes) or MI6 (spawns mi6-client subprocess). Same JSON envelope protocol.

5. **Storage**: SQLite tracks moneypenny registry, session-to-moneypenny mapping, projects, and local session status (hem_status). Moneypenny owns session data; hem just knows where each session lives and its local completion state.

6. **Output formats**: `--output-type` / `-o` supports json, text, table, tsv. Default is text. Formatting is done by the CLI, not the server.

7. **SSH keys**: Auto-generates ECDSA key for MI6 transport, same approach as moneypenny. `hem show-public-key` to export.

8. **Projects**: Provide organizational context for sessions. A project has defaults (moneypenny, agent, path, system prompt) that sessions inherit when created with `--project`. Status: active/paused/done for filtering.

9. **Dashboard**: The default CLI retains its legacy table and ready/working/idle/completed semantics. Qew and the TUI request `dashboard --view=workstreams`, a typed `protocol.DashboardResult` computed by Hem from existing tracked sessions and the shared Moneypenny cache. No workstream entity, transcript fetch or agent call is introduced.

   `commands/dashboard.go` shares cached-data collection and availability overlay
   with the table path. The projection preserves actual execution, unread and
   completion independently, recursively groups descendants, and aggregates
   active execution/unread counts. Any unresolved request or active unread selects Needs you, otherwise any running selects
   In progress, then Quiet; wholly completed groups are optional. An offline
   session can remain unread without claiming it is ready or running.
   Missing parents become flagged roots. Cycles are flagged and one edge is
   broken at the lowest session ID, so every eligible session appears once.
   Project filtering retains ancestor context and completed bridges to live work.
   Qew's toolbar and `/` now open a multi-project checkbox picker through
   `renderWizardModal`, reusing `.mgmt-row` selection and native checkboxes.
   The `modal-project-filter` variant scopes checkbox/label layout overrides to
   prevent the generic form-field CSS from stretching checkboxes or stacking
   names. A bounded flex layout keeps the header/actions outside the scrolling
   list; rows and buttons retain 44px touch targets.
   A page-local exclusion set is applied to the full cached dashboard, not sent
   as multiple server requests. Matching descendants keep excluded ancestors
   as context only; counts and reasons exclude those ancestors and other
   excluded sessions. Sections are recalculated and sorted after filtering.
   The derived session's `projectContext` marker labels excluded ancestors as
   parent context and replaces their execution badge; it participates in row
   reconciliation signatures and never changes the authoritative cached data.
   `j`/`k` move, Space toggles, Esc closes, `n` deselects all known projects,
   `d` rebuilds exclusions from category Display defaults and completed status,
   and `q` clears exclusions without
   closing. The list also accepts `q` to clear. Project-management entry reuses
   this filter for single-project navigation; create defaults are only inferred
   when one named project remains enabled. Selection state stays page-local;
   the old dashboard text-filter control is removed, not the omnibar search.
   Manage's page-local Group by project toggle orders only Quiet workstreams
   by root project (unnamed last), adding project headings without splitting
   workstreams or mutating the authoritative cache. All sessions mode retains
   the same root-project grouping. The render structural signature includes
   project grouping so toggles and project changes reconcile headings correctly;
   keyboard navigation continues to derive from the rendered row order.

   Project categories live in Hem's `projects.category` (non-null text, empty
   default), added through the existing idempotent SQLite migration path.
   `create/update project --category` sets it (`--category=` explicitly clears);
   list output appends Category after the existing columns and show includes it.
   The existing Qew/TUI project forms and lists consume the same field.
   Project listing joins grouped Hem session tracking to return active
   (not completed) and completed counts, including assigned subagents, without
   contacting hosts. It appends Active, Completed and Display Status columns,
   preserving existing column positions and the saved Status. Hem derives
   `stale` only for active or paused projects with zero active sessions; Qew and the TUI
   use Display Status in their project lists. Editing, filtering and picker
   defaults still use the saved status; no lifecycle mutation or schema change
   is involved.
   The Qew and TUI project lists group projects by category with non-selectable
   headings; TUI viewport accounting includes these headings and preserves
   server ordering. Nullable `sort_order` columns on `projects` and
   `project_category_defaults` persist ranks through idempotent migrations.
   Listing sorts by category rank/name, then project rank/name, with unranked
   entries last; changing a project's category clears its rank.
   `list project` adds `category_order` without changing table columns.
   `reorder project/category --order JSON` validates complete, unique current
   membership inside the same transaction that writes ranks. Category reorder
   upserts only rank, preserving Display and Override filter.
   Qew extends existing project rows/category headings with pointer-captured
   drag handles and Up/Down keyboard support. Projects move only within their
   category; category moves keep groups intact. Saving reloads authoritative
   state; errors leave the displayed order unchanged and are surfaced.
   Qew derives category suggestions/groups from its project cache; there is no
   separate category entity or Moneypenny responsibility. The project loader
   initially excludes done projects and detects transitions to done without
   undoing explicit selection on ordinary refreshes. The picker groups active/
   paused and completed projects separately; a closed native details element
   contains completed groups at the bottom. Category controls have native
   indeterminate state, and j/k navigation uses only visible inputs/summaries.
   Batch selection reuses the exclusion set and cached dashboard projection.
   Category Display overrides are stored once per name in
   `project_category_defaults`; an absent setting means true. `list project`
   retains its table columns and adds `category_defaults` metadata, while
   `update category --name NAME --display=true|false` persists the setting.
   The same row stores `override_filter`, default false, added through the
   idempotent migration path. `--override-filter=true|false` updates it without
   changing Display, and vice versa. The list response adds
   `category_filter_overrides` alongside the existing boolean defaults map.
   Qew's existing Category defaults controls expose both settings with save
   failure rollback. During typed dashboard projection, an excluded session
   matches only if its category opts in and it has a durable attention kind.
   Matching request sessions retain their report and counts, while excluded
   ancestors remain context-only. No exclusion or cached dashboard data is
   mutated; resolution naturally removes the exception on the next refresh.
   Completed requests remain eligible; running/unread alone do not qualify.
   Legacy table responses have no attention metadata and remain project-filtered.
   Empty name represents Uncategorized (including No project). Qew's existing
   Projects page exposes these shared defaults; cache refresh applies them on
   initial load, new projects, category changes and default changes, but retains
   manual picker overrides during ordinary refreshes. Completed status takes
   precedence over default-on. This is visibility policy, not access control.
   Sorting uses parsed timestamps, then session IDs for stable ties.

   Both clients extend their existing dashboard models, rows, actions and refresh
   pipelines. Qew persists expansion by root ID and keeps a derived table cache
   for existing quick-switcher, title and notification consumers; presentation
   uses typed fields, not formatted status parsing. Search reveals matching
   descendants with ancestors. Selection is session-ID-based, while collapsed
   workstreams preserve each descendant's own execution state. Qew reuses its
   dropdown for Manage and row reconciliation for refreshes. Qew shows disclosure
   arrows only when descendants pass completion visibility; completed descendants
   with unresolved attention remain expandable. Completion and Show completed
   changes invalidate the parent row during reconciliation. Technical metadata
   moves into row details/selected-row context.
   Nicknames reuse the existing prefix presentation (`session-nick` in Qew,
   `nickname · name` in the TUI) rather than a separate workstream style.
   Qew workstream rows reserve the same fold-toggle column even when no
   toggle is available, then apply indentation only for hierarchy depth.
   The TUI's existing All sessions screen uses `L`; on expandable parent rows
   `h`/`l` fold/unfold using the same
   disclosure path as Left/Right in both clients.
   List/quick-switcher entry opens the chosen session directly with no synthetic
   parent navigation frame; q/Back returns to the originating list. Only child
   navigation from an actual conversation pushes that conversation onto the
   parent stack/browser history.
   Qew offers an uncollapsed diagnostic view. Only the
   exact older-server unknown-`view` flag error enables legacy fallback; other
   errors remain visible. Durable questions/blockers and unified notification
   persistence use the session report described below.

   **Durable attention**: Moneypenny owns `sessions.report` JSON, containing a
   bounded agent summary and one `SessionAttention` (kind, reason, monotonic
   revision, source and update time). Immediate SQLite transactions serialize
   updates. Identical requests are no-ops; summary-only updates preserve the
   request; explicit resolution retains a tombstone revision and requires
   compare-and-set against the current revision. Reading/reviewing, user messages
   and successful execution do not clear it. Moneypenny owns `failed`, including
   restart recovery; cancellations are not failures. Completed requests remain
   visible without contributing to active execution/unread counts.

   Session-scoped `attention.get`/`attention.set` gadgets enforce identity and
   reject agent-supplied failures. The CLI's `attention resolve` maps to the
   same setter with empty kind and expected revision. Operator resolution
   travels through Hem's `resolve attention` and Moneypenny's `update_attention`.
   Qew's command palette and TUI command mode bind lowercase `r` to the same
   revision-safe resolver used by the existing attention controls. TUI `r`
   falls back to history/activity refresh without attention; uppercase `R`
   remains a compatibility alias.
   Legacy notify/tags share this setter and deduplicate their transcript turn.
   Final response tags use the same path as streamed tags.
   Before executing a new conversation turn, Moneypenny uses a summary-only
   report update to clear stale dashboard text without changing the attention
   request or its revision. Auxiliary runs do not clear the summary.
   Shared run instructions require durable attention before waiting or ending
   a turn whenever user input, approval, or external action is required, not
   just while continuing background work. Questions/choices/approvals use
   `needs_answer`; external steps use `needs_action`. Plain final-reply questions
   are insufficient; optional offers and routine completion are excluded, and
   children route requests through their parent. This guidance is injected on
   each prepared run for all providers, independently of memory/yolo settings.

   List/show/history/reconcile responses carry the report, including unchanged
   metadata-only reconcile. A committed update advances the session watermark
   and emits `session_attention`. Hem updates the cached report by session
   revision, fences older in-flight list reports, then publishes dashboard
   invalidation and the session hint. Clients consume authoritative metadata
   before skipping unchanged transcripts. Attention hints for another session
   fetch only its show metadata, not its transcript.

   Existing rows, chat banners and notification components present the same
   durable state. Qew remembers delivered attention revisions in local storage
   with an explicitly warned tab-local fallback; TUI revisions live in the
   top-level model across refreshes/view changes/reconnects. Resolution and stale
   metadata cannot replay delivery. Qew generation-guards resolution callbacks;
   both clients reject older attention revisions. No provider-output schema,
   LLM classification, automatic reply resolution or new organization entity is
   involved.

10. **Async agent execution**: Moneypenny runs agents asynchronously — `create_session` and `continue_session` return immediately with session_id, agent runs in background goroutine. Hem polls moneypenny for completion when not using `--async`. This allows moneypenny to handle multiple concurrent requests.

11. **Session lifecycle**: Hem tracks a local `hem_status` (active/completed) separate from moneypenny's status (idle/working). Completing a session hides it from default lists/legacy dashboards; unresolved requests remain in workstream Needs you. Continuing a completed session automatically reactivates it.

12. **TUI**: Built with bubbletea + lipgloss. View-based architecture: `ui.go` is the top-level router, each view is its own model in a separate file (dashboard.go, sessions.go, chat.go, diff.go, etc). Messages bubble up to the top-level `Update()` which routes to the appropriate view. All views communicate with the hem server via the same Unix socket as the CLI.

13. **Markdown rendering**: Both assistant and user messages in TUI chat use `glamour` with `WithStylePath("dark")`. Must NOT use `WithAutoStyle()` as it sends OSC terminal queries that conflict with bubbletea's terminal control and break the TUI.

14. **Session import**: Supports both JSONL file paths and bare session IDs. For session IDs, walks `~/.claude/projects/` looking for `{id}.jsonl`. Parses Claude Code JSONL format: user messages as string content, assistant messages as text blocks from content arrays.

15. **Resilient deletion**: Session deletion proceeds with local tracking cleanup even when moneypenny is unreachable, reporting a warning rather than failing entirely. This handles stale/orphaned sessions.

16. **Prompt queuing**: When `continue_session` is sent to a working session, hem automatically falls back to `queue_prompt`. Moneypenny stores queued prompts and drains them after agent completion. Each queued prompt is stored as its own conversation turn, but they're joined for the agent. TUI shows queued messages optimistically with ⏳ and `[Queued]` labels.

    Qew uses `activity session --queue` to read a bounded authoritative snapshot of
    pending operator prompts, independently of transcript reconciliation. Edit
    and cancel resolve through Hem to the owning Moneypenny and target a
    session-scoped queue row ID. An edit changes only the text; cancellation
    deletes the row and terminalizes its client operation in one transaction
    so an idempotent retry cannot requeue it. Once the drain claims the row,
    both mutations fail. `chat_queue` notifications carry no prompt text.

17. **Dashboard async cache with broadcast refresh**: Dashboard and ListSessions use a shared moneypenny session cache on the Executor. On each call, cached data is returned instantly while a background goroutine refreshes the cache by querying all moneypennies in parallel (10s timeout). The first-ever call blocks synchronously (up to 3s) to populate the cache. Mutations (create, continue, stop, delete) invalidate the relevant moneypenny's cache entry and trigger an immediate background refresh. As each moneypenny responds during a background refresh, a broadcast message (`verb: "refresh", noun: "dashboard"`) is pushed through the MI6 control channel. The TUI's broadcast listener picks these up and triggers an incremental dashboard reload, so fast moneypennies update the display immediately without waiting for slow/offline ones.

18. **Reviewed/Ready state**: Hem tracks a `reviewed` flag per session. Sessions become unreviewed on `continue_session`, and reviewed when the user views conversation history AND the last turn is from the assistant. This ensures chat polling doesn't prematurely mark sessions as reviewed while agents are still working.

19. **Remote command execution**: `execute_command` runs shell commands on moneypenny hosts via `sh -c`. Exposed in hem as `hem run` and in the TUI as a shell view (`x` key). Shell view can be opened from any session/moneypenny context, inheriting the moneypenny and working directory.

20. **Version display**: All components log their version on startup. `hem version` and `hem --version` print the local client version before resolving a configured server or constructing a sender. This keeps diagnostics usable when a remote Hem configuration is incomplete, including a missing MI6 fingerprint. TUI shows the version in the status bar.

21. **Client-side notifications**: The TUI and Qew alert on new or meaningfully changed durable attention revisions, not routine WORKING→READY transitions. The TUI plays the embedded WAV file via `afplay` (macOS) or `aplay` (Linux). The WAV is embedded at build time from `hem/assets/notification.wav` using `go:embed` and cached at `~/.config/james/hem/notification.wav`. The `--silent` flag on `hem ui` disables sound. Qew reuses its bundled WAV audio, slide-in pop-over and browser notification; the bell toggles sound. Autoplay failures are logged without disrupting the dashboard/banner. Ordinary completion remains unread. CLI synchronous-command completion sounds are unchanged.

22. **Create session wizard**: TUI session creation uses a 3-step wizard (`wizard.go`): (1) select moneypenny from a list, (2) browse remote filesystem to pick a working directory via `list_directory` moneypenny method, (3) fill in prompt and options. Esc navigates back through steps. The wizard replaces the old single-screen create form for all TUI entry points (dashboard, project detail, session list). The path browser tracks the moneypenny's resolved absolute path (returned by `list_directory`) so navigation stays correct even when a request is sent as `~`; `client.listDirectory` returns this resolved path alongside the entries. **Dead-path fallback:** when the prefilled path fails to list (commonly a duplicated session whose working dir was deleted, or a copy onto a different host), the wizard retries **once** with `~`, which the moneypenny resolves to its own home, then adopts that as `currentPath` — guarded by a `pathTriedHome` one-shot flag (reset on any successful load) to avoid looping if home also fails. Qew mirrors this in `renderPathBrowser` with a `wizardState.triedHome` guard.

23. **Scheduled continuation**: Moneypenny stores scheduled continuations in `schedules`. An asynchronous startup check and 30-second ticks process bounded batches (32 schedules, at most one per session). `Store.DispatchSchedule` uses a write-reserved transaction and a conditional snapshot claim to atomically advance the occurrence, claim an idle session or enqueue a delivery, and persist its conversation markers. Recurring schedules reuse the same row/ID with the next time computed after now; missed intervals are skipped. `prompt_queue.schedule_id` has a partial unique index for recurring deliveries, coalescing ticks while one delivery is queued. Cancellation removes that queued delivery; edits apply to future occurrences. Limits are 100 active schedules and 32 queued scheduled prompts per session; full queues defer rather than discard occurrences. Intervals below 30 seconds are rejected. Completed schedule history older than 30 days is pruned in small batches. `mark_ready` completion markers and channel routing are preserved. The existing TUI/Qew schedule components continue using the same IDs and protocol. Queue drains read at most 32 prompts/1 MiB per override/routing/Ready group (an oversized first prompt is delivered intact), with remaining work retained for later runs. An empty drain marks the session idle in that same transaction; the scheduler recovers idle queues using the same handler continuation path. Continuations launch in a new goroutine so prior run buffers are not retained on a recursive call stack. Operator and channel continuation paths use the same conditional idle claim. Legacy duplicate schedules and queues require explicit offline cleanup; no automatic data-loss migration is performed. See SPEC's backlog/WAL recovery procedure.

**Session workspace provisioning.** For new and duplicate agents, Hem sends a scratch flag or a typed
worktree request instead of the ordinary path, so an older daemon rejects
rather than running in the source repository. The selected Moneypenny resolves
and stores the resulting path before launching the agent. Scratch lives in a
daemon-managed per-user workspace root keyed by the canonical session UUID;
deletion targets only this owned location, not the editable working path.
Worktree creation uses Git's non-forcing `worktree add -b` from the selected
checkout's `HEAD` and leaves the worktree outside the session's lifecycle.
Duplicates can combine either provisioned workspace with transcript copying, including across hosts.

24. **Git operations**: Moneypenny exposes `git_commit`, `git_branch`, and `git_push` methods alongside the existing `git_diff`. These run git commands in a session's working directory: `git_commit` stages all changes (`git add -A`) and commits; `git_branch` creates and checks out a new branch; `git_push` pushes the current branch to origin with `-u`. Hem exposes these as `hem commit session`, `hem branch session`, and `hem push session`.

25. **Dashboard auto-refresh**: The TUI dashboard polls moneypennies every 5 seconds in the background, regardless of which view is active. When a session transitions from WORKING to READY during a poll, a notification sound is played client-side. Both the TUI and Qew track session states independently and detect transitions locally.

26. **Queued message visual state**: The TUI preserves the "Queued" indicator (with its icon and label) on user messages across poll refreshes. The queued state is only cleared when an assistant response appears in the conversation, preventing the visual indicator from flickering or disappearing during polling cycles.

27. **Session sync**: Hem server periodically syncs sessions from all registered moneypennies (on startup + every 5 minutes). Queries `list_sessions` on each moneypenny and uses `INSERT OR IGNORE` to adopt unknown sessions without overwriting existing tracking data. This allows multiple hem instances to share moneypennies and discover each other's sessions.

28. **Sub-agents**: Sub-sessions use the same Moneypenny session model, linked by `parent_session_id` in Hem's SQLite. Agents use `gadgets subagents create/list/message`; the authenticated daemon binds the source identity and routes through Hem, which enforces current direct-parent/child relationships and inherits capabilities at creation. Operator `hem create/list/watch subsession/session` workflows remain administrative. `watch session` uses an in-memory polling loop to queue completed results to the parent. Dashboard/session listings hide sub-sessions, parent deletion cascades, and TUI/Qew chat views show linked subagents. No direct-Hem command prefix, relay fingerprint, or key is injected into agent instructions.

29. **Real-time agent activity streaming**: Moneypenny streams agent activity for Claude sessions using `--output-format stream-json` instead of the blocking `--output-format json`. The `runStreaming()` function pipes the agent's stdout, scans line by line, and parses each JSON event in real time. This is Claude-only; Copilot agents still use blocking `cmd.Output()` since they lack streaming support. Each session maintains an in-memory ring buffer of 30 events, protected by a mutex, with no persistence to disk. Activity events carry a type (`thinking`, `tool_use`, `text`), a human-readable summary, and a timestamp. The `toolSummary()` function extracts readable descriptions from `tool_use` blocks (e.g., file paths from read/write operations, commands from shell invocations). TUI and Qew poll the `get_session_activity` endpoint when a session is in the "working" state. Events are cleared when the agent finishes, so the UI only shows activity while work is in progress.

30. **Model selection**: TUI forms (wizard, edit) use cycling selectors for agent and model fields instead of free-text input. Models are discovered per moneypenny via the `list_models` method: Claude returns hardcoded aliases (sonnet, opus, haiku); Copilot shells out to `copilot -p` **with debug logging** (`--model auto --log-level debug --log-dir <tmp>`) and parses the authoritative `Listed models:` line the CLI emits after querying its `/models` endpoint — the full list (dozens of entries with display names), not the model's own hallucinated answer. Earlier versions asked copilot to *list* its identifiers in a prompt, which returned only the handful the model happened to name (~5); the debug-log parse fixes that. Embedding models (`text-embedding*`, not valid `--model` values) are filtered, and the old stdout-text parse is retained as a fallback. `--model auto` is used (not a pinned identifier, which would break when models are retired). The wizard caches models per agent type and reloads when the agent selection changes. The edit form loads models when the session detail arrives (using the session's agent type). Model options always include an empty value (no override / default). If the session already has a model not in the discovered list, it's added as an option to preserve it. **Qew mirrors this (v1.8.0):** the create wizard exposes Agent (dropdown defaulting to copilot), Model and Effort `<select>`s; changing the agent calls `syncWizardAgentDeps()` which rebuilds the effort options (`effortOptions()` mirrors hem's per-agent list) and re-fetches models via the `list-models` verb (a stale-fetch guard ignores a response if the agent changed again meanwhile). The edit-session dialog adds Model and Effort dropdowns (agent is fixed for an existing session); models are fetched from the session's `moneypenny`+`agent`, the current model is preserved as a `(current)` option when absent from the list, and clearing effort emits the backend's `none` clear sentinel. Shared JS helpers (`loadModels`, `modelOptionsHtml`, `effortOptionsHtml`) keep both dialogs consistent. The git diff review modal opens via a `modal-large` variant class (97vw/97vh, flex column) so large diffs are readable; `renderWizardModal(content, modalClass)` takes an optional class and the diff body (`.diff-content`) flexes to fill the height and **wraps long lines** (`white-space: pre-wrap; overflow-wrap: anywhere`) so no horizontal scrolling is needed. The Git Log modal shares the same `modal-large` variant. **Git log commit review (v1.10.0):** `formatGitLog` wraps each commit line (matched by the graph+hash regex) in a clickable `.log-commit` span carrying `data-hash`; a click delegate calls `showCommit(hash)`, which fetches `git-show session <id> --hash <hash>` (`git show --stat --patch`) and renders it through the *same* review machinery as the working-tree diff. The shared `diffReview` state gained a `mode` (`'diff'`|`'commit'`) and `commit` (hash) field: `renderDiffView()` swaps the title (Commit `<short>`) and actions (Back instead of Commit/Commit&Push) and `buildReviewPrompt()` swaps the boilerplate to reference the commit hash. `parseDiffLines(text, {commitPreamble:true})` leaves the commit-metadata/diffstat preamble (everything before the first `diff ` header) non-commentable since it has no file/line context. Stale-response races (log→commit→back→another commit) are guarded by a monotonic `gitViewToken` checked after every await; **Back** confirms before discarding unsent comments. This commit-review capability is Qew-only — the TUI's `diffTabCommit` shows commit contents read-only. The diff is parsed client-side by `parseDiffLines()` (a JS port of hem's `parseDiffMeta`) into per-line metadata (file, real line number, code), rendered as clickable `.diff-line` blocks; clicking opens an inline comment editor and saved comments live in per-line slots keyed by the line's sequential index. `buildReviewPrompt()`/`formatReviewComment()` are JS ports of the same functions in `hem/pkg/ui/diff.go`, producing a byte-identical review prompt that is sent to the agent via the normal `continue session --async` path (so TUI and Qew reviews are indistinguishable to the agent). The Qew header shows the running version: `main.Version` (build-time `-ldflags`) is passed into `web.NewServer` and served from an unauthenticated `/version` endpoint that `app.js` fetches on load.

31. **Session memory (hierarchical tree)**: The hierarchy remains a materialized path tree with an empty-path root and auto-created ancestors. Since v1.78.0 its authority is the session-local `memory.db`, not operational-database memory tables or Markdown folders. Legacy file trees are inactive unmanaged backups; no importer, exporter, or synchronization runs. The runtime injects the bounded authored root only; full outlines remain operator browsing data. See [Authoritative session memory](#authoritative-session-memory-v1780).

32. **Diagnostics**: `hem diagnose` uses a two-phase client-side architecture for streaming output. Phase 1 runs local checks (data directory, SSH keys, database) without a server connection, printing results immediately. Phase 2 sends a single `diagnose` command to the server, which pings all moneypennies in parallel, checks agent availability via `check_agents`, and collects cache/session stats. The CLI unpacks the structured `DiagnoseResult` and prints each section as it goes. JSON mode (`-o json`) buffers all checks and outputs a single JSON array at the end. Agent binary detection uses `exec.LookPath()` for cross-platform support (Windows, macOS, Linux). The `check_agents` moneypenny command is version-gated (≥1.0.0) for retrocompatibility with older moneypenny instances.

32a. **Targeted daemon instrumentation and administrative proxy (v1.86.0)**:
`diagnose --name HOST [--session-id ID --scan]` uses a single `get_diagnostics`
request with a 15-second Hem deadline, without all-host fanout or local database
checks. Session IDs are exact; no remote full-session enumeration is performed.
`gadgets hem …` serializes the remaining argv as `hem.command` and uses the
existing authenticated daemon-to-Hem route. Both ends check the default-off `Hem`
capability. Hem strictly decodes `{args: [...]}`, reuses `cli.Parse` and `Dispatch`,
and refuses internal route recursion and interactive/local commands. There is no
shell invocation or stdin forwarding. Output remains the standard gadget JSON
envelope; ordinary Hem server semantics are otherwise unchanged.

This grant intentionally supersedes the narrower capability boundary: an agent
with Hem administrative access can mutate other sessions and change permissions.
UI/help explicitly warn about that authority. Narrower gadgets remain scoped;
their newly created agents inherit current grants including `Hem`. Proxy commands
instead use ordinary Hem defaults and explicit arguments. The existing gadget
response cap and timeout still apply; a timeout does not cancel/undo server
mutations and the client does not retry.

The typed `GetDiagnosticsData` wire payload is `{}` or
`{session_id, scan_session:true}`; both scan fields are required together.
`GetDiagnosticsResponse` carries PID, runtime/OS memory, file sizes, SQLite pool
stats and dispatcher counts. Runtime uses `runtime/metrics` without a forced GC.
Windows uses `K32GetProcessMemoryInfo` for working-set/private bytes; Linux uses
resident pages from `/proc/self/statm`; macOS queries `/bin/ps` for this PID only
with a 500-ms deadline. Unavailable OS/file metrics have errors and omitted values.
No dependency was added. Heap/total-allocation counters are process-wide.

One independent lightweight diagnostic worker has queue capacity 4. Scans run on
the existing two read workers (queue 64), never the diagnostic worker. Lightweight
collection acquires no SQL connection and works even if the database is closed.
Scans use fixed indexed per-session count/status and UTF-8 byte aggregates with a
two-second deadline honoring earlier cancellation. No arbitrary SQL, text
materialization, or history-sized response arrays; status is capped at 64
characters. Input data/ID limits are 1,024/256 bytes. Scan failure returns the
runtime sample plus `session_error`, never zero-valued session metrics. Hem validates
the typed response and requested session identity without fetching full sessions.

Verbose protocol telemetry samples bounded complete request lifecycles: 10 ordinary
requests per one-second window, plus independent reservations of 2 each for
`list_schedules` and `get_session_conversation` (14 total maximum). Metadata polling
cannot consume the payload-read reservations. Admitted requests log
`handle_start`, `encode_start`, and `write_start` before work, then row/byte counts,
durations and process heap counters at completion. Admission persists across
transport reconnects; unrecognized response row counts are -1. Failure, queue-full
and >=1-second handler warnings remain outside sampling. Transport delivery still
shares the serialized writer, so that bottleneck can delay diagnostic responses.
Gadget routing additionally performs a fresh `get_session` permission lookup that
can queue behind saturated readers; direct operator diagnostics avoids that
dependency. This does not introduce unsafe capability caches, pagination, polling
changes, queue cleanup, log-rotation changes, or a claim of fixing the live RAM spike.

33. **Session summarization and copying**: `hem summarize session` exposes the existing `CompactSession` helper to users so they can produce a standalone summary of a session's history on demand (originally written for the agent-side recovery path when an upstream agent's session is lost). `hem copy session SOURCE_ID` builds on top: it fetches the source session detail via `get_session`, asks the source moneypenny for a summary via `summarize_session`, then runs the regular `create_session` path on the target moneypenny (which can differ from the source). Parameters default to the source's values and are overridden by any explicit flag, including `-m` for cross-host copies. The summary is wrapped in `<prior-session-summary>` tags inside a preamble that explains the new session is a continuation; trailing args (if any) are appended as the actual user follow-up, otherwise a stub "acknowledge and await further instructions" is inserted. Source session is preserved. The TUI surfaces this via `y` (open the create wizard prefilled from the selected session; submit triggers `copySession` instead of `createSession`) and `S` (open the summary view, which renders the summary and offers a save-to-file modal prefilled with `<cwd>/<session-name>-summary.md`). Qew mirrors the TUI's copy flow with a **Duplicate Session** action in the chat Actions menu: it reuses the create wizard in copy mode, prefilling from `show session` and submitting via `copy session`. Because copy inherits source values per-field, Qew omits `--system-prompt` unless the user edits the prefilled prompt (so the backend's marker stripping still runs), emits an explicit `--yolo=true|false` (the only way to override a yolo source given the backend's `yoloExplicit` prescan), and forwards any source trait IDs that have no checkbox (e.g. since-deleted definitions) so they aren't silently dropped. `summarize_session` returns a `turn_count` (`CompactSession` now returns `(summary, turnCount, error)`) so callers never conflate "no history yet" with "the summarizer agent returned an empty string despite stored turns": when `turn_count > 0` and the summary is empty, `hem copy session` aborts and `hem summarize session` errors out (instead of fabricating a `(no history)` preamble/result), since an empty summary over a non-empty transcript indicates a transient summarizer failure (e.g. the session's stored model was later retired by the agent CLI). The literal `(the source session had no conversation history yet)` fallback is reserved for genuinely empty sources (`turn_count == 0`).

34. **Persistent model cache**: `list_models` against copilot shells out to `copilot -p` which takes 10-20s. Moneypenny memoizes the result in-process (24h TTL) but loses it on every restart. Hem persists the same result in its SQLite (`model_cache` table, keyed by moneypenny+agent). `hem list-models` is now cache-first: a cache hit returns immediately, a cache miss queries the moneypenny synchronously and writes the result. Every session-creation verb (`create session`, `create subsession`, `copy session`) fires `asyncRefreshModelCache(mp, agent)` after the moneypenny accepts the create, so the cache stays warm without paying latency on the user's path. ContinueSession deliberately doesn't warm — the session row doesn't carry the agent, and continuing isn't a wizard entry point.

    Hammering protection is layered: a 60s freshness floor skips refreshes when the cache row is younger than a minute, AND a `sync.Map` of in-flight refreshes ensures only one goroutine per `(mp, agent)` runs at a time. The floor alone would be TOCTOU under burst creates (multiple goroutines pass the check before any writes); the in-flight map closes that race.

    Empty-response handling is split by caller: background warmup and cache-miss paths treat empty as transient (preserve any existing good row), while `--refresh` and `refresh-models` write through (lets users recover from a permanently revoked source — without this, a stale row would outlive the access). `RefreshModels` returns a short confirmation instead of the model list to keep the verb's output focused.

    Cache rows are dropped when a moneypenny is deleted so re-adding the same name doesn't surface a stale list. The TUI's wizard automatically benefits — `listModels` goes through this cache-first path with no client-side change.

35. **Agent traits**: Traits are reusable, hem-level system-prompt snippets (`id`, `name`, `prompt`) toggled on/off per session. They live entirely in hem (moneypenny is unaware), persisted in two SQLite tables: `traits` (definition) and `session_traits` (the `session_id`↔`trait_id` selection mapping, cleared on trait delete). Trait CRUD mirrors projects (`CreateTrait`, `GetTrait` by id-then-name, `ListTraits`, `UpdateTrait` with nil-pointer = skip, `DeleteTrait`, plus `SetSessionTraits`/`GetSessionTraits`).

    Trait composition is **compose-at-write**: selected trait prompts are rendered into the stored system prompt at create/update time. The effective order is **base → traits → gadgets → memory** (with nick first when present), but capability-filtered gadget instructions and current root memory are composed by Moneypenny at invocation time, not stored as fixed Hem command blocks. Arbitrary trait text is bounded by `<!--james:traits:begin-->`/`<!--james:traits:end-->` sentinels; `stripTraitsBlock`/`insertTraitsBlock` preserve surrounding markers. Trait stripping matches sentinel text independently of leading newlines, including after nickname removal consumes the separator; incomplete blocks remain unchanged. This keeps managed traits out of the editable base prompt and avoids duplicate composition on copy/update. `resolveTraits` parses comma-separated IDs/names, de-duplicates in order, and rejects unknown traits.

    `CreateSession`/`CopySession` append the traits block and persist the mapping via `SetSessionTraits`; the daemon adds gadgets/memory at invocation time. `CopySession` inherits the source's traits unless `--traits` is given (and strips the inherited traits block to avoid double injection). `UpdateSession` detects an explicit `--traits` (pre-scanning args, like `yoloExplicit`, so an empty value can clear all traits), strips the old block, inserts the new one, persists the mapping, and re-sends the recomposed prompt — so subsequent chat turns use the new traits. A lazily-cached `getCurrentSP()` closure is shared by traits and nickname recomposition so both operate on the same evolving prompt within a single update. Editing a trait *definition* does NOT retroactively rewrite existing sessions (only a session's selection change recomposes that session). `ShowSession` strips the traits block from the displayed prompt and returns the selected IDs from `session_traits` (not parsed from the prompt).

    TUI: a dedicated traits management view (`traitsModel` + `editTraitModel` in `traits.go`, dashboard key `t`) lists traits with new/edit/delete. Trait selection in the create wizard and edit-session form reuses the existing bool `formField` (rendered as `[x]`/`[ ]`) with a new `traitID` field; trait fields are loaded asynchronously and appended to the form, and the serialization loops collect checked trait IDs into `--traits`. The edit form extends `original[]` so change-detection works and emits `--traits` (possibly empty) only when the selection changed. Qew exposes the same: a **Traits** nav button with a management view, plus trait checkboxes in the create wizard and edit-session dialogs (the generic verb/noun API needs no new endpoints).

    **Default traits & UI polish (v1.7.0):** traits carry an `enabled_by_default` boolean (column added to `traits`, migrated via the standard idempotent `ALTER TABLE … ADD COLUMN` loop; `--default=true|false` flag on `create/update trait`, surfaced as a "Default" column in `list trait` and an "Enable by default" toggle in the editors). The `--default=value` single-token form is used deliberately because Go's `flag.BoolVar` cannot consume a space-separated boolean value (`--default false` would parse as `--default=true` plus a positional `false`); `UpdateTrait` takes a `*bool` (nil = leave unchanged) with explicit-arg detection so the flag can be toggled off. `CreateSession` applies default-enabled traits **only when `--traits` is entirely absent** (detected by pre-scanning args, mirroring `traitsExplicit`); an explicit `--traits` — even empty — wins, so deselecting all traits in the UI is honoured. To make this robust against the asynchronous trait load, the create wizard / Qew create flow emit an explicit `--traits` **only after traits have loaded** (`traitsLoaded` / `traitsCache.length`); before that they omit the flag so backend defaults still apply. Default traits are pre-checked in the create wizard (create mode only, not copy). Form label columns are now sized dynamically (`formLabelWidth`, clamped to `[16,40]`, with display-width-aware `truncateDisplay`) instead of a fixed `Width(24)`, so long trait names no longer wrap; the `"Trait: "` checkbox prefix was dropped.

35b. **Session nicknames**: An optional per-session **nickname** (hem-level alias) persisted in a new `sessions.nick` column (migrated via the idempotent `ALTER TABLE … ADD COLUMN` loop). Uniqueness is enforced case-insensitively in `SetSessionNick` (rejects a nick already held by another session; empty clears); `GetSessionByNick` does the reverse lookup. Nicks serve three roles:

    (1) **CLI selector.** A central resolver `resolveNickArg` runs in `Executor.Dispatch` (before the verb switch) for every command **except** the two assignment commands `create session` / `update session` (which read `--nick` as a value to write). It strips a `--nick VALUE`/`--nick=VALUE` token from the args, resolves it via `GetSessionByNick`, and rewrites it to `--session-id <id>` appended at the end — safe because `parseFlagsFromArgs` reorders flags before positionals, and essentially all session-targeting commands define `--session-id`. An unknown nick is a clear error; resolution is nick-only (no session-name fallback, per KISS).

    (2) **Display + filter.** The nick is appended as a trailing `Nick` column to the `list session` and `dashboard` `TableResult`s (trailing so existing positional clients don't break), read from the tracked session row (`sess.Nick`). The hem TUI parses the new column into `sessionInfo`/`dashboardEntry`/`sessionDetail` and renders it as a dim `nick · Name` prefix in the sessions list and dashboard; both `filteredSessions`/`filteredEntries` also match against the nick. Its chat view also prefers `sessionNick` over `sessionName` for assistant-message attribution. Qew mirrors this: `row[9]` → `e.nick`, a `.session-nick` span prefix, and the nick added to the dashboard fuzzy-match string; `renderChat` likewise prefers `currentSessionNick` for assistant-message labels.

    (3) **Identity in the system prompt.** When a nick is set, `nickSystemPrompt` composes `Your name is <Title>, you may refer to yourself as such.` wrapped in `<!--james:nick:begin-->`/`<!--james:nick:end-->` markers and `applyNickBlock` prepends it at the **very top** (order becomes nick → base → traits → gadgets → memory). `CreateSession` prepends after traits/gadgets are appended (so nick stays at index 0) and persists via `SetSessionNick` only after the moneypenny accepts the create. `UpdateSession` detects an explicit `--nick` (pre-scan, like `traitsExplicit`), recomposes through the shared `getCurrentSP()` closure via `applyNickBlock`, and persists the mapping only after the prompt update lands. `ShowSession` strips the nick block from the displayed prompt and returns the stored nick; `CopySession` strips any inherited nick block and does not carry the nick over (nicks are unique). The nick is settable in the TUI create wizard / edit form and the Qew create/edit dialogs (a **Nick** field; the copy wizard omits it since `copy session` has no `--nick`).

    Qew's shared `agent-face.js` renderer hashes the James session ID, not
    the nickname or provider session ID. Dashboard rows, the quick switcher,
    and conversation messages reuse the avatar renderer at 32×32. The
    conversation header uses the same renderer at 64×64, independently of
    title truncation, and refreshes it when the avatar catalog changes. Conversation
    turns use the current session ID for assistant replies and the source ID
    for attributed agent messages. Qew reuses the profile photo picker for
    agent overrides and center-crops uploads to 128×128 PNGs. Hem validates
    and re-encodes the bounded image and stores it in SQLite, keyed by the
    tracked session or the single shared operator profile. Session deletion
    cascades to its photo. Avatar commands are operator-only and image
    bytes stay out of request logs and dashboard/event payloads. Qew loads
    a version catalog for cache-busting and serves photos through its
    authenticated image route; missing overrides use the existing fallback.

35c. **Agent-to-agent message attribution**: The authenticated gadgets endpoint supplies the source James session ID server-side; identity is not trusted from an agent-provided `--from` flag or environment override. Hem resolves the source display label from nick/name/short ID and sends `source_session_id` and `source_name` on `ContinueSessionData` or `CreateSessionData`. These persist with conversation turns and queued prompts, preserving provenance for messages and initial subagent prompts. Parent replies use the `callback` role. Renderers use `source_session_id` to distinguish agent-authored user turns, rendering their source label with a red `🕴️` rather than the human blue `🧑‍💻`; `source_name` supplies the name. Qew retains its browser-local `qewUserLabel` preference for human messages. Legacy administrative Hem attribution support is not gadget authorization and is not advertised to agents.

Hem acknowledges a gadget message as accepted only after the destination
Moneypenny accepts the continuation or queue request. The acknowledgement
does not report execution completion.

Qew does not inherit the parent's Moneypenny when opening a subagent. Session
details take precedence over navigation hints for the header and model catalog.

Qew renders attributed user turns and callbacks with native disclosure controls.
The first line previews the body; open disclosures survive transcript refreshes
by their persisted turn IDs without changing the saved conversation.

Moneypenny builds agent failure system notes in the handler, so the existing
conversation/history transport and Qew/TUI system-note renderers show the same
readable diagnostic without separate UI parsing. Notes use allowlisted OpenCode
categories and validated HTTP status, the invocation's agent/model, typed process
exit codes, and fixed recovery advice. Raw error messages, provider output and
stderr are excluded; unknown failures use a generic explanation rather than
guessing a cause. Memory preparation is distinguished by its typed cause, never
substring matching. Historical `agent_run_failed` markers remain unchanged.


36. **Copilot reply assembly**: Conversation turns distinguish the final `assistant` reply from the dim "train of thought" (`thinking`/`agent_text` turns). Claude has a dedicated `result` event for the final answer, so its streamed `text` blocks are persisted as `agent_text` and the handler dedups the trailing duplicate against the `result`. Copilot has **no** result event — the answer is conveyed purely through `assistant.message` events. Copilot tags each `assistant.message` with a **`phase`** field: `commentary` for pre-tool narration ("Now let me look at X", emitted as its own message, often carrying a `toolRequests` array) and `final_answer` for the concluding reply. Accumulating *every* message into the reply made it very chatty (all the preambles leaked into the bubble). `runCopilotStreaming` now **classifies at end-of-stream**, mirroring Claude's split: it buffers each message/reasoning event in order (recording the `phase`), then — **when any message carries a phase** — the reply is exactly the message(s) tagged **`final_answer`** and everything else is train of thought. This is the provider's own ground truth and is robust to tool-call position. For **older Copilot builds that omit `phase`**, it falls back to the prior positional heuristic: the **trailing contiguous run of no-tool messages** (the model talking after it stopped acting), with a **further fallback to the last non-empty message** if there is no such run (so an answer bundled with a housekeeping tool call is never hidden). Empty tool-only messages are recorded solely as boundaries for that fallback and never persisted. Everything else — preamble narration (persisted as `agent_text`) and reasoning (persisted as `thinking`) — is written to the train of thought in original order; the reply itself is **not** persisted there (the handler stores it as the `assistant` turn, so the Claude-only dedup is a no-op for Copilot). All events still stream live via the activity buffer during the turn. The reply is computed before `cmd.Wait` so the error path still carries partial text for diagnostics.

37. **Qew chat scroll-back pagination**: The Qew chat view loads only the latest page of turns on open and lets the user scroll up to fetch older history, porting the TUI's incremental-history model (`hem/pkg/ui/chat.go`) to `qew/pkg/web/static/app.js`. `chatConversation` holds **only** server turns (pending queue metadata is held separately), ordered older→recent; `chatRecentCount` tracks the size of the latest poll window and `chatTotal` the server total. The 3s poll (`loadChat`) fetches the recent window with `history session --count 50 --from 0` (where `from` is **end-relative**) and folds it in via `mergeRecentHistory`: because new turns shift the end-relative boundary, the count of preserved older turns is `clamp(prevServerKnown - recent.length + delta, 0, prevServerKnown)` with `delta = total - previousTotal`. Two degenerate cases reset to the recent window to keep the array contiguous (the invariant `loadOlderHistory` relies on): a shrinking total, and a burst larger than one page (`delta > recent.length`, which would otherwise leave an unrecoverable gap — the same case the TUI logs as "gap detected" but Qew handles by resetting rather than concatenating). Scrolling to within 60px of the top calls `loadOlderHistory`, which fetches `--from chatConversation.length` and **prepends**, preserving the viewport by offsetting `scrollTop` by the added height. Two mutators (poll + older-fetch) never corrupt the shared array: the poll **skips the merge while `chatLoadingMore`** is set (only updating `chatTotal`), and the older-fetch **discards its response if the session changed or `chatTotal` moved** during the await (the user simply scrolls again to retry). A stale-session guard (`sessAtStart`) in `loadChat` prevents a late poll from overwriting a different session's state. `renderChat(prepend)` reads the merged globals plus cached schedules/subagents/activity (so an older-fetch re-render needn't refetch them), renders pending messages from the authoritative queue snapshot, and preserves the reading position across polls (restores `prevTop` instead of resetting to 0) unless the user is near the bottom or a `chatForceScrollBottom` one-shot (set on send) forces the bottom. The scroll listener is attached once at init and stays correct across session switches because `openChat` resets all pagination globals.

38. **Qew keyboard navigation**: A single document-level `keydown` listener (attached once at init) gives the Qew SPA TUI-parity keyboard control, dispatching by the active view (detected via the views' inline `display` style and `currentSession`) and bailing out entirely when a `.modal-overlay` is open. On the dashboard, `j`/`ArrowDown` and `k`/`ArrowUp` move a selection highlight and `Enter` opens the selected row (reusing the shared `openDashEntry()` helper that the row click handler also calls, so subagent rows open their parent then `_openSubagent`). Selection is tracked by **session id** (`dashSelectedId`), not list index, so it survives the 5-second dashboard re-render: `renderDashboard` records the rows in display order into `dashEntries` and calls `applyDashSelection()` to re-apply the `.session-row.selected` class after every rebuild; `dashMove` clamps at the list ends (no wrap, mirroring the TUI) and `scrollIntoView({block:'nearest'})` keeps the selection visible. **Render-skip optimization (v1.44.1):** the 5-second poll previously rebuilt the entire list via `container.innerHTML = html` (and re-attached every row click handler) on every tick even when nothing changed. `renderDashboard` now reconciles instead. It computes a **structural signature** (`lastDashRenderSig`) over only each filtered row's `[category, sessionId]` (i.e. grouping + identity + order). When that matches the previous render (and rows already exist) it keeps every existing `.session-row` element — and thus its click handler, which reads the freshly-reassigned `dashEntries[i]` by identical index — and patches **only** the rows whose content actually changed: a per-row content signature (`dashRowSigs[sessionId]`, covering name/nick/project/status/subInfo/agent/moneypenny plus the computed relative-time label and a has-time flag) is compared, and only on a mismatch is that one row's `data-session-name`/`data-mp` attributes and inner HTML (`dashRowInner`) rewritten. So a single status transition or a ticking "2m→3m ago" label touches just that row, not the list. Only a structural change (a session added/removed/reordered, a category change, or changed project exclusions — all of which move the structural signature) falls through to the full rebuild path, which regenerates the category headers + rows via the shared `dashRowInner` helper, re-attaches click handlers, and repopulates `dashRowSigs`. The structural signature and `dashRowSigs` are reset in the empty/no-match branches so returning to a populated list forces a fresh rebuild. Dashboard keys are ignored while focus is in an `input`/`textarea`/`select`/contentEditable or when a modifier (ctrl/meta/alt) is held, so they don't clobber form fields or browser shortcuts. Pressing `Escape` on the dashboard opens `showDashboardShortcuts()`, a read-only modal listing dashboard controls. `/` opens the multi-project checkbox picker; `q` clears project exclusions. The picker handles its own j/k, Space, q and Escape before generic modal routing. The selection highlight uses an inset `outline` (not a `border`) to avoid reflowing the row layout. While a `.modal-overlay` is open the listener stops dispatching view-nav keys, but `Escape` is special-cased to invoke `escapeCloseModal()`, which clicks the modal's own close button (the first `Close`/`Cancel`/`Back`/`OK` `button` in the modal's primary `:scope > .modal-actions` row) so the button's logic still runs (e.g. the diff review's confirm-before-discard); if focus is inside the inline diff comment editor (`.diff-comment-editor`), it instead clicks that editor's Cancel so a stray Escape doesn't blow away the whole review. **TUI-parity extension (v1.15.0):** in a conversation `Escape` no longer calls `closeChat()`; instead it opens an in-chat **command palette** (`openCmdPalette`), a `.modal-overlay` whose inner `.cmd-palette` div is tagged so the keydown handler can route single-key actions to it (`c`/`e`/`y`/`g`/`s`/`d`/`q` → complete/edit/duplicate/diff/stop/delete/back, `Escape` → `closeCmdPalette(true)` which removes the overlay and refocuses `#chat-input`). The palette branch runs *before* the generic modal-Escape branch and ignores ctrl/meta/alt and auto-repeat; `runCmd` tears the palette down (`cmdPaletteOpen=false` + `closeWizard()`) before invoking the action so follow-up modals aren't shadowed. The dashboard branch gained single-key shortcuts: global `m`/`b`/`n`/`p`/`t` (moneypennies / bell-sound toggle / new session / projects / traits) and selection-scoped `c`/`e`/`y`/`d` (complete/edit/duplicate/delete the highlighted row, resolved at action time via `dashAction`, no-op if nothing selected). To support acting on a non-open session, `completeSession`/`deleteSession`/`showEditSessionModal`/`openDuplicateWizard` now take an optional session id (defaulting to `currentSession`), captured at entry; after a complete/delete they call `closeChat()` when the target is the open chat else `loadDashboard()`, and `showEditSessionModal` renders its loading modal *before* the `loadTraitsCache` await (closing a TOCTOU gap) and only rewrites `#chat-title` when editing the open session. `closeWizard()` resets `cmdPaletteOpen` so a background-click dismissal can't strand the flag. Letter shortcuts use a text-field guard (`input`/`textarea`/`select`/contentEditable); the `button`/`a` guard is kept only for `Enter` so toolbar buttons retain native activation. The whole handler early-returns on `isComposing` and treats `repeat` as a guard. Each dashboard row also renders a `.session-agent` badge (`agent-copilot` orange / `agent-claude` violet) from the dashboard `Agent` column (`row[8]`). **Git diff navigation (v1.18.0):** the diff/commit review modal (`#diff-review-content`) has its own keyboard handler (`handleDiffModalKey`, called from the modal-overlay branch after the Escape special-case) that moves a line cursor (`diffReview.cursor`, a sequence index into `diffReview.lines`): `j`/`k`/arrows ±1, `PageDown`/`PageUp` ±a full page, `Ctrl+D`/`Ctrl+U` ±a half page, and `r` opens the inline comment editor on the cursor line (commentable only). Page size is estimated from the cursor line's `offsetHeight` vs the pane `clientHeight` (`diffPageLines`). `applyDiffCursor` toggles a `.diff-line.cursor` highlight (the Nth `.diff-line` element maps to line sequence N) and `scrollIntoView({block:'nearest'})`; the cursor is seeded on the first commentable line in `renderDiffView`. Hovering a diff line with the mouse moves the cursor to it (no scroll), so keyboard navigation resumes from the pointer. The handler bails when focus is in the inline comment editor's `textarea`/`input` so typing isn't hijacked. **Management-list navigation (v1.19.0):** the Moneypennies and Traits views (both rendering `.mgmt-row` rows, only one visible at a time — resolved by `activeMgmtList()`) and the create/duplicate wizard's list steps gained keyboard control. A shared `mgmtCursor` index drives `applyMgmtCursor`/`mgmtMove` (clamped, `scrollIntoView`, `.mgmt-row.selected` highlight re-applied at the end of `loadMoneypennies`/`loadTraitsList` so it survives the action-triggered reloads; reset to 0 in the view-show functions). `mgmtAction(key)` runs the per-view shortcut on the selected row, mirroring the hem TUI: moneypennies `Enter`=ping / `e`=toggle enabled / `s`=set default / `d`=delete / `n`=add; traits `Enter`/`e`=edit / `d`=delete / `n`=new; `Escape` returns to the dashboard (`hideMoneypenniesView`/`hideTraitsView`). The mgmt branch sits between the chat and dashboard branches in the keydown handler, guards against text-field focus, and lets `Enter` activate a focused button natively (so a just-clicked row button still works). Inside a modal, `handleWizardListKey` (called from the modal-overlay branch after `handleDiffModalKey`) navigates the wizard's `.dir-entry[data-mp]` moneypenny picker (`j`/`k` move + set `wizardState.selectedMP`, `Enter` → `showWizardStep2`) and `.dir-entry[data-path]` path browser (`j`/`k` move, `Enter` clicks the highlighted entry to descend), reusing the existing `.dir-entry.selected` style.

39. **Review comment formatting (v1.14.0)**: `formatReviewComment` (`hem/pkg/ui/diff.go`, shared by the git-diff review and the Hem file viewer, and mirrored in `qew/pkg/web/static/app.js`) renders each comment in a Markdown-native layout instead of the previous flat `- Filename/- Line number/- Code/- Comment` bullet list: a `## Comment N` heading, a single `` Filename: `path`, line: N `` line (`` `path` (file header) `` for header lines with no line number, or `Line: N` when the file is unknown), the referenced source line in an unconditional fenced code block, then the user's comment as a Markdown blockquote via the new `blockquote` helper (each line prefixed with `> `, blank lines collapsed to a bare `>`). This was deferred until Copilot input was delivered over stdin (item 3 / SPEC "copilot prompt on stdin"), because the earlier inline-`-p` path truncated multi-line prompts at the first newline on Windows and made multi-line blockquoted comments unsafe to emit. The Go and JS implementations stay byte-identical so TUI and Qew reviews are indistinguishable to the agent.

40. **Last-response resolution accepts `agent_text`**: Every hem path that extracts a session's "last response" by scanning conversation turns from the end — `pollUntilIdle` (the sync reply after `create`/`continue`), the `response`/`last session` command, and the subagent-completion callback that queues `<response>…</response>` to the parent — now matches `assistant` **or** `agent_text` via the shared `isAgentResponseRole` helper (`hem/pkg/commands/commands.go`). When an agent ends its turn on a tool call (common when it delegates a review to another agent via a shelled-out CLI), moneypenny intentionally stores **no** final `assistant` turn (`handler.go` skips empty replies; the trailing narration lives as an `agent_text` train-of-thought turn). Scanning for `assistant` alone therefore skipped the agent's real last message and surfaced a **stale earlier `assistant` turn** — e.g. the message that contained the review comments — instead of what the agent actually said last. Accepting `agent_text` returns the genuine trailing narration. The "is the agent done?" check at `commands.go:2435` (sets the `reviewed`/ready flag only when the last turn is `assistant`) is deliberately left unchanged.

41. **Qew sliding session auth (v1.16.0)**: Qew login cookies now survive restarts and expire on inactivity instead of a fixed 7-day window. The HMAC signing key is no longer a per-process random value (which silently invalidated every cookie on restart — the cause of "logged out on every container reboot"); it is `sha256(seed ‖ password)` where `seed` is a persistent 32-byte random value loaded from `~/.config/james/qew/qew_secret` (created on first run with `O_EXCL`, mode `0600`, length-validated; `loadOrCreateSecret` in `qew/cmd/qew/main.go`, written to the same dir as the SSH key, which already persists across reboots). Folding the password into the key means changing `--password` still revokes existing sessions. The seed is only loaded/created when a password is set; `NewServer` takes it as a new `secretSeed []byte` parameter. The token payload is two 8-byte big-endian timestamps — `created` and `lastActive` — HMAC-signed together (16-byte payload + `.` + hex sig). `validToken` returns the parsed timestamps and rejects a token if the signature fails, if either timestamp is more than `clockSkewTolerance` (60s) in the future (clock-rollback guard), if `now-lastActive ≥ sessionInactivityTimeout` (2h sliding window), or if `now-created ≥ sessionAbsoluteTimeout` (30d hard cap, so a renewing stolen cookie can't live forever). `requireAuth` (which wraps `/`, static assets and `/api`) parses the cookie, redirects to `/login` if invalid, and otherwise — when `lastActive` is older than `tokenRefreshInterval` (10m) — re-issues the cookie with a fresh `lastActive` (preserving `created`) **before** calling the wrapped handler so the `Set-Cookie` isn't lost to an early write. The 10-minute floor avoids a `Set-Cookie` on every few-second poll, so the effective idle logout lands between 1h50m and 2h after last activity; an open tab's polling keeps the session alive indefinitely (within the 30d cap). The cookie `MaxAge` mirrors the 2h window. `sessionCookie(value)` centralizes cookie construction for both login and refresh. Long-lived WebSockets are handled too: `handleWSUpgrade` computes the session deadline (`min(lastActive+inactivity, created+absolute)`) from the upgrade request and `handleWS` arms a `time.AfterFunc` that closes the socket at that deadline, so a still-open `/ws` connection cannot outlive the session (the shipped SPA polls `/api` rather than using `/ws`, but this closes the hole for any client). `isAuthenticated` (used by `requireAuthWS`) is unchanged in contract (bool) but now delegates to the tuple-returning `parseCookie`.

42. **Train-of-thought toggle, system-turn de-emphasis, and standard modal contract (v1.20.0)**: Three chat-rendering/interaction refinements, all client-side (Qew `app.js`/`index.html` + hem `chat.go`/`ui.go`). (1) **Train-of-thought toggle:** persisted `thinking`/`agent_text` turns are hidden by default so the transcript reads as a clean Q&A; live activity for the in-progress turn still streams while the agent works (that path is independent of the persisted turns). Qew gates rendering on a `showThoughts` flag (persisted in `localStorage` as `qewShowThoughts`), toggled by a header button (💤/💭, `syncThoughtsToggle` keeps its glyph/title in sync) or the command-palette action `t` (`toggleThoughts` flips the flag, re-renders via `lastChatHTML=''`). The hem TUI mirrors this with a `showThoughts bool` on `chatModel` (default false), command-mode key `T`, and a `T show/hide thoughts` entry in the command-mode status legend; the render loop `continue`s past `thinking`/`agent_text` turns when the flag is off. (2) **System-turn de-emphasis:** Qew renders `system` role turns (agent-process errors, fired-schedule notices) as a compact muted `.msg.system-note` (small gray italic, `⚙` prefix, no role bubble) instead of a normal assistant-styled bubble, so a trailing error turn no longer reads like the final answer (the hem TUI already rendered system turns muted/italic). (3) **Standard modal contract:** symmetric to the existing `escapeCloseModal` (Esc → dismiss), `submitModalCTA` lets `Cmd`/`Ctrl`+`Enter` click a modal's primary call-to-action — the single visible, enabled, non-muted `button.btn` in the modal's `:scope > .modal-actions`. It deliberately no-ops when the CTA is ambiguous (0 or >1 primary buttons, e.g. the git diff view's Commit / Commit&Push / Send-comments row) so it can never fire the wrong action. The modal-overlay keydown branch handles `Cmd`/`Ctrl`+`Enter` after the Escape special-case but **defers** to the inline diff comment editor (which keeps its own `Cmd`/`Ctrl`+`Enter` → save) when focus is inside `.diff-comment-editor`.

43. **Temporary per-conversation model/effort override + Qew memory (v1.21.0)**: A chat-scoped override of the agent's model and effort ("complexity") that never mutates the stored session defaults — it applies only to prompts sent from the current chat view and resets when you leave. **Protocol/store (moneypenny):** `ContinueSessionData` gained optional `model`/`effort` (`omitempty`); `continue_session` resolves the effective values as *override-if-non-empty else session default* and passes them to `runAgent`. For prompts sent while the session is busy (queued), the override must survive the wait, so `prompt_queue` gained `model`/`effort` columns (schema + `ALTER TABLE` migrations) and `QueuePrompt(sessionID, prompt, model, effort)` / `DrainQueue() []QueuedPrompt` carry them. Because queued prompts may have *different* overrides, the drain loop (`handler.go`) no longer joins the whole queue blindly: `DrainQueueGroup` (a single transaction) removes and returns only the **leading contiguous run of queued prompts sharing the same override**, leaving the remainder in place; the recursive end-of-run drain then handles the next group. Draining one group per call without ever re-inserting prompts preserves queue order (a later-arriving prompt can't jump ahead) and avoids the drop/reorder risk of a delete-all-then-requeue scheme. Each call strictly shrinks the queue, so it terminates. The scheduler enqueues with empty overrides (session default). **Hem CLI:** `continue session` gained `--model`/`--effort` flags (parsed via `parseFlagsFromArgs` so they may appear after the session id), injected into the `cmdData` sent to both `continue_session` and `queue_prompt`. **Hem TUI:** on chat open, `loadOverrideConfig` fetches the session's agent + default model/effort (`show session`) and the available model list (`list-models`, cached in hem SQLite); `esc-o` opens a model picker and `esc-f` an effort picker (overlay lists with a first `Default (…)` row whose value is empty), with the chosen override shown in a `🧠 model · ⚙ effort` header label (highlighted when an override is active). Overrides live on the per-open `chatModel` and reset automatically because `newChatModel` is constructed fresh on every chat open. The TUI chat command-mode **files** binding moved `f`→`b` ("browse") to free `f` for effort. **Qew:** two header `<select>`s (model + effort, first option `Default (…)`); module-level `overrideModel`/`overrideEffort` keyed to the open session, populated from `show session` + `loadModels`, reset in `openChat`/`closeChat`; command-palette actions `o` (focus model select) / `f` (focus effort select) mirror `esc-o`/`esc-f`, and a `change` handler stores the value then refocuses the input. `sendMessage` forwards `--model`/`--effort` when set. **Qew memory (parity with TUI `memory.go`):** an editable standard modal (textarea + Save CTA / Cancel) backed by `show memory` / `update memory`, opened from the chat Actions menu, the command palette `m`, or `esc-m`; `(empty)` is treated as blank. Plus a minor fix: `renderWizardModal` auto-focuses the first text input/textarea/select via `requestAnimationFrame` so opening any modal (e.g. creating a trait) lands the cursor in the first field.

44. **Hierarchical, searchable session memory**: The v1.23.0 operator interfaces remain: `show/list/search/update/delete memory` return `MemoryResult` with display text plus structured outline/nodes/node/children/results. `UpdateMemory` retains manual argument parsing so a Markdown body beginning with `-` stays verbatim. TUI and Qew reuse their browse/edit/search models and locked existing-node Path field. Since v1.78.0 these handlers use the same per-session SQLite package as gadgets; the old main-database tree and flat blob are temporary importer inputs only. Current limits, root injection, and revisions are defined in [Authoritative session memory](#authoritative-session-memory-v1780), not by the retired storage implementations.

45. **Custom session compaction**: James drives an explicit distill/summarize/substitute pipeline while retaining the stable James session ID. The underlying `agent_session_id` changes on substitution; gadget credentials and process tracking remain bound to the James session. Moneypenny defaults omitted `compaction_mode` to `agent` on creation; `custom` is opt-in via CLI/TUI/Qew. Existing sessions keep their persisted mode. Each session also persists a validated absolute `compaction_threshold_tokens`
value (10,000–900,000; default 150,000, or 800,000 for explicit
`long_context`); `shouldCompact` uses it only in Custom mode at the start of a
continuation or queue drain, not at turn end. Agent mode retains the value but
ignores it. Manual `compact session` (TUI/Qew `K`) requires idle state. **Pipeline:** run a prompt-disciplined bootstrap with the handoff summary, resolve its provider-generated session id when needed, publish the id/context baseline and collapsed compaction marker in one SQLite transaction, then run the pending prompt only for automatic compaction. Manual compaction stops after the commit; an automatic prompt is never classified by its text, so `Await next instructions.` remains a valid prompt. If Memory is disabled, the first phase only summarizes and requests no memory access. The fresh session is never told that memory necessarily contains the entire history. Narration and the canonical summary remain available as train-of-thought turns, while the `compaction` role renders as a collapsed marker.

46. **Memory distillation (`distillate session`)**: This standalone maintenance operation leaves the live agent session and transcript untouched. The handler requires idle state and the Memory capability, rejecting disabled memory before entering working state, then returns asynchronously with "distilling" status. `runDistillation` loads the transcript through `cleanTranscript`, prepares the same gadgets/root-memory instructions as normal runs, and calls `runner.Run` with a throwaway underlying session ID and `NoPersistTurns`. It does not persist that new ID, narration, final result, or context accounting; live activity still streams. The agent reads and maintains authoritative SQLite memory through `gadgets memory`, without Hem/MI6 connectivity. CLI `hem distillate session`, TUI command-mode `D`, and Qew palette/Actions retain their existing flow.

47. **Scheduled invocations as train-of-thought (v1.27.0)**: A fired schedule's prompt was previously stored as a `user` conversation turn, so it rendered as a message the user typed. It is now stored under a dedicated **`scheduled`** role that renders in the train-of-thought style (⏰, gray/italic, hidden unless the show-thoughts toggle is on) in both the TUI (`chat.go`) and Qew (`app.js`) — the same gated block as `thinking`/`agent_text`. The always-visible `system` "[Scheduled task triggered at …]" marker turn is retained as the at-a-glance indicator. To classify correctly across the busy/queued path, `prompt_queue` gained a `source` column (migrated; `''` = user-typed, `'scheduled'` = scheduler-fired); `QueuePrompt` takes a `source` arg and `DrainQueueGroup`/`DrainQueue` carry it on `QueuedPrompt.Source`, so when the queue drains the scheduler-fired prompt is written as a `scheduled` turn while user-typed prompts stay `user`. The shared `cleanTranscript` helper treats `scheduled` as a USER turn so the instruction is preserved verbatim in compaction/distillation transcripts, and `estimateContextTokens` counts it like any other turn (it is real context).

48. **Retired file-based memory (v1.28.0 → v1.78.0)**: Direct README editing, memory-directory grants, provider/yolo memory gating, and startup/lazy SQLite→file exports are removed. The current design keeps memory local without needing an agent-side Hem connection: a scoped gadgets endpoint owns access to a separate session SQLite database. Legacy README files are preserved inactive unmanaged backups, not an alternate write surface. The established browser/editor and `copy_memory_from` flow are retained on the shared SQLite APIs.

49. **Qew changed-files diff view + reviewed markers (v1.31.0)**: The Qew git-diff modal gained a per-file view and ephemeral reviewed marks, mirroring the hem TUI's files tab (`hem/pkg/ui/diff.go`) — entirely client-side in `qew/pkg/web/static/app.js`, no protocol/moneypenny changes (moneypenny still serves only the whole unified diff via `git_diff`; the file split is computed in JS, exactly as the TUI does). The shared `diffReview` state gained `view` (`'diff'`|`'files'`), `selectedFile`, `fileList`, `fileCursor`, `reviewed` (`path→bool`, in-memory only, reset every open — matching the TUI's view-scoped map, **not persisted**), and `visibleSeqs`. `buildFileList()` is a JS port of the TUI's `buildFileList` (one entry per file in order of appearance with `+added`/`-removed` counts; zero-change entries flagged `binary`); `totalChangedLines()` and a 400-line `FILES_AUTO_THRESHOLD` constant mirror `filesAutoThreshold`, so a multi-file working-tree diff whose total changed lines exceed 400 opens on the files list. `renderDiffView()` is now a dispatcher: `renderFilesView()` (the `#diff-files-list` changed-files list) when `mode==='diff' && view==='files'`, else `renderFileDiffView()` (the existing inline-comment diff UI, optionally filtered to `selectedFile`). The key change that keeps inline comments correct under filtering: `renderDiffReview()` records `visibleSeqs` (the global line index of each rendered `.diff-line`) and keeps comment slots keyed by **global** seq, so `moveDiffCursor`/`openCommentEditorAtCursor` map the DOM-position cursor back through `visibleSeqs`, comments survive switching between whole-tree and per-file views, and a single **Send comments** still submits every comment across all files (`buildReviewPrompt` is unchanged). Navigation: in the files list `handleFilesListKey` does `j`/`k`/`↓`/`↑` (auto-repeat allowed via the same `isNav` gate as the other Qew lists), `Enter`/click → `openSelectedFile` (sets `selectedFile`, view→`diff`), `Space` → `toggleReviewedFile` (re-renders the list, green `✔`), `Tab`/**View all** → `showAllDiff`; in the whole-tree diff `f`/`Tab` → `showFilesView` (only when `fileList` is non-empty); a single-file diff shows a **Back** button (→ files list) instead of **Close**. `handleDiffModalKey` gates files-mode on the actual presence of `#diff-files-list` in the DOM (so a leftover `diffReview` from a closed modal can't hijack keys in an unrelated modal). The feature is **working-tree-diff only**; the commit-review modal (`mode==='commit'`) keeps its single read-through layout (`showCommit` resets via the shared `emptyDiffReview()` factory and forces `mode='commit'`). `escapeCloseModal`'s Close/Cancel/Back/OK precedence makes Escape do the right thing per view (files list → Close, single-file → Back to files).

50. **Git amend (no-edit) (v1.32.0)**: A one-click "stage everything and amend the last commit, keeping its message" action. The moneypenny `git_commit` handler and `GitCommitData` gained a `no_edit` flag: validation now requires a `message` only when it is *not* a no-edit amend, and the command builds `git commit --amend --no-edit` (reuse prior message) for `amend && no_edit`, `git commit --amend -m` for a message-changing amend, else `git commit -m` — always after `git add -A`. Hem's `commit session` gained a `--no-edit` flag that **implies `--amend`** and drops the `-m`-required check for that case, forwarding `no_edit` in the `git_commit` data. Qew surfaces it as an **Amend (no edit)** item in the chat Actions menu and an **Amend** button in the working-tree git-diff modal action rows (both call `gitAmend()`, which confirms, then `apiCall('commit','session',[sid,'--amend','--no-edit'])` and shows the result via `showGitResult`). It is intentionally offered for the working-tree diff only — not the commit-review modal (`mode==='commit'`) — and the Amend button uses `btn-muted` so it doesn't add a second primary CTA (the diff view already has Commit/Commit&Push, keeping `submitModalCTA` deliberately ambiguous/no-op).

51. **Stale working-session recovery on startup (v1.32.1)**: Fixes a bug where a scheduled task never runs if the moneypenny was offline at its scheduled time. Root cause: agent processes are tracked in an in-memory map (`agent.procs`) that does not survive a restart, but there was no startup reconciliation, so a session left `working` when the daemon stopped (killed/crashed mid-run) stayed `working` forever. The scheduler dispatches a due prompt directly only when the session is `idle`; otherwise it *queues* it, and queued prompts drain only at the end of a `runAgent` (`DrainQueueGroup`). With no agent ever running for a stale-`working` session, the queued scheduled prompt was orphaned — "never runs." Fix: `store.ResetWorkingSessions()` (`UPDATE sessions SET status='idle' WHERE status='working'`, returns count) is called from `moneypenny/cmd/moneypenny/main.go` right before `h.StartScheduler(ctx)`, so all stale sessions are reset to idle on boot. The scheduler's existing immediate-on-startup `processDueSchedules()` then dispatches overdue one-shots directly. This also resolves the broader "session permanently stuck busy after a crash" problem. No protocol or schema change.

52. **Review comment formatting v2 (v1.32.2)**: Reworks the review-comment prompt layout (item 39) for readability. Comments are now grouped under a `## <path>` heading emitted once per file (instead of repeating `` Filename: `path` `` in every record), each comment is a `### Comment N - line N` heading (`- file header` when there is no line number), the referenced source line stays in a fenced code block, and the comment body is rendered as **plain prose** instead of a Markdown blockquote — the `blockquote` helper is removed. `formatReviewComment` drops its `file` parameter (the caller now owns the file heading) and the file grouping/sorting moves into `buildReviewPrompt` (git-diff review) and `buildFileReviewPrompt` (Hem file viewer). The Qew port (`qew/pkg/web/static/app.js`) mirrors the change byte-for-byte so TUI and Qew review prompts stay identical.

53. **Qew blockquote rendering + race-free optimistic reconciliation (v1.32.3)**: Two Qew chat fixes. (a) **Blockquotes:** `formatContent` (`qew/pkg/web/static/app.js`) gained a blockquote rule so user-typed `>`-quoted lines render as `<blockquote>` (CSS in `index.html`) instead of literal `&gt;` text. Because content is HTML-escaped first, the rule groups consecutive `&gt;`-prefixed lines, splits paragraphs on bare-`&gt;` blank lines, strips the marker, and wraps each paragraph in `<p>`; it runs after headings but before inline formatting so bold/italic/code inside a quote still apply. An inline `>` mid-line is left untouched (only line-start markers quote). (b) **Duplicate `[Queued]` fix:** optimistic queued messages were reconciled against only the fixed recent-poll window (`recentServerTurns`, now removed). When a prompt was queued behind a busy agent and only materialized as a real `user` turn several turns later (the drain immediately runs the agent, adding turns), that turn had already scrolled out of the recent window, so the optimistic echo was never removed and the message rendered twice (once real, once `[Queued]`). Before authoritative queue snapshots, each optimistic message recorded `since = chatTotal` at push time and is reconciled against server turns that arrived **after** that anchor (the last `chatTotal - since` turns of `chatConversation`), with consumed turn indices tracked so two identical optimistic messages don't both match one turn. This matches a late-materializing turn regardless of how many turns followed it, while still never dropping a freshly-queued repeat of older text (older turns precede the anchor). Both `sendMessage` and `submitReview` set the anchor. Qew no longer uses optimistic queue matching (see item 16).

54. **Numbered code-review marks (v1.33.0)**: Quick in-review navigation marks (1-9) in both the hem TUI git diff and the Qew git-diff review modal — in-memory only, never persisted. `Shift+N` sets mark N at the current position; `N` jumps back to it; the mark renders as a digit badge in the left gutter/margin. **Hem (`hem/pkg/ui/diff.go`):** `diffModel` gained `marks map[int]int` (mark→`scroll` vline offset) and `marksKey string` (the `selectedFile` the marks belong to, so switching between the whole-diff and a single-file view — which rebuilds the wrapped line set — discards stale marks automatically; marks also reset on `diffLoadedMsg`). In the diff-like key path, `shiftDigitMark` maps bubbletea's shifted-digit strings (`!@#$%^&*(`) to 1-9 for setting, and a plain `1`-`9` jumps (clamped). The gutter widened from 7 to 8 columns (5 line-number + 1 comment marker + **1 mark slot** + 1 space) so the mark digit (`markStyle`, blue bold) shows alongside the comment `*`; a reverse map (`vline index → mark number`) is built per render. **Qew (`qew/pkg/web/static/app.js` + `index.html`):** `diffReview.marks` maps mark→**global line seq** (so marks survive file-filter switches and are simply drawn only when their line is visible). `handleDiffModalKey` matches `e.code` `Digit1`-`Digit9` (layout-independent) — with Shift it calls `setMark` (records `visibleSeqs[cursor]`), without modifiers `jumpMark` (finds the seq in `visibleSeqs`, moves the cursor, scrolls into view). `applyMarkBadges()` clears and re-draws `.diff-mark` badges from the marks map after each render and after set/jump; `.diff-line` gained a `padding-left` gutter with the badge absolutely positioned in it. Both implementations deliberately differ only in mark-key scoping (hem resets on file-view change due to vline-index storage; Qew keeps them via seq keys) — behaviour is otherwise identical.

55. **Scoped (reviewed-files-only) commit & amend (v1.34.0)**: In both the hem TUI git-diff files tab and the Qew git-diff changed-files view, files can be toggled **reviewed** (ephemeral green `✔`). Previously Commit/Commit & Push/Amend always ran `git add -A` and committed the whole working tree. Now, when one or more files are marked reviewed, the commit is restricted to exactly those files. The `git_commit` protocol method (`moneypenny/pkg/envelope/data.go` `GitCommitData`) gained `Files []string`; the handler (`gitCommit`) stages with `git add -- <files>` (instead of `git add -A`) and appends a `-- <files>` pathspec to the commit/amend so it is a *partial commit* of just those paths (unrelated already-staged changes are excluded). The hem `commit session` command (`commands.go` `CommitSession`) gained a repeatable `--file` flag (reusing the existing `stringListFlag`), forwarded as `files` in the envelope. The hem TUI client `commitSession`/`amendSession` (`client.go`) take a `files []string` and emit `--file` per path; `doCommit` (`diff.go`) collects `m.reviewed ∩ m.fileList` (so stale marks for files no longer in the diff are dropped). Qew (`app.js`) adds a `reviewedFileArgs()` helper (intersecting `diffReview.reviewed` with `diffReview.fileList`) used by `submitCommit` and `gitAmend`; the Amend confirm dialog states whether it will stage "the N reviewed file(s)" or "all changes". With nothing marked, behaviour is unchanged (`git add -A`). Marks are in-memory only, so the scoping is a per-session, per-review-session convenience and is never persisted.

56. **Keyboard scroll/nav mode in conversation (v1.35.0)**: `j`/`k` (and `↓`/`↑`) now scroll the transcript while the message input is unfocused, in both surfaces. **Hem (`chat.go`):** the chat already has a `commandMode` (entered by the first `Esc`, which unfocuses the input) that previously only bound `enter`/`pgup`/`pgdown`/`ctrl+u`/`ctrl+d`; added `up`/`k` and `down`/`j` cases (3-line step vs the 10-line page step) routed through the same `m.scroll` offset (incl. older-history load when scrolling past the top). `j`/`k` reach this handler because ui.go's command-mode switch leaves them to its `default` (which falls through to `m.chat.Update`). The command-mode status hint now shows `j/k scroll`. **Qew (`app.js`):** the conversation's `Esc` opens a command-palette modal (the equivalent unfocused mode). Pressing `j`/`k`/arrows in the palette now calls `enterChatNavMode()` (sets `chatNavMode`, closes the palette via `closeWizard`, blurs `#chat-input`) and scrolls by `chatScrollLine` (~80px). A dedicated `chatNavMode` branch in the global keydown handler keeps `j`/`k`/arrows scrolling and exits on `Esc` (`exitChatNavMode(true)` refocuses the input); a `focus` listener on the input also clears `chatNavMode` so clicking back in is clean. The flag is reset on session open and whenever the palette (re)opens. A muted `j/k scroll transcript` hint was added to the palette footer. The mode is in-memory/UI-only; no protocol change.

57. **Scoped commit/amend includes the open single file (v1.35.1)**: the v1.34.0 scoped-commit feature only passed files explicitly marked **reviewed** (`Space`) as `--file` pathspecs. But the **Amend**/**Commit** buttons also appear in the *single-file diff view* (opened by `Enter` on a file, or auto-opened from the file list), where nothing is marked reviewed — so amending there fell back to `git add -A` and committed everything. Both surfaces now scope the commit to the **union** of the reviewed set and the currently-open single file: **Hem (`diff.go doCommit`)** adds `m.selectedFile` (deduped) to the reviewed paths; **Qew (`app.js`)** renamed `reviewedFileArgs()` → `commitFileArgs()`, which adds `diffReview.selectedFile` when in single-file (`mode === 'diff'`) view. The whole-tree-with-nothing-marked case still stages all changes. The Qew Amend confirm dialog now says "the N selected file(s)".

58. **Qew session title GUID fallback fix (v1.35.2)**: opening a chat in Qew without a name argument — via a deep-link/hash route (page reload, browser back/forward, or pasted `#/session/<id>` URL) or the parent-session stack (`openChat(parent, '', mp)`) — set the title to the truncated session GUID (`sessionId.substring(0, 12)`) because the name wasn't known client-side. Two fixes in `app.js`: (1) `openChat` now falls back to `sessionNameFromCache(sessionId)` (a lookup in the most recent dashboard payload `lastDashboardData.rows`, name = `row[1]`) before the GUID, so a cached name shows immediately with no flash; (2) `loadChat` backfills `currentSessionName` and the `chat-title` from `showResp.data.name` (the `get_session`/`ShowSession` `name` field) when the current title is still the GUID fallback, covering sessions not present in the dashboard cache. Genuinely-unnamed sessions keep the GUID. UI-only; no protocol change.

59. **Qew scheduled-tasks modal (v1.36.0)**: Qew gained a scheduled-tasks manager for the open conversation, mirroring the hem TUI's schedule picker (`chat.go`). Pressing `h` in the chat command palette (or **Actions → Scheduled Tasks**) opens `openSchedulesModal()` (`app.js`): it lists pending schedules (friendly local time via `formatScheduleTime`, a `↻ <cron>` badge for recurring ones, and the prompt), each with a **Delete** button (`cancel schedule <id> --session-id <sid>`), plus a **New task** form (a `datetime-local` seeded an hour ahead by `defaultScheduleLocal`, an optional cron field, and a prompt textarea) that calls `schedule session <sid> --at <ISO> [--cron <expr>] --prompt <text>` (the local time is converted to RFC3339 UTC via `toISOString`). Backed entirely by existing commands; the only backend change is that hem's `ListSchedules` now appends a **Cron** column to its table (and `ScheduleInfoResult` carries `cron_expr`) so recurring tasks are visible — safe for the TUI client, which only reads columns 0–3. Also fixed a latent Qew bug: the inline pending-schedule indicator mapped the `list schedule` table columns wrong (`r[1]` as session id, `r[4]` as status), so `status` was always `undefined` and the indicator never rendered; it now reads `[id, status, scheduledAt, prompt, cron]` correctly and formats the time. UI + one additive table column; no protocol change.

60. **"Add folder" in path browsers (v1.37.0)**: the create/duplicate wizard's path-selection step (hem TUI and Qew) gained the ability to create a new directory in place, plumbed down a new `create_directory` moneypenny method that parallels `list_directory`. **Moneypenny** (`handler.go createDirectory`, envelope `CreateDirectoryData{Path,Name}`/`CreateDirectoryResponse{Path}`): expands `~`/`~/`, joins `Name` onto `Path` (or treats `Path` as the target when `Name` is empty), rejects folder names containing `/`, `\`, `..`, or `.` to block traversal, `os.MkdirAll(target, 0o755)`, and returns the resolved absolute path. **Hem CLI** (`commands.go`): a hyphenated `create-directory` verb (routed in the early `if verb ==` block, like `list-directory`) → `CreateDirectory(noun,args)` with `-m`/`--path`/`--name`, returning `CreateDirectoryResult{Path}`. **Hem TUI** (`wizard.go`, `ui.go`, `client.go`): the path step renders a `+ Add folder` entry after the directories; selecting it enters an inline folder-name input mode (`creatingFolder`/`folderName`/`folderErr` state, rune/backspace/enter/esc handling that mirrors chat.go's schedule input — `updateWizard` routes Esc to the wizard model while creating instead of stepping back); on confirm `client.createDirectory` runs and the wizard navigates into the new folder and reloads. **Qew** (`app.js renderPathBrowser`): an `➕ Add folder` row at the bottom of `#wizard-dirs` `prompt()`s for a name, calls `create-directory`, then re-renders into the created path. Same dead-path/`~` semantics as the existing browser; additive protocol method, no breaking change.



61. **Copilot context-window tier (1M) + dead model-parser fix (v1.38.0)**: copilot exposes a context-window **tier** via the `--context <tier>` flag (`default` / `long_context`); `long_context` raises `max_context_window_tokens` to 1,000,000 for the *same* model id (the `-1m` model ids copilot lists are rejected as `--model` values, so this is not a model selection). The setting is plumbed end-to-end mirroring the existing `effort` override exactly (see decision #43). **Moneypenny**: `RunParams.ContextTier`; both copilot arg builders (`buildCopilotOneShotArgs`, `buildCopilotArgs`) append `--context <tier>` when non-empty (Claude builders untouched, ignore it). `sessions.context_tier` and `prompt_queue.context_tier` columns (schema + `ALTER TABLE` migrations); threaded through `Session`/`QueuedPrompt`, INSERT/SELECT/scan, `UpdateSessionFields`, `QueuePrompt`, both drain funcs, and the queue **group key** (`model, effort, context_tier`) so per-prompt overrides survive queueing. Envelope: `context_tier` on `CreateSessionData`/`ContinueSessionData`/`UpdateSessionData`(ptr)/`SessionDetail`. Per-prompt resolution: `effTier := sess.ContextTier; if data.ContextTier != "" { effTier = data.ContextTier }`. **Hem CLI**: `--context` on create/continue/copy/subsession, `--context none|default` clears on update, `SessionShowResult.ContextTier`, show-session table row. **Hem TUI**: create wizard (`wizard.go`) + edit form (`edit.go`) Context field (copilot-only options via `contextTierOptions()`, collapses to `[""]` for other agents via `applyContextTierOptions`), and a chat per-conversation override picker on command-mode `w` (`esc-w`) with a `🪟` header indicator (`chat.go`, `client.go`, `ui.go`). **Qew**: Context `<select>` in create/edit dialogs (copilot-only, repopulated on agent change in `syncWizardAgentDeps`), a header override dropdown + `esc-w` command-palette picker (`showOverridePicker('context')`), friendly labels (`default` / `1M (long context)`) with internal values (`long_context`), threaded into `continue`/`create`/`copy` API calls. **Parser fix**: `copilotModels()` was rewritten because copilot ≥1.0.69 no longer emits the `Listed models:` debug-log line (nor any structured catalog in the debug log). Stdout is now the robust primary source, validated by a new `copilotModelIDRe = ^[a-z][a-z0-9.]*-[a-z0-9.-]+$` (all real ids contain a hyphen, so prose/footer lines are dropped); the log parse is retained only as a best-effort source of display names. Additive schema/protocol; no breaking change.

62. **Local-time display (server sends raw UTC) (v1.38.1)**: timestamps in table results (dashboard, session list, subsessions) and chat turns were showing UTC on hosts whose server process runs in UTC. Root cause: hem's server pre-localized timestamps with `.Local()` (= the *server* process timezone) and stripped the zone to `"Jan 02 15:04"`, so browser/TUI clients could not re-localize. Fix moves localization to each **display** layer and sends **raw UTC RFC3339** (`...Z`) over the wire. **Hem server** (`commands.go`): the old `formatTimestamp` (which called `.Local()`) is replaced by `timestampForClient`, which normalizes any input to `2006-01-02T15:04:05Z`; used for the `Created`/`Last Active(ivity)` columns in the session-list and dashboard tables and the subsession rows (`sub.CreatedAt.UTC().Format(...)`). **Hem CLI** (`main.go`): the generic `TableResult` printer now runs `localizeTableTimestamps`, which localizes columns whose header is `Created`/`Last Active`/`Last Activity` back to `"Jan 02 15:04"` in the CLI host's timezone. **Hem TUI**: `relativeTime` (`dashboard.go`) already parses ISO correctly — `time.Since` is timezone-independent and the absolute fallback uses `.Local()` — so it now shows correct local relative times without change; the yearless `"Jan 02 15:04"` branch remains only as a legacy fallback. `chat.go`'s `localTime()` was already correct. **Qew** (`app.js`): `relativeTime` already localizes ISO input via `new Date(iso)`; a new `formatTurnTime(iso)` helper renders chat turn timestamps as local wall-clock time (`toLocaleTimeString`), replacing the previous raw-UTC display at the message role line. Schedule timestamps were already localized on both clients and are unchanged. No protocol/schema change — purely a display-layer fix.

63. **Copy-session summarizes with the _target_ agent (v1.45.0)**: `hem copy session` bootstraps the new session from a summary of the source's transcript, generated by a one-shot agent. Previously `CompactSession` (`moneypenny/pkg/handler/handler.go`) always ran that one-shot with the **source** session's agent (`sess.Agent`), so duplicating a Claude session to Copilot still invoked Claude first — and aborted the whole copy when the source agent was broken/unauthenticated (the failure surfaced as the opaque `agent oneshot failed: exit status 1 (stderr: )` because Claude prints its API error to stdout, which the success-path discards). Since the summary is pure text-processing of the stored transcript, it should use the agent the caller is copying *to*. **Moneypenny**: `envelope.SummarizeSessionData` gained optional overrides `agent`/`model`/`effort`/`context_tier`/`yolo` (`yolo` is a `*bool` to distinguish absent from explicit false). `CompactSession(ctx, sessionID, *summarizeOverrides)` now resolves effective agent params from the source session and then applies overrides — with the rule that a non-empty `Agent` override also forces `model`/`effort`/`context_tier` to come *only* from the overrides (not carried from the source, since they belong to a different model namespace); the copilot "prepend system prompt into the user prompt" branch keys off the *effective* agent. `summarizeSession` builds `*summarizeOverrides` from the envelope (nil when no fields set); the agent-side recovery path passes `nil`, preserving its use of the session's own agent. **Hem** (`commands.go CopySession`): sends the resolved target `agent`/`model`/`effort`/`context_tier`/`yolo` in the `summarize_session` payload. It also fixes the long-standing inheritance gotcha: `--model`/`--effort`/`--context` are no longer inherited from the source when `--agent` explicitly changes the agent (detected via a `flagSeen` helper), so a cross-agent copy doesn't carry an invalid source model into either the summary one-shot or the created session; the new agent picks its own defaults unless the flag is given explicitly. The one-shot still executes on the **source** moneypenny (which owns the transcript), so the target agent must be installed there — a cross-agent copy to an agent absent on the source MP errors clearly rather than silently degrading. Additive protocol (old moneypennies ignore the new fields and fall back to the source agent); minor version bump.

64. **Nickname in the chat/conversation title bar (v1.46.0)**: the session nickname (v1.44.0) already displayed in the dashboard, sessions list, and Qew dashboard; this extends it to the chat title bar in both clients. **Hem TUI** (`chat.go`): `chatModel` gained a `sessionNick` field and `historyLoadedMsg` a `nick` field; `loadHistory` reads `detail.Nick` from `showSession` (loaded lazily alongside status/context, so no threading through the 9 `newChatModel` call sites was needed) and the title render prefixes `nick · Name`, matching the dashboard/sessions convention. **Qew** (`app.js`): a `currentSessionNick` global plus a `sessionNickFromCache(id)` helper (dashboard `row[9]`) and a shared `setChatTitle()` that renders the nick with the existing `.session-nick` style (bold `#60a5fa`) before the name; wired into all three title-set sites (open, show-detail backfill, edit-save). Purely a display change — no protocol/schema change.

65. **Editable session path in Qew (v1.47.0)**: changing a session's working directory was already supported end-to-end — `hem update session --path`, the moneypenny `updateSession` handler (validates the new path exists via `os.Stat`, then persists through `UpdateSessionFields` — it only repoints, never moves/creates the folder), and the hem TUI edit form's **Path** field — but Qew's edit dialog rendered the path read-only (a `📂 {path}` badge). This adds an editable **Path** `<input id="es-path">` to the Qew edit dialog (`app.js`), submitted with `--path` only when changed (same changed-only pattern as the other fields), plus a hint that it merely repoints James to the folder (move it yourself first; the moneypenny rejects a non-existent path). No backend/CLI/TUI change. The intended use is recording a folder that was actually moved on the host — James never relocates files.

66. **Channel @mention defaults to the session nick (v1.48.0)**: when binding a channel to a nicknamed session, the @mention gate now pre-fills with the session's nick so the agent only replies when addressed by its nick — matching the identity block already injected into its system prompt. It's a **default, not a forced value**: clearing the field still forwards all messages. **Hem CLI** (`commands/channels.go CreateChannel`): a new package-level `flagSeenIn(args, names...)` helper (extracted from the closure previously inline in `CopySession`) detects whether `--mention` was supplied; when absent, the gate defaults to `store.GetSession(sessionID).Nick`; an explicit `--mention ""` is respected as forward-all. **Hem TUI** (`ui/channels.go`): `channelsModel` gained a `sessionNick` field (passed from `ui.go` via `m.chat.sessionNick`); the two create-flow entry points (search-pick and by-id) seed `mentionInput` with the nick instead of empty (the edit flow keeps the channel's stored mention). **Qew** (`app.js`): `renderGatingStep` pre-fills the mention input with `currentSessionNick`; `createChannel` now **always** sends `--mention` (even empty) so a cleared prefill overrides the CLI's nick-default rather than silently re-applying it. Edit/`set channel` is unchanged and never re-applies the nick.

67. **Cron parser supports lists, ranges, and steps (v1.48.1)**: the recurring-schedule cron evaluator (`moneypenny/pkg/handler/handler.go nextCronTime`) previously parsed each field with `fmt.Sscanf(s, "%d", &val)`, which **silently truncated** any list/range/step term — `9,13,17` became `9` and `1-5` became `1`. Because `fmt.Sscanf` returns no error when it stops at a `,` or `-`, both creation-time validation and recurrence computation accepted the malformed expression, so a cron like `0 9,13,17 * * 1-5` (weekdays at 09:00/13:00/17:00) silently degraded to `0 9 * * 1` (Mondays 09:00 only). The first occurrence is unaffected because it uses the user-supplied `--at` time; the bug only surfaced on the *next* recurrence computed by `scheduleNextCron`. The `parseField` closure was replaced with a package-level `parseCronField(s, min, max)` that implements standard cron term syntax: `*`, `*/n`, `a`, `a-b`, `a-b/n`, `a/n`, and comma-separated lists of those, returning a sorted, de-duplicated set (sorting matters because the next-occurrence loop returns the first candidate `After(after)`). Day-of-week now accepts `0-7` with `7` normalized to `0` (Sunday). Invalid terms (empty, non-numeric, zero/negative step, reversed range, out-of-range) now return errors instead of being silently accepted. Covered by `pkg/handler/cron_test.go`.

68. **Edit schedule in place (v1.49.0)**: pending schedules can now be edited without losing their ID (previously the only options were cancel + recreate). **Store** (`moneypenny/pkg/store/store.go`): `UpdateSchedule(id, prompt, scheduledAt, cronExpr, replyChannelID)` runs `UPDATE schedules SET … WHERE id=? AND status='pending'`, so it preserves the row/ID/created_at and refuses non-pending rows (0 rows affected → error); covered by `pkg/store/schedule_test.go`. **Protocol/handler**: `envelope.UpdateScheduleData`/`UpdateScheduleResponse` and the `update_schedule` method (`handler.go updateSchedule`) mirror the `schedule` handler — it validates the schedule exists and is pending, parses `scheduled_at` (RFC3339) and any `cron_expr` (via `nextCronTime`), then calls `store.UpdateSchedule` and emits a `chat_schedule` notification with `action:"updated"`. **Exact list data**: to prefill an edit form accurately, `list_schedules` already returned full `ScheduleInfo` (untruncated prompt, cron, channel), but hem's `ListSchedules` only surfaced a truncated display **table**. It now returns `ScheduleTableResult{headers, rows, schedules}` — the CLI still renders the (57-char-truncated) table because it keys off the `headers` field and ignores `schedules`, while UIs read the exact `schedules` array. `ScheduleInfoResult` gained `reply_channel_id`. **Hem CLI** `edit schedule SCHEDULE_ID --session-id ID [--at] [--prompt] [--cron] [--channel]` (`commands.go EditSchedule`): fetches the current schedule via `list_schedules` and merges — any flag not present in `args` (detected by scanning for `--flag`/`--flag=`) retains the current value, so a single field can change; `--cron ""`/`--channel 0` clear. **Hem TUI** (`chat.go`): the schedule picker gained an `e` binding that reuses the existing two-step scheduling input (`scheduling`), prefilled with the current time then prompt, dispatching `editSchedule` (client `edit schedule`) instead of `createSchedule` when `editingScheduleID != 0`; cron/channel are retained because they aren't passed. The TUI `scheduleInfo` client parse now prefers the structured `schedules` array (full prompt) over the truncated table rows. **Qew** (`app.js`): each pending row gained an **Edit** button that reopens the shared task form (`renderForm(editSched)`) prefilled from the exact schedule (time via new `isoToScheduleLocal`, cron, channel select, full prompt); **Save** calls `edit schedule … --at --cron --channel --prompt` (all fields, so cron/channel can be changed or cleared), while **New task** still calls `schedule session`. Additive protocol — old moneypennies simply lack `update_schedule`; the extra response field is ignored by old clients.

69. **Manual "mark as ready" / unread (v1.50.0)**: the dashboard's READY attention group already means *idle + `reviewed=false`* (a fresh agent response the user hasn't seen); this adds a way to put a session back into that group on demand — an "mark as unread" for conversations you want to revisit. It is a **pure hem-store flag flip** with no moneypenny/protocol involvement (`store.SetSessionReviewed` already existed; it drives the READY/IDLE split in `ListSessions`/dashboard). **Hem CLI**: `mark session SESSION_ID [--read]` (`commands.go MarkSession`, routed at the `case "mark session"`) clears `reviewed` (→ ready) or sets it with `--read`. **Hem TUI** (`ui.go`): a `u` binding on the dashboard, project-detail, and sessions-list selected row, and in chat command mode, calls a `markReady` client cmd (`dashboard.go`/`sessions.go`) that sends `mark session`; the dashboard/sessions variants reuse the existing `sessionCompletedMsg`/`sessionStoppedMsg` reload messages, while the chat variant uses a new `chatMarkedReadyMsg` that pops back to the previous list view (so the session is visible in the READY group) and refreshes. Status-bar hints gained `u ready` in all four contexts. **Qew** (`app.js`): a `markReady(sessionId)` mirror of `completeSession`; a **Mark as ready** command-palette item (`u`), the palette key-map entry `u:'markready'`, the `runCmd` case, plus dashboard row support via `dashAction('markready')` and the dashboard key handler `case 'u'`. Opening a chat still auto-marks it reviewed (read), so marking ready is the deliberate inverse. No schema/protocol change; old stacks simply lack the `mark session` verb until upgraded.

70. **Chat turn timestamps show a date when not today (v1.50.1)**: per-message timestamps in the chat transcript previously rendered wall-clock only (`15:04:05`), which is ambiguous once a conversation spans multiple days. Both clients now prefix a friendly date for non-today turns while keeping same-day turns time-only. **Hem TUI** (`chat.go localTime`): after localizing, it compares the local `Date()` against today and yesterday — same day → `15:04:05`, yesterday → `Yesterday - 15:04:05`, otherwise `Jan 02 - 15:04:05` (with `Jan 02 2006 - …` when the year differs). **Qew** (`app.js formatTurnTime`): the same logic via a `sameDay` helper and `toLocaleDateString` (`Yesterday - …`, `Aug 21 - …`, or `Jan 02, 2025 - …` across years). Purely a display-layer change — timestamps are still stored/sent as raw UTC RFC3339 (see #62); no protocol/schema change.

71. **Numbered subagent navigation in Qew (v1.51.0)**: the hem TUI lets you jump to the Nth subagent by pressing `1`-`9` in chat command mode; Qew now has parity. Qew's equivalent of TUI command mode is the **command palette** (opened with `Escape` in a conversation). When the open session has subagents, the palette renders a **Subagents** section listing them with `1`-`9` `<kbd>` shortcuts (built from the already-loaded `lastSubagents`, capped at 9), and the palette keydown handler opens `lastSubagents[n-1]` via the existing `window._openSubagent` (which pushes the parent onto `parentSessionStack` and opens the sub) when a digit `1`-`9` is pressed; clicking a numbered entry does the same through a `data-sub-idx` click branch. No new data is fetched — subagents were already displayed inline in the transcript (`subagent-indicator` rows) and cached in `lastSubagents`; this only adds the keyboard/click affordance in the palette. No protocol/store/CLI change.

72. **Qew session omnibar / quick switcher (v1.52.0)**: a dashboard quick-switcher opened by pressing `o` (previously free on the dashboard; `o` in chat is the model override, so no conflict). `openOmnibar()` builds candidates entirely from the cached `lastDashboardData.rows` (no network call): each row maps to `{sessionId, name, project, statusRaw, moneypenny, lastActive, parent(row[7]), agent, nick(row[9])}`, includes completed rows retained by the dashboard (completed ancestors of active descendants, or sessions loaded with Show completed), and **sorts by recency** (`Date.parse(lastActive)` desc, undated rows last). The dashboard owns completion filtering; the switcher does not discard cached completed rows. It renders a `.cmd-palette.omni` modal (via `renderWizardModal`) with a focused text `<input>` and a scrollable `.omni-list`. Typing filters by **nickname + name only** using the existing `fuzzyMatch` subsequence matcher, ranks nickname matches ahead of title-only matches while preserving recency within each tier, and resets the cursor; the input's own `keydown` listener handles `ArrowUp`/`ArrowDown` (move cursor + `scrollIntoView`), `Enter` (open), and `Escape` (close), each with `stopPropagation` so the global document handler (which, with a `.modal-overlay` present, otherwise only routes Escape→`escapeCloseModal`) never sees them. `updateOmniList()` re-renders **only** the results list (not the whole modal) so the input keeps focus and caret across filtering/navigation; each row shows `nick · name` plus a muted sub-line (`agent · moneypenny · relativeTime`). Opening reuses the shared `openDashEntry()` to open the selected session directly; row click also opens via a `data-omni-idx` delegated handler. `closeOmnibar()` nulls the state and tears down the modal (`closeWizard`); a `Close` button matches `escapeCloseModal`'s label fallback. No protocol/store/CLI change — pure Qew frontend.

73. **Subagent callbacks as distinct turns**: A subagent replies using `gadgets subagents message PARENT_ID`; the daemon supplies its source identity and Hem checks the current hierarchy. This parent-reply path is unconditional and remains injected even when the revocable Subagents capability is disabled. When that capability is enabled, Moneypenny's injected prompt defines James subagents as real Hem/Moneypenny child sessions, requires `gadgets subagents create` rather than generic task tools or runtime/background delegation, requires post-create verification through `gadgets subagents list`, and directs child/parent communication through `gadgets subagents message`. An independent `agents.message` invocation creates a durable, one-time reverse callback lease in Hem for that invoked session and invoker; the invoked session may use the same subagents message command to return one result, then Hem consumes the lease after successful delivery. This avoids a broad peer-to-peer grant while allowing invoked agents to report back. `messageGadgetAgent` attaches `source:"callback"` for parent and invocation replies, preserves source ID/name, marks the destination unreviewed/reactivates completed sessions, and tries `continue_session`, falling back to `queue_prompt` only when busy. Moneypenny stores the callback role both for direct delivery and when draining the queue. Operator `hem callback session ... --from ...` and `watch session` remain supported administrative flows, but their commands/identity flags are not agent instructions. TUI and Qew render callbacks compactly with a light-gray ↩️ marker and the originating subagent name; they always show them regardless of the train-of-thought toggle. The role uses existing `prompt_queue.source` and conversation-turn `role` fields.

74. **Completed subagents are hidden from live chat (`v1.54.0`)**: a parent conversation's inline subagent status rows and numbered navigation are now scoped to non-completed children, preventing finished tasks from crowding active work. The dashboard applies the same completed-only exclusion: every active child, including a reviewed idle child, is shown directly after its parent; only completed children require `--show-subs`. The full child list remains available deliberately: **Hem TUI** keeps the existing `Esc` → `a` subagent picker as an explicitly labelled **All subagents** screen (including completed entries), while **Qew** retains both `lastSubagents` (active-only, for inline rows and `1`–`9`) and `allSubagents` (unfiltered). Qew's command palette adds `l` → **All subagents**, a modal list with each child's name/status that opens any entry, including completed work. Opening the modal starts a deduplicated authoritative `list subsession` request rather than relying on the 750ms optional request in a chat refresh; it initially displays loading and then replaces its rows only if its session and chat generation remain current. Errors are shown in the modal with an explicit retry action. `allSubagentsCursor` drives its clamped `j`/`k` and arrow-key selection, `Enter` reuses `openAllSubagent()` to open it, and generic modal Escape invokes the Close button. The backend `list subsession` response is unchanged; filtering happens only at the respective live-chat presentation boundary.

75. **Qew omnibar uses last-message recency (`v1.54.1`)**: the dashboard table has a stable row shape: `SessionID`, `Name`, `Project`, `Status`, `Moneypenny`, `Created`, `Last Activity`, `ParentSessionID`, `Agent`, `Nick`. Qew had incorrectly read index 5 (`Created`) into its `lastActive` field, so the dashboard timestamp and omnibar’s recency sort reflected creation date. Qew now reads index 6 (`Last Activity`), which moneypenny derives from `MAX(conversation_turns.created_at)` via `GetSessionTimestamps`. The omnibar’s existing descending sort and subtitle therefore use the latest message date, not session creation.

76. **Windows release Authenticode signing (`v1.55.0`)**: GitHub Actions cross-compiles all platform artifacts as before, then a dedicated `sign-windows` job on `windows-2022` downloads the unsigned Windows archive, extracts it, and authenticates to Azure Artifact Signing via GitHub OIDC (`azure/login@v3` with repository variables). The job targets the stable `artifact-signing` GitHub environment because release workflows run from variable tag refs; that gives Entra one durable federated subject rather than a credential per version tag. It signs every `.exe` using the `github-signing` public-trust certificate profile. The signing action is restricted to the Azure CLI credential established by that OIDC login; no client secret or private signing key is stored in GitHub. Each signature is verified with `Get-AuthenticodeSignature` before the signed directory is recompressed. The release job depends on signing and uploads Linux/macOS build artifacts plus **only** `james-windows-amd64-signed.zip`, never the unsigned Windows archive. The workflow needs `id-token: write` only in the signing job; Azure RBAC grants the federated service principal `Artifact Signing Certificate Profile Signer` on the signing account/profile.

77. **Node 24 release actions (`v1.55.1`)**: GitHub Actions deprecated Node 20 and temporarily forces actions still targeting it to Node 24. The release workflow therefore upgrades first-party actions to their Node-24-native majors: `checkout@v7`, `setup-go@v7`, `upload-artifact@v7`, and `download-artifact@v8`. The artifact data flow is unchanged; this removes compatibility warnings and avoids relying on GitHub’s compatibility override.

78. **Windows updater closes SQLite before spawning replacement (`v1.55.2`)**: the updater's Windows `reExec` starts a new process then exits with `os.Exit(0)`, which skips `main`'s deferred `Store.Close`. This allowed the replacement process to race the old process's SQLite WAL memory mapping; its `PRAGMA journal_mode=WAL` could fail with `disk I/O error: The requested operation cannot be performed on a file with a user-mapped section open`. `Updater.WithBeforeRestart` provides explicit process-owner cleanup immediately before `reExec`; Moneypenny uses it to cancel background scheduler/channel work and close the store. The hook is also safe on Unix, where `syscall.Exec` replaces the current process in place.

79. **Remote Moneypenny log tails (`v1.56.0`)**: `get_logs` is a regular Moneypenny request, so Hem routes it through the already-authenticated FIFO or MI6 transport rather than adding a separate remote file-transfer path. Moneypenny receives only a requested line count (default 100; max 10,000), reads only the final 2 MiB of its configured daemon log, drops a partial leading line, and returns the final whole lines with a `truncated` indicator when the byte bound excluded older output. This prevents a diagnostic request from exhausting MI6 message limits or reading arbitrary remote paths. `hem logs moneypenny -n NAME --lines N` renders the result directly. Windows uses the configured `--log-file`; Unix service installers already direct stdout/stderr to the conventional data-directory log path.
79a. **Protocol log metadata only (`v1.83.3`)**: Moneypenny logs request and response metadata (request ID, method, status, and byte count), never serialized protocol bodies. This prevents customer content and attachments from entering daemon logs and avoids recursive amplification when a `get_logs` response contains the daemon's own protocol output. Conversation pagination also has a composite `(session_id, created_at, id)` index so recent-history queries avoid sorting the entire session history.
79b. **Bounded agent diagnostics (`v1.83.4`)**: Agent subprocess stderr is captured in a fixed-size tail buffer, and activity summaries are truncated before entering the per-session ring buffer. This preserves actionable failure context and recent UI state without allowing noisy subprocesses or oversized streamed events to retain unbounded memory in Moneypenny.

80. **Qew rich-text copy preserves line breaks (`v1.56.1`)**: Qew previously relied on CSS `white-space: pre-wrap` to display source newlines. That keeps the visual layout but leaves only whitespace text nodes in copied HTML, which rich-text editors such as Teams collapse when pasting. The final stage of `formatContent` converts remaining source newlines to explicit `<br>` nodes, after all Markdown structure is generated. Browser clipboard serialization therefore retains the same break boundaries in both `text/plain` and `text/html` representations without changing message content or the Markdown parser.

81. **MI6 relay liveness deadline (`v1.57.0`)**: TCP keepalive does not reliably detect an application-layer relay that stays connected but no longer forwards frames. MI6 server already sends encrypted `MsgPing` frames every 60 seconds; after handshake, `mi6-client` sets a 2m15s deadline before every `Receive`. Any inbound data (including pings) resets the deadline on the next read. A silent relay therefore returns a timeout, makes `mi6-client` exit, and lets Moneypenny's existing `runMI6` child-process loop reconnect after its normal backoff. The deadline is exposed through `SecureConn.SetReadDeadline`, keeping the watchdog at the transport boundary without exposing its raw connection.

82. **Bounded Moneypenny daemon logs (`v1.58.0`)**: Moneypenny checks its configured daemon log at startup and every minute. Once it reaches 10,000 lines, it discards the oldest 1,000 lines, retaining the newest 9,000. Rotation truncates and rewrites the existing file inode rather than renaming it, so `os.Stdout`, `os.Stderr`, launchd/system service handles, and inherited agent-process descriptors continue appending to the same path. This bounds disk use while retaining the recently relevant diagnostics surfaced by `get_logs`.

83. **Qew mobile Actions menu scrolling (`v1.58.1`)**: The session Actions menu is normally positioned below its header button, but on a short phone viewport the menu's scrollable content can begin below the visible screen, making lower actions inaccessible. At a 600px-or-narrower viewport, Qew switches only `#chat-menu` to a fixed overlay bounded by the viewport's top, right, and bottom safe-area insets. Its existing vertical overflow scroll is therefore entirely visible; `overscroll-behavior: contain` keeps a swipe at the menu edge from scrolling the conversation behind it.

84. **Per-conversation Qew compose mode (`v1.59.1`)**: Qew's 🖋️ button beside Attach controls whether Enter sends the current message. The session-specific `qewMultilineCompose:<sessionID>` local-storage key defaults to send-on-Enter when absent, while an explicit `1` selects multiline mode, where Enter inserts a line and Cmd/Ctrl+Enter sends. **Ctrl+P** toggles the setting for the open conversation, including while the message field has focus. Loading the value in `openChat` keeps the preference scoped to each conversation rather than globally changing every agent's compose behavior.

85. **Qew reviewed-file persistence (`v1.59.2`)**: The Git diff Files view records reviewed markers in browser-local storage as a session-scoped `{file path: FNV-1a 64-bit diff fingerprint}` map. On each working-tree diff load, Qew fingerprints the complete parsed diff section for every file and restores a marker only for an exact match, then rewrites the map to remove modified or absent entries. This preserves review progress across closing/reopening the view without treating a changed file as already reviewed or sharing user-local review state with the agent or other users.

86. **Qew local diff-redundancy hints (`v1.60.1`)**: Qew derives a lightweight potential-duplication signal entirely in the browser from working-tree diff additions. It normalizes whitespace, omits short, punctuation-only, and single-word additions from line-level matching, then detects repeated line patterns and exact repeated sequences of three meaningful added lines. The Files view reports aggregate counts and per-file `↻ NL MB` badges. This is deliberately an exact-match review hint, not semantic clone detection: it has no backend call, persists no source text, and cannot claim that repeated code is necessarily incorrect.

87. **Qew pending review-comment persistence (`v1.61.0`)**: Saved inline comments on a working-tree diff are stored in browser-local storage by session, grouped by file with the same complete-file diff fingerprint used by reviewed markers. A comment records its line's relative position within that file section, allowing restoration when another file inserts or removes diff lines before it. Reloading restores comments only when the full file diff fingerprint still matches, pruning stale changed-file comments. The state is removed after `continue session` successfully posts the assembled review prompt; unsaved editor text remains intentionally transient.

88. **Brief and expanded activity (`v1.62.0`)**: Qew and Hem treat consecutive same-category thought, narration, and tool-status messages as progressive activity. If the newer update contains the complete preceding update, the preceding update is suppressed and the newer timestamp is retained. Both UIs render local timestamps before activity entries. Qew persists its Brief/Expanded setting in browser local storage; Brief shortens long text and retains the newest five live updates, while Expanded shows full text and every retained live update. Hem exposes the same mode through `Esc` then `A`. The filtering is intentionally adjacent-only and exact containment, avoiding lossy semantic deduplication of distinct reasoning.

89. **Copilot completed-response recovery (`v1.63.0`)**: Copilot’s stream can contain a complete final answer and terminal `result` event even when the CLI subsequently exits non-zero. Moneypenny treats this narrow, fully parsed completion shape as successful and records the answer rather than adding a misleading generic execution-failure turn. It still fails non-zero exits without a final reply, without the terminal result event, or with a scanner error, preserving real process and stream failures.

90. **Qew keyboard-focus and Ctrl+J/K navigation (`v1.65.0`)**: The dashboard session omnibar accepts `Ctrl+J`/`Ctrl+K` as down/up selection movement in addition to arrow keys, even while its filter input has focus. In an open conversation the same shortcuts enter the existing transcript navigation mode and scroll down/up by the normal line step, matching `Esc` then `j`/`k`. On the dashboard list they instead scroll `#dash-content` by that line step without changing the `dashSelectedId`, preserving the distinct semantics of plain `j`/`k` selection navigation. Unmodified `i` returns focus to `#chat-input` when focus has moved elsewhere, then leaves `i` untouched once the message field is active so ordinary typing remains intact.

91. **Qew Ctrl+J/K in all navigable lists (`v1.65.0`)**: Every Qew surface that supports arrow-key selection—wizard moneypenny/path lists, diff and changed-file review lists, override pickers, and management lists—also accepts `Ctrl+J`/`Ctrl+K` as down/up movement. The command-palette form uses the same shortcuts to enter the existing conversation transcript navigation mode. Meta/Alt shortcuts remain available to the browser and are not intercepted.
92. **Gadget session editing permissions**: `edit-own-session`, `edit-sessions`, and `edit-own-subagents` are independent opt-in capabilities. Hem TUI and Qew use the same explicit capability fields for create/copy/edit forms. Moneypenny checks the live capability set before routing. Hem authorizes the authenticated session, any tracked session, or a direct child respectively, decodes only editable session fields, and explicitly rejects gadget-capability and trusted-route changes. `edit-own-subagents` also permits direct-child lifecycle operations (complete, stop, delete). Replying to the parent is unconditional; child management is not.
    Gadgets shares flag serialization between session and child edits, using
    `UpdateSessionData` field names without retaining CLI flag aliases in JSON.
    Moneypenny routes `sessions.edit` to Hem rather than the notification decoder.
    Hem decodes child edits as full updates before checking direct-child ownership;
    ID-only lifecycle requests retain their separate strict decoder.

93. **Qew transient connection recovery**: `app.js` centralizes connectivity in `setConnectionState`, which updates the header status and disables `#chat-send` whenever the API is unavailable or a send is in flight. `loadChat` treats history errors (including HTTP 502 during deployment) as transient: it leaves the current `#chat-messages` DOM and conversation state untouched, marks Qew disconnected, and relies on the existing 3-second `startChatPoll` loop to retry. A successful refresh marks the connection restored and re-enables Send. Dashboard request failures use the same status indicator, avoiding replacement of an active conversation with an error screen.

94. **Explicit Qew development mode (unreleased)**: Unauthenticated Qew operation is an explicit local-development exception. The `--development` flag is accepted only with a loopback listen address (`127.0.0.1`, `::1`, or `localhost`), preventing an accidental network-exposed no-password server. The Docker entrypoint requires `QEW_PASSWORD` and never adds `--development` implicitly; unauthenticated development runs must be started directly with an explicitly loopback-bound address.

94. **Security hardening (unreleased)**: Owner-only channel polling fails closed when provider identity lookup fails, rather than forwarding messages without sender verification. Uploaded attachment names normalize both Unix and Windows separators before reducing to a basename, preventing cross-platform path traversal. The release workflow pins `softprops/action-gh-release` to the immutable commit for `v2`.

96. **Signed release manifests (v1.66.0; audit logs v1.67.0)**: Cross-platform updater trust is provided by a detached Ed25519 signature over the exact bytes of `james-manifest.json`. The manifest records the release version and SHA-256 digest for every platform archive. Moneypenny embeds only the public key, verifies the signature before parsing the JSON, requires the manifest version to match the GitHub tag, and hashes the complete selected archive before extracting it. The updater writes explicit standard-log audit entries only after manifest-signature and archive-digest validation succeeds. The release workflow generates the manifest only after the Windows Authenticode-signed ZIP is available, signs it with the protected `JAMES_RELEASE_SIGNING_KEY` secret, and publishes both the manifest and its raw detached signature. The private key is never committed; Windows Authenticode remains an additional OS-level trust signal rather than the cross-platform verification mechanism.

97. **Release keypair utility (v1.66.0)**: `hem generate release-keypair` is a
local-only CLI operation using Go's standard-library Ed25519 implementation. It
creates three exclusive files in the selected output directory: a base64 public
key (`james-release-public.key`, mode 0644), the raw private key
(`james-release-private.key`, mode 0600), and its base64 representation
(`james-release-private.key.b64`, mode 0600) for configuring GitHub Actions. It
refuses to overwrite any existing output, avoiding accidental key rotation or
destruction.

98. **Per-agent environment variables (v1.67.0)**: Session create/update
accept repeatable `--env NAME=VALUE` flags. Hem sends the parsed mapping to
Moneypenny, which validates portable variable names and NUL-free values at its
protocol boundary, serializes it in the session row, and applies it only while
building the agent subprocess environment. Updating replaces the complete set,
which makes secret rotation deterministic. Values are excluded from session
lists and runner logs, but returned to authenticated session-edit clients so
they can be reviewed and changed; they are never propagated to the Moneypenny
daemon environment. Hem TUI and Qew expose the mapping as a multiline
`NAME=VALUE` editor.

99. **Windows update helper (`v1.67.1`)**: Windows prevents renaming a running
executable, so the prior generic updater could never complete its
`currentExe → .old` swap before it reached `reExec`. Windows releases now include
`moneypenny-update-helper.exe`. After the signed archive is staged, Moneypenny writes
a mode-0600 JSON plan containing its PID, current binary paths, staging directory,
and original arguments; it starts the staged helper, closes its owned resources, then
exits. The helper waits for the parent process handle, replaces Moneypenny (and
best-effort `mi6-client`) after the lock is released, starts the updated daemon with
the original arguments and then removes the staging directory on a best-effort basis.
Unix retains its
atomic swap and `syscall.Exec` path.

The Executor (hem/pkg/commands) has been refactored to follow Single Responsibility Principle by extracting specialized managers:

Renaming a Moneypenny is a Hem-only operation: a single SQLite transaction
updates the registration and all name-keyed session, project, default, and
model-cache references. Existing session foreign keys are deferred until the
transaction commits (older databases lack `ON UPDATE CASCADE`). The Executor
then moves the in-memory transport/cooldown and dashboard cache entries to the
new name; Qew invokes the same `rename moneypenny` command. The daemon's MI6
address and own identity are not changed.

Qew's per-Moneypenny **Refresh Models** action reuses Hem's existing
`refresh-models -m NAME --agent AGENT` command for OpenCode and Copilot in
parallel. It disables the clicked button until both requests finish and
displays each result independently, so a failure for one agent does not hide
the other's successful refresh.

**Manager Components** (`hem/pkg/commands/`):

1. **ClientManager** (`client_manager.go`): Manages transport client lifecycle and circuit breaking
   - Caches FIFO and MI6 clients per moneypenny
   - Implements cooldown mechanism (30s) to avoid hammering failed moneypennies
   - Methods: `GetClient()`, `SetCooldown()`, `IsInCooldown()`, `ClearCooldown()`, `MI6KeyPath()`

2. **CacheManager** (`cache_manager.go`): Manages moneypenny session data caching
   - Provides instant dashboard/list responses via snapshot-based cache
   - Handles background refresh coordination
   - Thread-safe with RWMutex
   - Methods: `GetSnapshot()`, `Update()`, `GetCacheTime()`, `IsRefreshing()`, `SetRefreshing()`

   Session-cache invalidation retains the last known names, agent types, and
   timestamps rather than deleting the Moneypenny's entries. Failed refreshes
   overlay `offline` on that metadata until a valid successful response arrives;
   expiry of the retry cooldown alone does not imply recovery. Successful
   session sync also hydrates the same cache instead of discarding metadata.
   Dashboard attention grouping does not turn offline unreviewed sessions (or
   subsessions) into Ready. The structured projection exposes execution as
   offline independently of unread attention.
   This cache is in memory: a Hem restart while Moneypenny is unavailable still
   cannot recover names that have not been fetched in the new process.

3. **WatchManager** (`watch_manager.go`): Manages watch/polling for sub-session state
   - Tracks parent-child session relationships
   - Maintains last known session states for transition detection
   - Methods: `AddWatcher()`, `GetWatchers()`, `RemoveWatcher()`, `SetLastState()`, `GetLastState()`, `DeleteState()`

4. **Session Helpers** (`session_helpers.go`): Extracts common session parameter resolution
   - `resolveMoneypennyForSession()`: Resolves moneypenny from name or default
   - `applyProjectDefaults()`: Applies project settings to session params
   - `applyDefaultPath()`: Applies the global path default.
   - `resolveSessionAgent()`: Keeps an explicit, applicable project, or global agent choice. Otherwise queries the destination using the existing `check_agents` protocol and chooses the first installed agent (Copilot, Claude, OpenCode) before tracking a new session. Creation fails if detection fails or none are installed; neither existing sessions nor copies are reselected.
   - `generateSessionName()`: Auto-generates names from prompts
   - `buildCreateSessionData()`: Builds moneypenny command data
   - `validatePrompt()`: Validates prompt input

**Refactored Executor** (`commands.go`):
- Reduced from 15+ fields with 3 mutexes to 6 focused fields
- Now coordinates between store, managers, and moneypenny transport
- Large command methods (CreateSession, ContinueSession) refactored to use helper functions
- Cleaner separation: orchestration logic vs. implementation details

**Benefits**:
- Each manager has single, clear responsibility
- Easier testing and mocking
- Reduced cognitive complexity
- Better thread safety encapsulation
- Simpler to extend and maintain

## Channels - External Communication

Channels bind a session to an external conversation surface (Microsoft Teams first) and mirror the
agent's replies back. The feature is **moneypenny-owned**; hem/TUI/Qew are thin management clients.

### Project Structure

```
moneypenny/pkg/channel/
├── mcp.go        # Dependency-free JSON-RPC-2.0-over-stdio MCP client
├── provider.go   # Provider interface + Registry (one shared subprocess per moneypenny)
└── teams.go      # Teams provider mapping to the agency Teams MCP tools
moneypenny/pkg/handler/channels.go  # ChannelManager (poll/forward/drain) + CRUD handlers
```

### Key Technical Decisions

1. **MCP client is handwritten and dependency-free.** Moneypenny's `go.mod` is deliberately minimal
   (only go-sqlite3 + x/crypto), so the MCP client (`mcp.go`) implements JSON-RPC 2.0 over stdio by
   hand: lazy subprocess spawn, `initialize` handshake (protocol `2024-11-05`), `tools/call`
   returning concatenated text content, 15s backoff on failure. The subprocess command is
   configurable via `MONEYPENNY_CHANNEL_CMD` (default `agency`); the Teams provider runs
   `agency mcp teams`.

2. **Provider abstraction.** `Provider` (Name, Caps, Search, Resolve, ListMessages, Send,
   LatestCursor, Self, Close) decouples the manager from Teams specifics so email/WhatsApp/etc. can be
   added later. `Send(ctx, targetID, senderName, content)` takes the attribution name so each provider
   renders it natively. A `Registry` shares one subprocess per moneypenny. `teams.go` maps to the Teams
   tools `ListChats`, `SearchTeamsMessages`, `GetChat`, `ListChatMessages`, `SendMessageToChat`,
   `GetUserPresence` (for owner identity), with **defensive multi-field-name JSON parsing** because
   the `agency` output shape is not verifiable on the dev box. **Outbound formatting:** agent output is
   Markdown; `markdownToTeamsHTML` (`markdown.go`) converts it to the HTML subset Teams supports
   (contentType=html) — headings→`<b>` (Teams has no `<h1>`-`<h6>`), bold/italic/`<strike>`, inline
   `<code>` and fenced blocks→`<pre>`, `<blockquote>`, `<ul>`/`<ol>`, `<a>` links — with all literal
   text HTML-escaped and code spans extracted before escaping so their contents aren't re-parsed.
   **Result blocks:** agency returns
   tool results as multiple MCP content blocks — the JSON payload plus a trailing telemetry block
   (`CorrelationId: ..., TimeStamp: ...`). `callTool` drops the `CorrelationId:` trailer block, and
   `asRecords` decodes with a streaming `json.Decoder` (parses the leading JSON value, ignores any
   trailing text) so payload parsing is robust to this. Concatenating the trailer previously produced
   invalid JSON, silently emptying every parse and leaving channels stuck in cursor bootstrap.

3. **Polling cadence & cursor bootstrap.** A single 5s master tick drives the `ChannelManager`. Each
   enabled channel is polled every 60s normally, or every 10s for 5 minutes after any activity (sent
   or received), then reverts. Because a provider's `ListMessages` returns nothing for an empty cursor
   (to avoid replaying history), the first poll of a channel whose bind-time cursor is empty seeds it
   from the target's latest message (`LatestCursor`) rather than forwarding — so a channel can never
   get stuck permanently dead.

4. **Echo suppression + cursor advancement.** Messages the agent itself sent are recorded in
   `channel_outbox.sent_msg_id` and filtered on poll; a **secondary guard** also skips any message
   whose cleaned text carries the channel's own `[🤖 <session name>]` attribution marker, covering
   providers that don't return a parseable sent id (which would otherwise cause a reply→re-ingest
   loop). Because the marker survives HTML stripping (`cleanHTML`), it still matches echoes of the
   HTML-formatted Teams send. The cursor
   is advanced only **after** the inbound messages are handed off (run started or queued) — a
   transient forward failure retries next poll instead of dropping messages — except for self-only
   polls and unrecoverable cases (missing session), which advance to avoid infinite reprocessing.

5. **Reply routing as metadata.** `ReplyChannelID` is threaded through `RunParams`, the prompt queue,
   and the scheduler purely as metadata — the agent runner ignores it. On run completion, `runAgent`
   enqueues the response text in `channel_outbox`; the drainer prepends `[<session name>]\n`
   (fallback: agent type, then "agent") at **send** time and calls `provider.Send`. Queued prompts
   only group together when they share a reply channel (`DrainQueueGroup` breaks on `ReplyChannelID`
   alongside model/effort/tier). A schedule created with `--channel` carries the id via the new
   `reply_channel_id` columns on `prompt_queue`/`schedules`.

6. **Error surfacing & bounded reads.** `tools/call` `isError` results are surfaced verbatim as Go
   errors, becoming a channel `last_error` and (for inbound) a session system turn — so auth prompts
   ("run `agency` to sign in") reach the operator instead of being swallowed. The MCP client's blocking
   line read is bounded by the per-call deadline via a reader goroutine + timer select (capturing the
   reader locally so a timed-out read that later unblocks can't race the respawned subprocess), so a
   silent/hung `agency` process can't deadlock the poller (which holds the client mutex). Store:
   `channels` + `channel_outbox` tables in moneypenny SQLite with full CRUD/outbox/echo methods.

7. **Inbound gating (mention + sender).** Two opt-in gates run inside `pollChannel`, after echo
   suppression and before forwarding. A message failing either gate is treated like a self-message:
   examined and skipped, with the cursor still advancing (only genuine forward failures hold it
   back). (a) **Sender gate** — unless `allow_anyone` is set, only messages from the signed-in owner
   are forwarded. The owner's id is resolved once per process via `Provider.Self` (Teams
   `GetUserPresence` with no user → the account's AAD `id`); on lookup failure the channel **fails
   open** and records the error to `last_error`, so a broken presence tool degrades visibly rather
   than silently muting. Because the agent's own sends share the owner id but are already removed by
   echo suppression, the surviving owner-id messages are exactly the human owner's. (b) **Mention
   gate** — a pure `MatchAndStripMention` (`channel/mention.go`) tests a case-insensitive,
   whole-word, optional-`@` regex; on match the mention token(s) are stripped and whitespace
   collapsed before forwarding. Optional-`@` is deliberate: Teams-native mentions arrive HTML-cleaned
   to the bare display name, so requiring a literal `@` would miss them. Both attributes are editable
   post-bind via `update_channel` / `hem set channel` without recreating the binding.

8. **Thin clients.** Hem exposes `list/create/delete/enable/disable/set channel`, `search channel`,
   and `list channel-providers` (provider-scoped commands resolve the moneypenny from `--session-id`
   when present, else `-m`/default). The TUI adds a session-scoped Channels view (`C` in chat command
   mode) with a provider→method→gating→bind wizard (`m`/`a` edit gating on the list); Qew adds an
   equivalent modal with an Edit action plus a channel selector on the scheduled-task form. Known v1
   gap: the `runCompaction` early-return path in `runAgent` drops `ReplyChannelID` (rare, documented,
   not fixed).

9. **Poll optimization via ListChats snapshot (Teams-only, internal).** As a pure implementation
   detail inside the Teams adapter (not exposed on the `Provider` interface or to the
   `ChannelManager`), `teamsProvider.ListMessages` first consults a shared, short-lived snapshot of
   `ListChats` (one call returns every recent chat with `lastMessagePreview.createdDateTime`, newest
   first). The snapshot (`recentMap`: chatId → latest timestamp) is cached under a mutex and refreshed
   at most once per `teamsRecentTTL` (3s) — shorter than the 5s master tick, so all channels polled
   within one tick share a single `ListChats` call instead of each issuing a `ListChatMessages`. For an
   established channel (non-empty cursor), if the target either isn't in the snapshot (didn't bubble to
   page 1) or its latest message is not newer than the stored cursor, the per-chat fetch is skipped
   entirely; otherwise it falls through to `ListChatMessages` as before. The optimization is best
   effort: a `ListChats` error or cold cache falls back to a direct fetch, so correctness never depends
   on it. Bootstrap channels (empty cursor) are unaffected — they still seed via `LatestCursor`. Only
   page 1 is consulted (`hasMoreResults` ignored); a chat pushed off page 1 by a burst of other
   activity is simply picked up on a later tick.

With `hem copy session --copy-history`, same-host copies insert the session and
copy its transcript in one SQLite transaction. For cross-host copies, the source
exports a consistent SQLite snapshot before summarization. Hem forwards it over
the configured transport, separately from the paginated chat-view API. Exports
are bounded to 4 MiB of encoded history and 10,000 turns to fit in a single
transport message. The target validates and atomically inserts the new session
and transcript before starting the agent. Both paths allocate fresh turn IDs,
preserve timestamps and attribution, and exclude session-owned artifact
entries. Unsupported daemons reject the request rather than silently dropping
history. The provider starts a fresh session with the handoff summary.

`--copy-artifacts` has Hem relay only the source session's published snapshots
in bounded chunks to the new session's staging directory. Moneypenny enforces
the normal artifact quotas, verifies sizes and checksums, and recomputes preview
formats before installing the files. Each destination admits one staged copy
at a time and reclaims an abandoned slot on the next transfer after 15 minutes.
The session, copied transcript (if any),
and artifact cards are inserted together before the agent starts. Shared project
artifacts stay in Hem; the existing Hem gadget grant controls gadget access.

## Qew - Web UI for Remote Access

Session routes use `pushState` with a snapshot of the subagent parent stack.
The existing hashchange router renders Back/Forward destinations without
creating new entries or popping an unrelated parent. The chat Back action
traverses the same history. Initial deep links seed a dashboard entry before the
session; reloading a managed session reuses its history entry. Drafts are cached
before switching sessions. Authentication and cookie policy are unchanged.

Qew's lightweight Markdown renderer extracts HTML-escaped fenced and inline
code into opaque placeholders before applying prose formatting. It restores
code after prose newline conversion, preserving literal source and preventing
heading/link/emphasis rules from modifying code. Input NULs are encoded before
placeholder creation to avoid collisions. Inline code matching is line-local
so PowerShell continuation backticks cannot consume adjacent command lines.

The document keyboard router shares conversation compose, input-focus, and
scroll handlers between normal chat and the Session Commands palette, before
the generic modal guard. Only that specifically labelled palette permits
underlying conversation shortcuts; edit forms and picker dialogs remain
isolated. Palette-specific action keys still dispatch through `runCmd`.

Qew's Add subagent action reuses the create-agent wizard and submission handler,
with `wizardState.parentId` capturing the parent before asynchronous loading.
Parent host/path/project seed the existing selectors; successful submission
routes to `create subsession` and existing child-chat navigation. Fresh-agent and
duplicate wizard initialization clear parent state. Hem's subagent command uses
the same `sessionParams`/`buildCreateSessionData` payload builder as ordinary
creation for environment, model/context, permissions, and compaction, with
nickname validation/persistence and explicit project selection. Omitted project
and permission-bypass flags retain CLI inheritance; Qew emits `--yolo=false`
when the shared permission checkbox is unchecked.

The Qew conversation header owns schedule visibility rather than the message
stream. Its schedule toggle opens the existing schedule modal, and a DOM-local
red dot reflects the latest pending schedule count from the normal chat poll
or a modal edit. This removes schedule metadata from conversation rows while
leaving scheduled invocation turns and the existing command-palette/action-menu
entry points intact.

Qew is a web-based UI that connects to a Hem server via MI6, enabling remote access from phones and other computers.

Qew's login page and app shell link to the same web app manifest. The manifest
and two launcher icons are public static assets so Android can install or update
the app without a Qew session. Both PNG sizes are rendered from `qew-icon.svg`,
a fixed portrait with padding for Android's icon mask. The smaller PNG also
serves as the favicon and notification icon. The start URL goes through the existing login
gate. The Web Push service worker only handles notifications and click routing;
it does not intercept requests or cache content.

On authenticated deployments, Qew persists its VAPID identity and per-device
subscriptions in `qew_push.json` alongside its session secret (mode 0600). A
password or session-secret change invalidates subscriptions. The existing cookie
and CSRF checks protect registration and removal. Outbound delivery accepts only
Chrome FCM subscription URLs and does not follow redirects. Push payloads are
encrypted and contain only the notification kind and the conversation ID for
click routing; no names, attention reasons, or conversation content are sent.
While subscribed devices exist, Qew compares successful structured Hem dashboard
snapshots every 15 seconds, baselining the initial snapshot without sending it.
This is a best-effort observer, not a durable delivery queue; withdrawals from the
push provider (404/410) remove the expired device.

### Project Structure

```
qew/
├── go.mod
├── cmd/qew/main.go         # Entry point: SSH key gen, MI6 connect, HTTP server
└── pkg/web/
    ├── server.go            # HTTP server (API proxy, WebSocket, embedded static files)
    ├── passkey.go           # WebAuthn credential JSON store + qewUser (webauthn.User)
    ├── webauthn_handlers.go # Passkey register/login/manage HTTP handlers
    ├── mi6.go               # MI6 client transport (persistent connection, auto-reconnect)
    └── static/              # Embedded web frontend (HTML, CSS, JS)
        ├── index.html       # Dashboard and chat UI (dark theme)
        └── app.js           # Frontend logic (dashboard polling, chat, API calls)
```

### Key Technical Decisions

1. **MI6 transport**: Connects to Hem server via MI6 control channel, using the same JSON request/response protocol as the Unix socket. Auto-reconnects with backoff on connection loss.

2. **SSH key management**: Auto-generates ECDSA key on first run (`~/.config/james/qew/qew_ecdsa`). Use `--show-public-key` to export for MI6 authorized_keys.

3. **API proxy**: HTTP `POST /api` proxies JSON requests to Hem via MI6. WebSocket at `/ws` provides real-time updates.

4. **Static embedding**: Web frontend is embedded at build time via `embed.FS`, making Qew a single binary with no external dependencies.

5. **Polling**: Dashboard polls every 5s, chat polls every 3s, matching the TUI behavior.

6. **Chat features**: Chat view fetches session status and schedules alongside history. Shows "working..." indicator when session is active, queued message labels for optimistic sends, and pending schedule times. Chat and diff-review sends share response validation: an HTTP-successful Hem error still throws before any optimistic queued entry or draft/comment cleanup. Chat drafts are cleared only after acceptance, without overwriting newer input or updating another session after navigation.

7. **Client-side notifications**: Dashboard/chat metadata supplies durable attention requests; revision-deduplicated delivery uses the existing bundled WAV audio, slide-in pop-over and browser notification. Reading does not dismiss the persistent banner. Sound can be toggled via a header button.

8. **Passkeys (WebAuthn)**: Additive passwordless auth layered on top of the existing password (`github.com/go-webauthn/webauthn`). The password bootstraps the first enrollment and remains a fallback, sidestepping the chicken-and-egg of having no accounts. A new `passkey.go` holds a JSON credential store (`~/.config/james/qew/qew_passkeys.json`, 0600, atomic write, mutex-guarded) and a `qewUser` implementing `webauthn.User` for the single fixed `qew` user (multiple credentials allowed). `webauthn_handlers.go` builds a **per-request** `*webauthn.WebAuthn` from the `Host` header (RP ID = host w/o port; origin from `X-Forwarded-Proto`+host, so it works behind a TLS-terminating proxy like Caddy) — no RP-ID flag. Register endpoints sit behind `requireAuth` (password session); login endpoints are public but reuse the password login's per-IP rate limiter. Begin/finish ceremonies are linked by a 5-minute single-use temporary cookie (`qew_wa`) keying an in-memory challenge map (lazily swept). On a successful assertion the handler updates the stored sign counter and issues the *same* `makeToken`/`sessionCookie` session as a password login — none of the sliding-window/CSRF/WS-deadline logic changes. The login page (server-rendered) gets a "Sign in with a passkey" button; the app header gets a 🔑 dialog to register/list/remove credentials. Reuses the existing `X-Requested-With: QewClient` CSRF guard.

9. **File/screenshot attachments**: Qew lets the user attach files to a prompt via a 📎 button, paste (`clipboardData.files`), or drag-and-drop onto the chat pane. Files are staged client-side as base64 (10MB/file cap enforced in the browser) and shown as removable chips (image thumbnail via `URL.createObjectURL`, otherwise a 📄 icon) above the input. **Upload-on-send** (not on-attach): when the message is sent, each staged file is relayed via `upload attachment --session-id ID --name NAME --content BASE64`; Hem forwards it to the session's moneypenny `save_attachment`, which writes it to `<sessionDir>/attachments/<uuid>-<sanitized-name>` (outside the working dir, 0700, basename-sanitized to block traversal, 10MB cap) and returns the resolved absolute path. The collected paths are then passed to `continue session --attachment PATH …` alongside the prompt. Removing a chip is purely client-side, so no orphan files are created. **Agent ingestion**: `buildCopilotArgs` uses a case-insensitive extension allowlist matching Copilot's native image/document types for repeated `--attachment <path>` flags. Other files (including ZIPs, text and unknown extensions) receive `--add-dir` access to deduplicated parent directories via the existing `attachmentDirs` helper; passing them as native attachments would make Copilot exit before starting. Claude uses directory access for every attachment. Absolute paths are appended handler-side as a `[Attached files: …]` prompt addendum so the persisted user turn matches what the agent sees. Archives remain intact, with no automatic extraction or change to upload limits. Attachments are **idle-only** for v1 (blocked while the agent is working). This required raising the **MI6 `MaxMessageSize` from 1MB to 15MB** (`mi6/pkg/protocol/codec.go`) since a 10MB file is ~13.3MB base64 and MI6 has no transport-level chunking; the line-scanner token buffers on the receiving paths (`moneypenny/cmd/moneypenny/main.go` runStdio, `hem/pkg/server/server.go` handleConn) were raised from 1MB to 16MB to match (other scanners on the path were already 16MB; the MI6 frame ceiling auto-scales from the constant). Image thumbnails in the transcript history are a deferred follow-up — for now the filenames appear via the prompt addendum. **Optimistic-send reconciliation (v1.48.2)**: the queued `[Queued]` bubble is reconciled against the real server turn by matching text, but an attachment send persists as `<prompt>\n\n[Attached files: …]` on the server while the optimistic copy shows a `📎×N` display badge — so exact-equality matching left a permanent duplicate. Queued messages now carry a `core` field (the base prompt without the badge); reconciliation matches a server turn when it equals the display text, equals `core`, or starts with `core + "\n\n[Attached files:"`, mirroring `attachmentPromptAddendum` in `moneypenny/pkg/handler/handler.go`.

## Docker Deployment

A combined `Dockerfile` at the project root builds both Hem and Qew into a single `james` image. The entrypoint starts Hem server in the background, waits for its Unix socket, then starts Qew in the foreground connected via that socket.

### Build
- Two builder stages: `hem-builder` (CGO_ENABLED=1, needs `gcc`/`musl-dev` for SQLite) and `qew-builder` (CGO_ENABLED=0).
- Final image is `alpine:3.20` with both binaries.
- Pipeline: `.build/james.ini` triggers on `hem/`, `qew/`, or `VERSION` changes on main.
- `.build/james-build.sh` — builds the `james` Docker image.

### Runtime
- **Entrypoint** (`docker/entrypoint.sh`): Prints both Hem and Qew SSH public keys (for MI6 `authorized_keys`), starts `hem server` in background, then `qew` in foreground.
- **Env vars**: `HEM_MI6_URL` (MI6 address for Hem control channel), `MI6_SERVER_FINGERPRINT` (required SHA-256 relay-server key pin when `HEM_MI6_URL` is set), `QEW_PASSWORD` (required for the container's authenticated Qew web UI), `LISTEN` (default `:8077`).
- **Authentication safety**: The Docker entrypoint refuses to start when `QEW_PASSWORD` is unset; it never implicitly enables unauthenticated mode. For local development, run Qew directly with `--development --listen 127.0.0.1:8077`. The `--development` flag is restricted to loopback addresses.
- **Volume**: `JAMES_CONFIG_PATH` mounted to `/root/.config/james` (persists SQLite DB, SSH keys).
- **Port**: 8077 (configurable via `QEW_PORT` env var in deploy script).

### Deploy
- `.build/james-deploy.sh` — requires `HEM_MI6_URL` and `JAMES_CONFIG_PATH`. Optional: `QEW_PASSWORD`, `QEW_PORT`. Stops existing container, creates new one.

## Moneypenny Auto-Update

Moneypenny can self-update from GitHub releases (`--auto-update` flag).
Hem also exposes a remote `force update` command. It uses the same signed
release verification and restart path but deliberately bypasses the
all-sessions-idle gate for operator recovery of a stuck daemon.
The trigger uses the independent diagnostics worker and is available with
periodic auto-update disabled. A force request escalates an existing update
cycle (including one already waiting for idle), rather than competing with
its download/install. Duplicate force requests coalesce until that cycle ends.
Update status remains available for manual cycles when the timer is disabled.

1. **Architecture**: Self-contained in `moneypenny/pkg/updater/` — no dependency on hem. The updater implements `SessionChecker` interface against the handler, which queries the store for session statuses.
2. **Version comparison**: Simple semver (major.minor.patch) string comparison. The `v` prefix from tags is stripped.
3. **Binary swap**: Uses rename-based atomic swap with `.old` backup. Falls back to copy if cross-device. Platform-specific re-exec: Unix uses `syscall.Exec` (in-place replacement), Windows spawns new process and exits.
4. **Idle gating**: Update waits indefinitely for all sessions to leave `working` state. No timeout — conservative approach to avoid disrupting active agent work.
5. **MI6 resilience**: After re-exec, moneypenny's MI6 reconnect loop naturally re-establishes the connection. FIFO mode recreates pipes on startup. Sessions survive in SQLite.
6. **Companion binaries (v1.78.0)**: The coordinated release set includes `mi6-client`, `hem`, and `gadgets` alongside Moneypenny (plus the Windows update helper where applicable). `gadgets` is installed even on upgrade from a version that did not ship it, not merely replaced if already present. The daemon uses `mi6-client` for remote routing; agents use `gadgets` for scoped tools.
7. **Observability**: `update_status` protocol method exposes current state (checking/downloading/staged/waiting_idle/etc.) to hem and TUI.
8. **Standalone force update**: `moneypenny force-update` constructs the
   updater without the daemon handler, store, or transport, then performs the
   signed GitHub check, download, and binary installation directly. Unix
   binaries are atomically replaced and the command exits; Windows delegates
   replacement to the staged update helper after the command releases its
   executable lock.
   The helper defaults omitted `restart` fields to true for plans written by
   older daemons, preserving automatic restarts during upgrade to this release.

Qew dashboard completion captures the original target, then advances selection
using the current visible `dashEntries` order before sending the mutation.
Selection is stored by session ID, so completion-driven regrouping does not
keep focus on the completed row or substitute the row at its old index.
The last row falls back to its predecessor; a sole row clears selection.
The existing completion and rendering paths are reused.

## OpenCode Agent Integration

The Moneypenny Docker image installs both OpenCode and Claude Code. Its
entrypoint generates OpenCode's Azure configuration from `AZURE_API_KEY` and
`AZURE_RESOURCE_NAME` with owner-only permissions, selecting
`azure/GPT-5.6-luna` as the primary and small model. The config is ephemeral
and regenerated on restart; the `/data/opencode` directory is linked to
OpenCode's user data directory so session IDs can be resumed after an image
replacement. The deployment script forwards the Azure variables and the
required MI6 server fingerprint. Hem, not the image, selects the agent for
new sessions: its server-wide default can be set to `opencode`, or sessions can
explicitly select it; existing Claude sessions continue to use Claude.

OpenCode is a third Moneypenny agent backend alongside Claude Code and GitHub
Copilot. It runs as `opencode run --format json` and emits NDJSON activity
events. Unlike the other backends, OpenCode generates its own `ses_...`
session ID; the runner extracts that ID from the stream and persists it in
`sessions.agent_session_id` before a subsequent continuation or custom
compaction. New OpenCode runs therefore omit `--session`, while resumed runs
pass the stored ID with `--session`. On resume, the runner probes the CLI major
version. For v1 it queries the session's `directory` through `opencode db` and
passes `--dir`. For v2 it reads `data.location.directory` from
`opencode api session.get` and sets the process working directory. V2 also
uses `provider/model#effort` in place of `--variant`. OpenCode can otherwise persist a completed answer while its CLI
event subscription emits nothing and never exits when the James working path
differs from the directory bound to the original session. A missing session
enters the existing lost-session recovery; other lookup errors fail as setup
errors without logging metadata or process output.
Resumption retains the OpenCode session's original directory even if the
James session path was later edited; migrating work to a different directory
requires a fresh agent-side session.

OpenCode's unresolved agent session ID remains empty in the store; legacy
James-UUID placeholders are cleared on migration. A resumed run without an
OpenCode ID enters lost-session recovery, including after an interrupted first
run. The fresh recovery run's generated ID is persisted for later continuations.

Moneypenny queries Copilot's headless stdio `models.list` RPC for selectable
model IDs and display names. This replaces the older prompt and debug-log
parsers. Discovery does not create an agent conversation or run inference.
A failed catalog query leaves the last successful cache intact.

Qew first reads Hem's cached model list and, on an empty cold-cache response,
requests a synchronous `list-models --refresh`; this fills its create, edit,
and chat pickers on the first open rather than requiring another visit after
the asynchronous warmup. Failures are surfaced in the picker without
discarding a session's existing model.

OpenCode model identifiers retain the CLI's `provider/model` form and are
discovered with `opencode models`. James maps effort to OpenCode's
provider-specific `--variant`, yolo to `--auto`, and uploads to repeated
`--file`. OpenCode loads James' configured system instructions (including traits,
gadgets and memory) through its native `instructions` config, not a prefix on
each user message. The runner refreshes a private `opencode-instructions.md` in
the James session directory on every invocation, including resumes and fresh
lost-session recovery. An absolute file path in `OPENCODE_CONFIG_CONTENT`
preserves the working directory and normal project/global instruction discovery.
Existing inline JSON config and instruction entries are preserved; invalid
inline JSON or instruction arrays and file-write failures reject the run rather
than silently dropping rules. One-shot runs use isolated temporary instruction
files, cleaned up after completion or failure, without overwriting live-session
instructions. Native system context still includes the rules on model requests;
this avoids accumulating repeated copies as user turns, not all input-token cost.
Old instruction-prefixed history is not rewritten. Memory access and injection are controlled
by the session's Memory capability, not yolo mode. It uses the same local
gadgets/SQLite path as the other adapters; OpenCode's native permission and deny
rules still determine whether it can execute the client.
OpenCode's noninteractive CLI emits finished text/tool parts, not partial
updates; `--thinking` includes completed reasoning, and a `step_start`
activity marker plus a periodic waiting indicator make silent runs visible.
The CLI can hang after emitting a terminal `step_finish` while awaiting a
separate idle event. Moneypenny gives it five seconds to exit normally, then
ends only that process and accepts the already-emitted terminal reply. When
a run has no output for 30 seconds, it attempts `opencode export` with a
10-second timeout and an 8 MiB output limit. Only an assistant message
linked to a user message created during this invocation and marked finished
with reason `stop` qualifies as a completed reply, provided no later assistant
message for that user is still in progress; the same check handles
successful CLI exits that lost their final text event. Incomplete tool work
and old replies cannot trigger recovery. The export stays in memory, and
the daemon logs only the recovery source, never transcript contents. OpenCode
1.18.31 can truncate large exports to 64 KiB, so this is a best-effort fallback,
not a substitute for correctly routing the live event stream. A
normally completed OpenCode run with no reply is an explicit failure.
Each `step_finish.part.cost` is accumulated in Moneypenny's SQLite session row
and returned as `opencode_cost` in session details for Qew's conversation
header. The stored value is provider-reported USD, not an estimate.

## Bounded operational reads

Moneypenny schedule listing is a paginated, status-filtered query with a
bounded default and hard maximum. Chat views request pending summaries, while
schedule editing uses direct ID lookup. Conversation reads never honor an
unbounded wire request: they use bounded turn pages and a response byte budget
to prevent large sessions from materializing runaway response payloads.

## Versioning

Single `VERSION` file at project root. Injected at compile time via `-ldflags "-X main.Version=..."`. All components (mi6, moneypenny, hem, qew, gadgets) share the same version. Semver format; the gadgets platform ships as the minor feature release v1.78.0.

## Recoverable Qew push stream

The existing Hem broadcast path remains a hint channel rather than a second
transcript. Qew's authenticated WebSocket consumes those hints and refreshes
only the active dashboard or session lane; the HTTP API remains the authoritative
read path and is polled even while the socket is healthy. The WebSocket
writer owns its outbound channel lifecycle, so a browser close cannot race a
broadcast producer into a send-on-closed-channel panic. Browser heartbeats are
handled locally by Qew and do not enter the Hem dispatcher. Conversation
responses now expose the persisted turn ID, preserving identity across
reconnect and re-read. WebSocket connection callbacks are generation-guarded
so an older socket cannot stop polling or mutate state after a newer reconnect.
The outbound writer exits on the connection's done signal rather than waiting
on an unclosed channel, preventing one blocked goroutine per disconnected tab.
Each MI6 WebSocket subscriber has a connection-scoped monotonic identity and an
idempotent unsubscribe operation. Qew applies a 90-second read lease refreshed
by browser heartbeats and a 10-second write deadline; this bounds abandoned
connections and slow consumers without adding a transcript journal. Socket
close triggers an immediate authoritative HTTP resync before bounded polling
continues, and reconnect performs the same resync.
Moneypenny notifications retain their top-level session ID and event type
through Qew's MI6 response adapter. This is required for browser-side routing:
the notification payload describes a turn, while its owning session is carried
by the envelope. Preserving those fields is necessary but not sufficient:
Hem's current per-request Moneypenny MI6 transport skips notifications and exits
after its correlated response. It does not forward daemon events to Hem's
control channel. Unix-socket Qew also has no upstream broadcast subscription.
Until end-to-end notification forwarding and loss recovery exist, browser
socket health must never disable polling. Active-chat polling remains at 3s,
dashboard polling at 5s, with push hints as additional triggers.
Each browser refresh lane shares one in-flight promise across ticks and hints.
A chat navigation generation rejects stale results and triggers a follow-up
read of the newly selected chat. Optional-panel failures retain cached data.

## Bounded event forwarding foundation (v1.90.0)

The Hem client manager owns a single reconnecting MI6 connection for each
registered Moneypenny. Its reader is the sole classifier for that connection:
matching `response` envelopes complete pending requests, while only
`notification` envelopes reach bounded subscribers. Unknown responses and
foreign request envelopes are never broadcast. A compatibility path retains
the legacy one-shot MI6 request behavior for callers that do not opt into the
manager-owned persistent client, preserving FIFO and existing CLI/TUI paths.

Hem's event broker fans out small invalidation hints with bounded per-subscriber
queues. The Unix server exposes an acknowledgement followed by a hint stream;
the MI6 control path carries the same hints. Qew uses a dedicated subscription
connection and keeps its existing polling lanes as the authoritative resync
after reconnect or queue overflow. Subscribers are removed idempotently and
their channels are closed exactly once.

Moneypenny notification writers retain synchronous `Send` compatibility, while
agent, scheduler, handler, and store post-commit paths use bounded asynchronous
delivery. Queue overflow is observable to the caller and intentionally drops
ephemeral hints rather than transcript data. Network delivery is not performed
inside SQLite transactions and accepted agent/scheduler execution does not
depend on relay or browser lifetime.

## Leased session watches (v1.94.0)

The existing bounded hint path now has a lifecycle-only watch protocol. Qew
assigns each authenticated WebSocket a connection ID and monotonically unique
epoch, aggregates consumers by session, and sends one upstream watch while the
aggregate has consumers. Hem and Moneypenny validate the same
`watch_id`/connection/epoch tuple, renew leases at 20 seconds, and expire them
after 60 seconds. Close and unsubscribe are idempotent at every hop; socket
close, auth/session expiry, read/write failure, missed heartbeat, and
navigation release Qew local state without relying on successful delivery of an
unsubscribe. Hem and Moneypenny converge on transport loss through lease
expiry. Reconnects get a new epoch, so stale A-B-A events and renewals cannot
revive current state.

An upstream renewal loop runs only for non-empty downstream aggregates and
stops at expiry. Watches are invalidation hints only: polling remains the
authoritative read path, and agent execution, scheduler dispatch, SQLite
transactions, and persisted output do not depend on watch or socket lifetime.
The existing authentication and WebSocket Origin checks are unchanged.

### Subprocess disconnect acceptance (v1.95.0)

The deterministic acceptance suite now exercises the daemon through a built
Moneypenny child process, including open/renew/close, duplicate close, clean
stdin disconnect, abrupt process termination, and restart with a fresh epoch.
Hem and Qew acceptance tests cover the corresponding abrupt connection cleanup,
shared-session aggregate lifetime, final-consumer unwatch, lease expiry,
overflow/resync markers, and idempotent shutdown. These tests deliberately use
local process and in-memory transports only; they do not require MI6
credentials or an external network. The process-boundary checks validate
lifecycle cleanup, not durable state: watch leases remain optional hints and
never own agent, scheduler, SQLite, or persisted-output lifetime.
### Qew dashboard failure handling

The session-list shortcut palette bypasses generic modal keyboard suppression
and reuses the dashboard action dispatch rather than maintaining a second key
map. Recognized keys dismiss it before dispatch; unknown or modified keys leave
it open. Closing that palette or completing the project filter explicitly
focuses `#dash-content` with `preventScroll`, preserving selected-session Enter
behavior without overriding normal toolbar-button activation.

Moneypenny's `list_sessions` metadata includes the configured model alongside
the agent. Hem carries both through its cached dashboard rows, appending the
model after the existing columns so older row consumers retain their indexes.
The TUI and Qew render the stored model beside the agent only when set. Qew's
row content signature includes the model so editing a session updates its
existing dashboard row without rebuilding the entire list.

The Qew dashboard treats its last successful response as the visible snapshot.
Transient HTTP or transport failures do not replace that snapshot with an error
view; the shared connection indicator communicates the degraded state. An error
view is used only before the first successful dashboard response.

## Compaction and distillation safety hardening (v1.92.0)

Moneypenny claims an idle session with an atomic `UPDATE ... WHERE status =
'idle'` before starting manual compaction or distillation. The agent Runner
rejects a second process for the same James session and only removes its
process/activity entry if it still owns that entry.

Custom compaction is a two-phase handoff. Distillation runs without persisting
ephemeral reasoning; a fresh underlying session is run first, and a successful
run is published by one SQLite transaction that updates the underlying session
id/context baseline and writes the compaction marker and handoff summary.
Failures leave the prior resumable session metadata intact. The bootstrap is a
reduced-capability, prompt-disciplined run: it uses Yolo=false and omits
attachments, routing, ready markers, and memory/tool instruction preparation,
but retains the normal project environment; it is not a process sandbox.
For Copilot, the resumed summary run is prompted to read `todos` and `todo_deps`
through its native `sql` tool, independently of James Memory permissions.
Only the handoff text carries the todo state forward; compaction does not copy
or seed Copilot's session database.

Qew requests native todos through `activity session --todos`, at most once
every two seconds per open chat while working, using the existing push-triggered
refresh and polling fallback. Moneypenny only reads for working Copilot/OpenCode
sessions, opens SQLite read-only with a short deadline, and returns bounded task
text and status. Copilot uses the tracked provider session ID and its effective
`COPILOT_HOME`; OpenCode resolves its database through `opencode db path` and
filters by provider session ID, including an ID learned during the first turn.
Windows drive paths use `file:///C:/...` so SQLite treats the drive as part of
the path, not the URI authority.
An unavailable todo snapshot is reported separately from activity or history
failure. No provider task data is written to James storage.
Qew hides snapshots with only done or cancelled items unless the snapshot is
truncated. Provider tasks are session-scoped, so unfinished work remains visible
across turns rather than being treated as stale.

Qew persists one thought display mode. Compact and Full render stored thoughts
only for a working session, after the latest prompt, reply, or compaction marker
(including the latest scheduled prompt itself). Historic also renders previous
stored thoughts; the live activity buffer does not provide history. `renderChat`
appends optimistic queued prompts after the live activity or working indicator,
without changing transcript reconciliation.
Distillation uses bounded turn-aligned transcript chunks and computes its
snapshot watermark from distillable source turns only, so appended outcome
turns do not move a retry to a new snapshot. A newly appended source turn does
start a new snapshot. Each formatted distillation prompt is bounded by the
64 KiB cap, including wrapper text and UTF-8 payload bytes. Durable
completed/partial outcome turns let operators see exactly where a retry
stopped.

## Persisted custom-compaction threshold (v1.93.0)

The Moneypenny session store owns the single authoritative
`compaction_threshold_tokens` absolute token count. The shared envelope package
defines context-tier defaults (150,000 normally and 800,000 only for explicit
`long_context`) and inclusive safe bounds (10,000–900,000), and the handler
validates create, update, and import requests before they reach SQLite. The
schema migration adds the column with a default of 150,000, then updates
existing `long_context` rows to 800,000 only during the one-time column
addition; repeated startup does not overwrite persisted values.

Hem's create, update, copy, show, protocol, and TUI paths carry the same
optional value; Qew's create/copy and edit forms reuse the existing modal
patterns and hide/disable the numeric control for `agent` mode. Untouched
default-derived controls follow context-tier changes, while edited values are
preserved. The Hem and Qew UI adapters display thousands of tokens and
multiply by 1,000 when producing the absolute-token CLI argument; storage,
protocol payloads, and CLI semantics remain absolute tokens. Session details
always return the effective value, including for
legacy records. Only `custom` mode consults the value:
`shouldCompact` compares measured context tokens with
`compaction_threshold_tokens`, while `agent` mode remains entirely delegated to
the underlying agent.
# Communication refactor decisions

The event broker and leased watches remain invalidation-only; they do not
become a transcript journal. Push-first clients fetch an initial authoritative
snapshot, reconcile on a hint, and fall back to slow recovery polling only
when the connection/watch is unavailable, expired, overflowing, or legacy.
Qew additionally retries the active authoritative lane every second after a
failed backend read, including when its browser WebSocket has already
reconnected; this prevents a Qew restart from leaving the active conversation
stuck in a disconnected state while Hem is still reconnecting. `PUSH_FIRST` in
Qew and `pushFirstBehavior` in the Hem TUI are temporary compile-time gates
defaulting on; each has a complete legacy polling branch.

Background command gadgets are owned by Moneypenny rather than the agent CLI.
The session credential binds the request to the session, and each call rechecks
the session's current License to Kill setting. A no-shell child runs under a
one-hour timeout in the stored working directory; session-local private output
files are bounded to 4 MiB per stream. The job metadata is saved under the
per-session jobs directory, and in-memory cancellation tracks live children.
The store transaction inserts a completion prompt and conditionally claims an
idle session atomically; otherwise the active agent drains the callback from
its ordinary queue. A unique (session ID, job ID) callback receipt in the same
transaction makes restart retries idempotent even after the queue drains.
This prevents an idle/draining race and never interrupts the current turn.
On startup, stale running metadata becomes interrupted and terminal records
whose callback was missed are retried. Session deletion cancels jobs before removing
their files; daemon shutdown and the updater stop jobs before the SQLite
store closes. Callback enqueue/dispatch work participates in the command-job
wait group, including recovery callbacks. Shutdown fences new callback dispatch
under the job lock, joins admitted dispatches, then fences new asynchronous agent
runs under the run lock and cancels/joins existing runs before closing storage.
Tracking only the child command is insufficient: callback dispatch launches a
separate agent goroutine that may still write instructions or conversation turns.
Startup resets stale working sessions before recovering job
callbacks, so the callbacks can claim idle sessions. Terminal records are
cleaned up after 24 hours (hourly, on job interaction, or on restart),
with a hard 64-record per-session admission bound.

Copilot's streamed partial tool output feeds the shared live activity buffer,
which both Qew and the TUI render. Before insertion, Moneypenny recognizes only
the standard `{"success":...,"data":...}` gadget envelope and reduces it to a
short semantic activity label. This prevents large memory/agent-list payloads
from appearing as raw JSON while preserving ordinary shell output and
non-gadget JSON, and retains explicit gadget failure text.

Moneypenny writes a concise error-level record for every agent-run failure
regardless of verbose logging. It includes only session identity, agent type,
and the first error line; raw stderr, provider output, prompts, attachments,
and streamed events are deliberately excluded from logs. OpenCode's JSON error
events can carry a reason in `error.data.message`, which is classified in
memory rather than written verbatim. A typed, content-free failure includes
the process exit cause, category, allowlisted error name, HTTP status, stream
event count and last known type, stderr byte count, resume flag, and presence
of an agent-side session ID. This also preserves typed session-not-found
recovery without parsing the provider's raw message from logs. OpenCode stderr
is bounded and captured without forwarding to daemon stderr; its command
arguments and malformed event lines are likewise omitted from verbose logs.
For rate limits, the existing conversation system note can also show a retry
duration parsed from OpenCode's structured response headers. Only the
validated duration is surfaced, not the headers or the provider message.

The `.build/moneypenny.ini` main-branch filter includes `VERSION` as well as
`moneypenny/`, `mi6/`, `gadgets/`, and its own build/deploy configuration.
The Docker image embeds the VERSION build argument and builds all three
components, so each of those inputs must trigger an image rebuild and container
replacement. Tag events are excluded; Gitomatic's second-resolution event
names can collide when multiple refs are pushed together, so publish main and
tags in separate events.

Moneypenny's `client_operations` table is the durable idempotency boundary for
prompt/continue. The session and operation ID are the key, and a SHA-256
digest over prompt/attachments/model/effort/context prevents materially
different retries while ignoring source-only routing metadata. Lifecycle
transitions are `accepted`, `running`, `queued`, `completed`, and `failed`;
CAS transitions let a retry repair accepted/failed work without replaying a
running or completed operation. This covers prompt/continue side effects only,
not scheduling, and is lifecycle state rather than a second transcript journal.
Queue draining preserves this boundary: legacy prompts with an empty operation
ID may retain override-group batching, but every operation-ID prompt is its own
execution group and transitions queued -> running -> completed/failed
individually. A unique session/operation queue index makes concurrent retries
converge on one queued row; an accepted retry repairs an already-persisted
queue row after a crash window instead of creating a duplicate.

Hem readiness now uses an explicit visible watermark. Passive history,
reconcile, and push reads do not mutate readiness. `ack session` records the
caller-supplied rendered revision/generation and clears Ready only for a
monotonic generation/revision; lower generations or revisions are ignored.

Moneypenny persists `result_revision` after successful output persistence,
before queue draining releases execution to idle. The marker references the
transcript revision, not later status/usage/metadata changes, so a rendered
result remains reviewed. Empty final replies can still surface unseen tool/
intermediate output. Auxiliary compaction and opt-out scheduled runs do not
publish result markers; queue and compaction continuation preserve that policy.
Agent-originated continuations (identified by `source_session_id`) and callback
turns also suppress result markers. Hem delivery preserves `reviewed` rather
than marking these messages unread. Queued groups suppress readiness only when
every prompt is background work; human prompts still publish results. This
preserves prior unread results and does not change durable attention or failure
handling.
`list_sessions` carries the marker and generation to Hem. Cache refresh and
sync process new main-session markers atomically against visible watermarks,
persisting the processed result revision/generation and clearing `reviewed`
only for an unseen result. Subsessions and completed sessions are excluded.
Processing also advances the acknowledgement fence, so a delayed ack of the
working transcript cannot clear a newer result. Duplicate/stale snapshots do
not reopen a reviewed result. Synchronous CLI results record their consumed
transcript watermark. Existing Ready/unread projection puts idle main-agent
results into Needs you without manufacturing durable attention or an urgent
notification; no new Qew/TUI component is required.
