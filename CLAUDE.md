# CLAUDE.md

Single Go binary that runs as an HTTP MCP daemon (default `127.0.0.1:8765`) wrapping [whatsmeow](https://github.com/tulir/whatsmeow) to expose a personal WhatsApp account as MCP tools. `whatsapp-mcp serve` is the long-running process: it tracks WhatsApp events, caches messages locally, serves MCP at `/mcp`, and hosts the pairing UI at `/pair` and the operator pages `/approvals` and `/access`. MCP clients connect over stateless Streamable HTTP (`server.WithStateLess(true)`; MCP 2026-07-28 and older revisions, no `Mcp-Session-Id`).

## Structure

```
cmd/whatsapp-mcp/       login, serve, smoke subcommands
internal/client/        whatsmeow client wrapper (send, download, events, history, features)
internal/daemon/        HTTP server, pairing state machine, /pair, /approvals, /access
internal/mcp/           mark3labs/mcp-go v1 server + tool registrations
internal/media/         ogg analysis + ffmpeg shell-out
internal/security/      path allowlisting, filename sanitisation, log redaction
internal/store/         SQLite cache + queries + LID resolution + formatters
scripts/mdtest-parity.sh  whatsmeow API drift canary
```

Data lives under `./store/` (override with `-store DIR`): `messages.db`, `whatsapp.db` (session) and `.lock`. To force a re-sync, delete both databases and re-run `login`. Binary is `bin/whatsapp-mcp`.

## Subcommands

- `login` — pair the device via QR (or `-phone` for a pairing code), write session to `store/whatsapp.db`.
- `serve` — HTTP daemon on `127.0.0.1:<port>`; tracks events + serves MCP at `/mcp`; pairing UI at `/pair`. Holds `store/.lock` while running and is mutually exclusive with any other `serve` instance using the same store directory.
- `owner-key` — create the key of the owner pages; `serve` refuses to start without it.
- `open [-print] [path]` — one-time sign-in link to `/approvals` (default), `/access` or `/pair`.
- `smoke` — boot-test without connecting to WhatsApp.

## Testing

```bash
make test          # unit tests
make test-race     # with -race
make e2e           # spawn the binary, speak JSON-RPC over HTTP (both MCP eras; fails if a session ID is minted)
make smoke         # boot-test without connecting to WhatsApp
make vet           # go vet
```

Fixtures: `internal/store/testdata/seed.sql` seeds three chats + ~12 messages with a mix of direct/group, media, is_from_me, and LID-originated variants. Used by store tests via `openTestStore(t)` in `internal/store/testutil_test.go`.

## whatsmeow upgrade cadence

Bump roughly every 30 days:

```bash
make upgrade-check
```

`.github/workflows/ci.yml` runs this weekly. The `mdtest parity grep` step in the test job fails if any method on `*whatsmeow.Client` we call disappears upstream. Current pin: see `go.mod` (`go.mau.fi/whatsmeow`).

## Feature implementation map

Tool surface is 44 tools, registered from `internal/mcp/tools.go` + `tools_groups.go` + `tools_media.go` + `tools_privacy.go` + `tools_actions.go`.

1. **LID Resolution** — `internal/store/lid.go`. Normalises `@lid` JIDs to real phone numbers via the `whatsmeow_lid_map` table.
2. **Sent message storage** — `internal/client/send.go` persists outgoing messages after `SendMessage` returns.
3. **Disappearing-message timers** — `internal/client/send.go` auto-detects group ephemeral timers via `GetGroupInfo` and sets `MessageContextInfo.MessageAddOnDurationInSecs`. Individual-chat timers are not exposed by whatsmeow's store API.
4. **Targeted history sync** — `internal/client/history.go`: `RequestHistorySync(ctx, chatJID, fromTimestamp)`. Zero timestamp anchors on the newest cached message.
5. **Reactions / replies / edits / revoke / mark-read / typing / is-on-whatsapp** — `internal/client/features.go`. Each wraps the corresponding whatsmeow builder (`BuildReaction`, `BuildEdit`, `BuildRevoke`) or one-shot call (`MarkRead`, `SendChatPresence`, `IsOnWhatsApp`).
6. **Group management** — `internal/client/features_groups.go`. Create / leave / list / get-info / participant mutation / subject / topic / announce / locked / invite-link get+reset / join-by-link. Thin wrappers over `CreateGroup`, `LeaveGroup`, `GetJoinedGroups`, `GetGroupInfo`, `UpdateGroupParticipants`, `SetGroupName`, `SetGroupTopic`, `SetGroupAnnounce`, `SetGroupLocked`, `GetGroupInviteLink`, `JoinGroupWithLink`. Participant mutation is not a thin wrapper: `UpdateGroupParticipants` checks admin rights against live `GetGroupInfo` before changing anything, skips no-op targets (adding members, removing non-members), and, when an add comes back with an `AddRequest` (privacy-blocked, error 403), sends a `waE2E.GroupInviteMessage` to that person through the send rate limiter (`checkSendRate` in `send.go`); invites the limiter holds back stay `invite_required` with a retry hint. Adds to LID-addressed groups go one participant per request, because the reply may name a newcomer only by an unknown LID.
7. **Blocklist** — `internal/client/features_blocklist.go`. `GetBlocklist`, `BlockContact`, `UnblockContact` wrap whatsmeow's `GetBlocklist` / `UpdateBlocklist` (no `dhash` caching: each call fetches the full list). `get_blocklist` keeps its `DHash`/`JIDs`/`Contacts` JSON shape; phones come from whatsmeow's `BlocklistItem.PN`, falling back to the LID map.
8. **Polls + contact cards + view-once flag** — `internal/client/features_media.go` (poll send / vote / tally + contact-card send paths) plus `internal/client/vcard.go` (vCard 3.0 synthesis when no override supplied) and the `ViewOnce` option plumbed through `SendMediaOptions` in `internal/client/send.go`. `SendPoll` now uses `wa.BuildPollCreation` so the required `MessageSecret` is attached (without it, votes cannot be decrypted — this was silently broken before). Vote ingest + tally live in `internal/client/events.go::handlePollVote` and `internal/store/poll.go` (the new `poll_votes` table + `messages.poll_options_json` column).
9. **Presence / privacy / status message** — `internal/client/features_privacy.go`. `SendPresence` (own availability), `GetPrivacySettings` / `SetPrivacySetting` with strict enum validation, `SetStatusMessage` for the "About" text.
10. **Read allowlist (default-deny)** — `internal/store/access.go` owns the `read_allowlist` table, the LID/phone expansion (`AllowedChats`, `IsChatAllowed`), `ReplaceReadAllowlist` (the one transactional write the operator page uses; `AddReadAllowlist`/`RemoveReadAllowlist` remain store helpers) and `ListAccessChats` (cached chats + the live joined groups passed in + dangling entries, one row per canonical JID). `ListChats`, `GetChat`, `ListMessages`, `GetMessageContext` and `SearchContacts` in `internal/store/queries.go` add the allowlist clause themselves, so no tool can bypass it. Live-API reads are filtered in the client (`ListJoinedGroups`, `GetBlocklist`, `GetGroupInfoJSON`, `GetGroupInviteLink` in `internal/client/`), and `internal/mcp/access.go` (`requireReadable`, `chatJIDArg`) gives the explicit `chat_jid: not on the read allowlist` refusals for `get_chat`, `list_messages`, `download_media` (and the media resource), `get_poll_results`, group info/link, `send_typing`, `mark_read`, `mark_chat_read`, `request_sync`. Read tool descriptions end with `readDesc`. Tests seed every fixture chat into the allowlist in `testdata/seed.sql`; allowlist tests clear it first.
11. **Operator approval** — `internal/store/actions.go` holds `pending_actions` and the lifecycle (pending -> rejected | expired | executing -> executed | failed; `ClaimAction` is the one guarded UPDATE that lets an action run). `internal/mcp/approval.go` has `registerGated`, which wraps a typed handler: `prepare` validates and summarises, `execute` runs after approval. With the operator opt-in `ApprovalConfig.ClientConfirm` (`WHATSAPP_MCP_CLIENT_CONFIRM=1`, which `serve` refuses without a bearer token), a 2026-07-28 request whose client declares form elicitation (`canElicit`) is confirmed in the client instead of queued; with it off, a call carrying `requestState`/`inputResponses` is refused. The form escapes values (`printable`, quoted names) and names a chat only if readable (`readableName`, shared with `summarize`): `internal/mcp/confirm.go` answers with an MRTR input request whose `requestState` is `nonce.issued.HMAC(tool, canonical args, nonce, issued)` under the per-process `Server.confirmKey`; the retry is verified (`verifyConfirmation`, 15 min) and recorded with `store.CreateDecidedAction` under the nonce as ID (a reused answer hits `ErrActionExists`), then runs through `runAction`, the executor `ApproveAction` uses. Legacy clients always get the queue (the stateless server keeps no initialize capabilities). `pending_actions.decided_via` is `operator` or `client` (migrated by `addedActionColumns`); `client` is the weaker, in-band decision. A configured token (`WHATSAPP_MCP_TOKEN` / `WHATSAPP_MCP_TOKEN_FILE`) gates `/mcp` on loopback too; `daemon.Config.Remote` adds the pairing and operator pages (`requiresAuth`). Those pages always need the owner sign-in (`internal/daemon/owner.go`: link from `open`, key from `owner-key`, session cookie, served only under this start's `<label>.localhost`, which `open` learns over the signed `/open` request); routes mounted on the daemon's `pages` mux get it, `/mcp` does not. The 23 gated tools (incl. `reset_group_invite_link`) use it (send/edit/delete, group mutations, join, block/unblock, privacy, status); the summary names a chat only if it is readable. `Server.ApproveAction`/`RejectAction` are what `/approvals` calls; `get_action_status` is in `tools_actions.go` and withholds result text unless the action targets an allowlisted chat. The pages live in `internal/daemon/operator_handler.go` with templates `operator_base`/`approvals`/`access`; `/access` is one checkbox form posting to `/access/save` (replaces the allowlist, every JID must be a chat the page offers, inline-JS filters only hide rows), and lists live joined groups through `Client.OperatorJoinedGroups` (`internal/client/features_groups.go`), an unfiltered accessor wired only to the daemon via `SetOperator` and guarded by `TestMCPPackageDoesNotReachOperatorAccessors` in `internal/mcp` (no MCP tool may use it, nor `ReplaceReadAllowlist`/`ListAccessChats`). CSRF in `csrf.go` (shared with `/pair`, plus the Origin / Sec-Fetch-Site check). `serve` reads `WHATSAPP_MCP_APPROVAL_TTL` and `WHATSAPP_MCP_NOTIFY`.
12. **Reply context** — incoming, history-synced and our own sent replies keep what they quote. `internal/client/reply.go` (`extractQuote`) reads the `ContextInfo` of any message type that carries one (StanzaID = quoted ID, Participant LID-resolved, RemoteJID or the message's own chat, a snippet rendered like media rows: `[image] caption`); ContextInfo without a StanzaID (forward/mention only) is not a reply. It is stored in the nullable `messages.reply_to_id` / `reply_to_sender` / `reply_to_chat_jid` / `reply_to_snippet` columns (`internal/store/reply.go`, migrated by `addedMessageColumns`) and called from `normalizeIncomingMessage` and `persistSent` (so `SendReply` is now cached). Reads render it as `Message.ReplyTo` (JSON `reply_to`) and a `reply_to:` line in `FormatMessage`; the cached quoted row wins over the stored snippet, and a quoted chat that is not on the read allowlist is shown as `restricted` with no id, sender or text.

## Versioning

Semantic versioning, driven by git tags. The Makefile injects `git describe --tags` as `main.Version` via `-ldflags`, and `main` copies it into `internal/mcp.Version` for `serverInfo`. There is no version file to edit.

To cut a release, run `/release` (or `/release patch|minor|major` to force a bump type). The command runs the full checklist: lint, test, tag, push, and `gh release create`.

### When to bump

- **PATCH** (v0.1.x): bug fixes, dependency bumps, docs.
- **MINOR** (v0.x.0): new MCP tools, new features, non-breaking changes.
- **MAJOR** (vX.0.0): breaking changes to the MCP tool surface, config format, or store schema that requires user action.

While pre-1.0, minor bumps may include breaking changes (per semver spec).
