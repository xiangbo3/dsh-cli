# Threat model: dsh-cli
<!-- threat-model-format: 1 -->

## System
dsh-cli is a single Go binary terminal client for the DeepSeek Harness web server (`dsh web`). It ships the CLI/TUI only; the server is a separate project. It consumes its server over unary HTTP RPC (`/api/...`), a WebSocket downlink (`/api/events.mux`, `/api/events.host`, `/api/remote.mux`), and a launch-token/cookie exchange; it can also auto-start a loopback `dsh web` child. The operator runs it under their own account against a server they choose (default `http://127.0.0.1:3080`). Typical deployment is one operator and their own personal server, not exposed to the internet through this binary (assumed). Not shipped: `*_test.go`, `functional/`, `internal/webhost/testdata/`, `smoke.sh`, `.gocache/.gotmp/.gomodcache`, `img/`.

## Principals
- P1 DSH web server (whoever answers at the configured base URL): Controls every downlink frame and unary response body, the 401 gate page, and the exchange Set-Cookie. On the default loopback base this is any local process that binds the port first. Trusted for: nothing client-side.
- P2 Launch environment and local processes: Controls env vars (`DSH_URL`, `DSH_TOKEN`, `DSH_LAUNCH_TOKEN`, `DSH_CA`, `DSH_INSECURE`, `DSH_BIN`, `DSH_CLI_HOME`, `DSH_LOCALES`, `DSH_NO_AUTOSTART`, `DSH_MSG_DBG`, `TERM`, `NO_COLOR`, `WAYLAND_DISPLAY`, `XDG_SESSION_TYPE`, `LC_*`), `PATH` resolution of `dsh`/`lsof`/`pkill`/clipboard tools, and the system clipboard content (pasted into prompts). Set by the operator or their shell (assumed).
- P3 Stored local data (`~/.dsh-cli`: `config.json`, `locales/*.json`, `baseline-cache.json`, `usage.json`): user-editable between boots; read as input at every start. Controls URL, token/cookie, language, cached roster rows.
- P4 Interactive operator (keyboard, mouse, pasted text, flags, piped stdin): Controls prompt text, slash commands, and approval/question answers. Trusted for: everything the client sends to the host.

## Assets
- A1 The operator's eyes and the terminal's state: what the TUI renders and the pipes emit is host-controlled text; forged ANSI/screen content misleads the operator.
- A2 The approval decision: allow/reject sent by the operator is the authority under which the agent runs tools on the server.
- A3 Credentials: the launch token and session cookie in `config.json`, the `DSH_TOKEN` bearer, tokens visible in `webhost-<port>.log`.
- A4 Prompt content and transcripts in transit (plain http off loopback carries them unencrypted — warned by `oneoff.Opts.Fill`).
- A5 The client process and the data directory (crash, unbounded memory, clobbered local files).

## Wanted
- W1 Terminal injection: a host-controlled string whose ANSI/control bytes survive to the tty or to stdout/stderr of a pipe (W1 also covers OSC 52 and clipboard writes). Where: S1, S2, S3, S4, S5. Why: the renderer writes to the same terminal the escape consumers interpret, and the operator judges output by what they see. (assumed)
- W2 Approval spoofing: a server-controlled (or port-squatting, for the loopback default) frame sequence that shows a misleading tool name/args, joins ids across sessions, or answers the wrong pending interaction. Where: S1, S2, S3. Why: the operator's allow is the security gate for tool execution on the host. (assumed)
- W3 Credential exposure: the launch token or session cookie written world-readable, sent to a base other than the configured one, or leaked into a log or an error string. Where: S2, S5, S6. Why: the cookie authenticates the whole agent account. (assumed)
- W4 State-engine abuse: downlink/unary payloads that grow folded state or channel queues beyond their bounds (memory DoS of the client by its own server). Where: S1, S2, S5. Why: long-lived TUI sessions are the normal mode. (assumed)
- W5 Cookie/redirect confusion: a cookie minted for one base replayed against another, or a redirect replaying the prompt body/token to a different target. Where: S2. Why: silent cross-base credential shipping. (assumed)
- W6 Uncontrolled process actions: the auto-start path executing or killing the wrong process (PATH-hijacked `dsh`, an over-broad kill of a port listener). Where: S6. Why: these are the only places dsh-cli runs or signals local processes. (assumed)

## Not wanted
- (empty — no owner-stated exclusions found in the repository; SECURITY.md does not exist)

## Validation
- V1 A finding names the principal, the exact wire input (endpoint, frame `type`, file, or env var), and the decode-to-sink path with file and symbol for each step, read in the code.
- V2 Check regressions with `make check` (vet + `go test -race ./...` + build + hermetic end-to-end `make test-func`, which drives the binary against the fake server in `functional/fakehost.go`); `make smoke` is the live end-to-end against `http://127.0.0.1:3080`.
- V3 An injection finding (W1) shows bytes the terminal would actually interpret surviving at a named site, and demonstrates that the `textutil` strip (G1) is absent there; `internal/textutil/textutil_test.go` is the sanitizer's unit home.
- V4 A credential finding (W3) shows the writer/reader symbol, the file mode, or the request header/query that carries the secret.

## Surfaces
### S1 Downlink WebSocket (server → client frames)
- paths: `internal/client/downlink.go`, `internal/client/muxstream.go`, `internal/protocol/frames.go`, `internal/protocol/envelope.go`, `internal/protocol/events.go`, `internal/app/app.go`, `internal/core/store.go`, `internal/core/fold.go`
- reached by: P1
- input: every WS text message: the four-quadrant envelope (`type`/`rpcId`/`payload`), session events, approval/question requested/resolved, queue/jobs/projection frames, host frames, and the `$events` waterfall that carries answerable event ids.
- invariants:
  - I1 Only a `server-request` envelope with parseable JSON is dispatched; bad JSON, other quadrants, and unknown `Kind`s are dropped. Enforced: `internal/protocol/frames.go` `DecodeDownlink`; `internal/app/app.go` `handleFrame` (closed `switch` over `protocol.F*` constants).
  - I2 Every socket read is bounded at 4 MiB per frame, and each read carries a deadline that a dead peer trips. Enforced: `internal/client/downlink.go` `Stream.dial` (`SetReadLimit(4 << 20)`), `Stream.reader`; `internal/client/rpc.go` `peekFollow`.
  - I3 An approval is surfaced only after both halves join — the approval id from the session log and the answerable eventId from the `$events` waterfall — on (session, tool, callId); sides older than the epoch are dropped. Enforced: `internal/client/conn.go` `ApprovalAsked`/`ApprovalWaterfall`/`StaleApprovals`; `internal/client/muxstream.go` `muxLoop`.
  - I4 Host-provided text (titles, tool names/args, notices, jobs, goals, question fields) passes a control/ANSI strip before entering store state. Enforced: `internal/core/store.go` and `internal/core/fold.go` `textutil.StripTerminal`/`StripANSI` call sites; `internal/protocol/events.go`.
  - I5 Folded transcript growth is capped per session, and slow consumption drops frames and triggers a re-baseline instead of unbounded queueing. Gap merges dedup against the seqs already published as items. Enforced: `internal/core/store.go` `transcriptItemCap`/`TrimOlder`/`MergeTail`; `internal/client/downlink.go` `Stream.dispatch` (`dropWatch`), `internal/app/app.go` `pumpDrops`, `catchUpGap` (one in flight, aging id map).
  - I29 A parked question batch ends: one batch per session at a time (a re-ask retires the older park), and a turn cancel clears the session's parked questions and approvals — the new dialect publishes no question/resolved frame. Enforced: `internal/core/store.go` `QuestionRequested`/`QuestionsCleared`; `internal/app/app.go` `Cancel`.
  - I30 The `$events` answer token (clientId) lives only while its stream epoch lives: cleared on epoch death, settable only by the installed epoch; a respond against a dead generation fails visibly instead of settling locally. Enforced: `internal/client/conn.go` `ClearClientID`; `internal/client/muxstream.go` `muxLoop`/`emitEvents`.
- sinks: TUI rendering to the tty, approval popups the operator answers, usage.json accounting, toasts/notifications.

### S2 Unary HTTP RPC, gate detection, and credential exchange
- paths: `internal/client/rpc.go`, `internal/client/api.go`, `internal/client/translate.go`, `internal/client/conn.go`, `internal/client/hostversion.go`
- reached by: P1 (response bodies, 401 index bodies, Set-Cookie), P4/P2 (request contents and transport env)
- input: JSON envelopes from `POST /api/<endpoint>`; index 401 body (dialect gate marker); 303 `Set-Cookie` of the `/?token=<launch>` exchange; `/api/respond` receipt; `DSH_TOKEN`/`DSH_CA`/`DSH_INSECURE` (P2).
- invariants:
  - I6 Every unary and respond body is read through a 16 MiB `io.LimitReader`, and the probe/exchange bodies through smaller caps (16 KiB / 1 KiB). Enforced: `internal/client/rpc.go` `maxBody`, `post`, `respondOld`; `internal/client/conn.go` `Detect` (`GateProbeBytes`), `Exchange`.
  - I7 A held cookie is kept only if the exchange's Set-Cookie name starts with `dsh-auth-`, and is re-applied only when its recorded base equals the client base. Enforced: `internal/client/conn.go` `firstAuthCookie`; `internal/app/app.go` `wireAuth` (`TrimBase(c.CookieFor)` comparison).
  - I8 The launch token leaves the process only as the single escaped query parameter of the index exchange; redirects are not followed (neither for the mint nor for an RPC POST, which would replay the prompt body). Enforced: `internal/client/conn.go` `Exchange`; `internal/client/rpc.go` `New` `CheckRedirect`.
  - I9 The dialect is pinned from the probe's HTTP status (200 → legacy; 401 with a gate marker → gated; 401 bare → bearer-gated legacy; every other status → legacy); a 404 boot window or transport error never pins; the pin is never reset once it names the gated wire, while the legacy value doubles as "undetected" and is re-probed per call. Enforced: `internal/client/conn.go` `Detect`, `IsGatedBody`; `internal/client/rpc.go` `call`.
  - I27 A stored launch token is bound to the base that printed it (`TokenFor`, mirroring the cookie's `CookieFor` gate) and is withheld from — and re-stamped for — any other base. Enforced: `internal/app/app.go` `StoredToken`/`wireAuth`; `internal/config/config.go`.
  - I28 Both answer channels verify the host's accept receipt: `respondOld` reads `{accepted,reason}` from the `/api/respond` ack, `respondNew` from the `$events/result` value; a rejected answer keeps the popup pending. Enforced: `internal/client/rpc.go` `respondOld`/`respondNew`.
  - I10 A 401 clears with at most one re-exchange and one retry per request, and the same token is re-exchanged at most once per 2 s. Enforced: `internal/client/rpc.go` `post` (attempt loop); `internal/client/conn.go` `Exchange` throttle.
- sinks: outbound prompts/tool args/settings mutations to the host; token+cookie persisted via the saver (S5); decoded values into store state and printed output.

### S3 Interactive TUI (keyboard, mouse, paste, commands, approval answers)
- paths: `internal/ui/*.go`, `internal/modes/modes.go`
- reached by: P4 (keys, mouse, slash text), P2 (clipboard content via the paste reader; `TERM`/`NO_COLOR`/`COLORFGBG` probes; `DSH_MSG_DBG`), P1 (rendered content, sanitized at S1/S2)
- input: key and mouse cell-motion events, bracketed paste and clipboard-read text, `/` command lines, modal answers (allow/reject, question picks), model/preset/workspace picker selections.
- invariants:
  - I11 Only the fixed local command set runs inside the client; every other `/`-prefixed line is passed verbatim to the host's command registry, and no input text is ever executed locally. Enforced: `internal/ui/input.go` `localCommandSpecs`, `refreshMenu`; `internal/ui/app.go` `localSlash`, `submit`.
  - I12 The OSC 52 clipboard write base64-encodes the selection, so picked host text cannot inject ESC/BEL into the terminal command. Enforced: `internal/ui/select.go` `osc52Payload`.
  - I13 In-buffer state is bounded: prompt history caps at 100 entries; the `DSH_MSG_DBG` trace is size-capped and opened 0600; a degenerate window-size report is floored before it drives render widths. Enforced: `internal/ui/input.go` `histCap`; `internal/ui/app.go` `msgDbgCap`, `Update` trace block and `WindowSizeMsg`.
  - I14 An approval or question answer is sent with the pending interaction's own rpcId and a fixed outcome payload (`allowed-once` / `rejected` / answers list). Enforced: `internal/ui/app.go` (`Client().Respond(ctx, pen.RpcId, …)`); `internal/client/rpc.go` `Respond`.
- sinks: `session.prompt` (queue/steer) and host command RPCs; config writes (`/language`, price fields via `config.Save`); clipboard tools (S6); tty mode writes.

### S4 One-shot CLI and inspection commands (argv, stdin, stdout)
- paths: `main.go`, `internal/oneoff/*.go`
- reached by: P4 (flags, prompt argument, piped stdin), P3 via `config.ResolveURL` default
- input: `--url/--token/--session/--cwd/--timeout/--new/-v/--thinking/--no-autostart`, positional prompt text, up to 1 MiB of stdin, subcommands `status|ls|new|history|models|workspaces|run`.
- invariants:
  - I15 The server URL must parse as http/https with a host before any request; plain http off loopback prints an explicit unencrypted-transport note. Enforced: `internal/oneoff/run.go` `Opts.Fill`; `internal/config/config.go` `PlainHTTP`.
  - I16 Piped stdin is read through a 1 MiB `io.LimitReader`, and a bare TTY with no prompt fails fast. Enforced: `main.go` `runOneShot`.
  - I17 A one-shot turn is bounded by `--timeout` (default 10 m), cancels the host-side turn when its context dies, and exits 3 on timeout. Enforced: `main.go` `registerFlags`/`runOneShot`; `internal/oneoff/run.go` `Run`, `DefaultTimeout`.
  - I18 Printed host text (history dumps, tool lines) has control runes stripped; history pagination stops at 1000 pages or whenever the cursor fails to advance. Enforced: `internal/oneoff/cmds.go` `inline` (`textutil.StripControl`), `History`; `internal/oneoff/run.go` `truncateLine`.
- sinks: stdout/stderr of the calling script or pipe; session.create/session.prompt RPCs; config writes (`/language`, price fields via `config.Save`); clipboard tools (S6); tty mode writes.

### S5 Local data files (config, boot cache, locales, usage) under `~/.dsh-cli`
- paths: `internal/config/config.go`, `internal/app/cache.go`, `internal/usage/usage.go`, `internal/i18n/i18n.go`
- reached by: P3 (files edited between boots), P2 (`DSH_CLI_HOME`, `DSH_LOCALES` relocate the roots), P4 writes at runtime
- input: `config.json` (url, language, token, cookie, cookieFor, prices), `baseline-cache.json` (cached roster/workspace rows installed warm), `locales/*.json` (user-editable UI strings), `usage.json` (statistics).
- invariants:
  - I19 `config.json` — which holds token and cookie — is written 0600 via temp-file+rename and chmod 0600 on every successful read. Enforced: `internal/config/config.go` `Save`, `Load`.
  - I20 Malformed or version-mismatched local files never boot-fail: an unparseable config reads as empty; a cache file is installed only when its `v` matches and JSON parses; a foreign-version config is completed and re-stamped while preserving existing values. Enforced: `internal/config/config.go` `Load`; `internal/app/cache.go` `loadBaselineCache`, `baselineCacheV`; `internal/i18n/i18n.go` `versionKey`.
  - I21 The cache persists only after both live baselines land, so a warm start never records half-synced state as authoritative. Enforced: `internal/app/cache.go` `persistBaselineCache` (`RosterBaselined`/`WorkspacesBaselined` guard).
  - I22 Catalog lookup order is fixed: `$DSH_LOCALES` dir, data dir, beside-executable, cwd — and a missing non-English catalog falls back to the built-in table, never to an error. Enforced: `internal/i18n/i18n.go` `SearchDirs`.
- sinks: URL/token/cookie the next boot dials with; UI strings rendered to screen; cached roster rows shown before the live baseline.

### S6 External processes (server auto-start, host version probe, clipboard tools)
- paths: `internal/webhost/*.go`, `internal/client/hostversion.go`, `internal/ui/select.go`
- reached by: P2 (`PATH`, `DSH_BIN`, `DSH_NO_AUTOSTART`, Wayland/X11 session env), P4 (flags decide the base)
- input: the resolved base URL (host/port feed the child argv and the log name), `lsof` pid output, `dsh --version` stdout, clipboard tool stdout (pasted text), printed launch-token line.
- invariants:
  - I23 The auto-start path launches and kills servers only for loopback bases; a remote base is never spawned or signaled, and `DSH_NO_AUTOSTART`/`--no-autostart` disables it entirely. Enforced: `internal/webhost/webhost.go` `Connect`, `loopbackBase`.
  - I24 The child runs with a fixed argv (`dsh web --no-open --host H --port P`, no shell), its stdio to a per-launch 0600 log file in the data dir; the fallback kill pattern requires the port; boot-failure tails are read bounded and the launch token is redacted from them. Enforced: `internal/webhost/webhost.go` `launch`, `killWeb`, `listeners`, `tail`/`maskToken`.
  - I25 The captured launch token accepts only `[A-Za-z0-9-_+]` bytes up to a terminator, so server-printed noise cannot smuggle control characters into config. Enforced: `internal/webhost/webhost.go` `scan`, `isTokByte`.
  - I26 Clipboard and version tools are executed only from a fixed candidate list resolved with `exec.LookPath`, each with fixed argv; `dsh --version` output is parsed for a leading `X.Y` token only. Enforced: `internal/ui/select.go` `findClipTool`, `findClipReadTool`; `internal/client/hostversion.go` `hostVersionFallback` (`verTokRe`).
- sinks: SIGTERM/SIGKILL to loopback-port listeners' process groups; execution of whatever `dsh`/`lsof`/`pkill`/clipboard binary PATH resolves; child inherits the full process env (including credentials).

## Global invariants
- G1 No host-controlled string reaches a terminal or pipe un-sanitized: `textutil.StripTerminal` (StripANSI then StripControl) is the ingress contract for screen state, and `StripControl` for plain dumps. Enforced: `internal/textutil/textutil.go`; call sites in `internal/core/store.go`, `internal/core/fold.go`, `internal/protocol/events.go`, `internal/oneoff/cmds.go`.
- G2 Credentials (`DSH_TOKEN` bearer, session cookie, launch token) are attached only to requests aimed at the configured base, and the cookie only when it was minted for that exact base. Enforced: `internal/client/rpc.go` `stamp`; `internal/client/conn.go` `Exchange`; `internal/app/app.go` `wireAuth`.
- G3 dsh-cli never listens on a network port; inbound reachability is only what it dials out to (HTTP/WS), plus the loopback `dsh web` child it may start. Enforced: `internal/webhost/webhost.go` `Connect`/`loopbackBase` (no listener is opened anywhere in the shipped tree).
- G4 Every untrusted byte stream has a read bound (WS 4 MiB/frame, HTTP body 16 MiB, gate probe 16 KiB, exchange body 1 KiB, stdin 1 MiB, msgDbg trace cap) and a deadline or size stop on the reconnect/poll loops. Enforced: `internal/client/rpc.go` `maxBody`; `internal/client/conn.go` `GateProbeBytes`; `internal/client/downlink.go` `dial`/`reader`/`nextBackoff`; `main.go` `runOneShot`.
