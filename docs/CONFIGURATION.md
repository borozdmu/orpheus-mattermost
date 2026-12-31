# Configuration

Application settings use ENV; each workflow is one Markdown file with YAML front
matter and agent instructions in the body. See [.env.dist](../.env.dist) and the
[example workflow](../workflows/assistant.md).

`orpheus-mattermost validate` checks settings, routes, limits, and workflow syntax
offline. `serve` also resolves credentials and checks bot identity and the server's
post-size limit. Unknown YAML fields, duplicate keys, invalid types, duplicate
workflow IDs, and overlapping routes are errors.

## Application environment

| Variable | Default | Purpose |
| --- | --- | --- |
| `ORPHEUS_BASE_URL` | Required | Orpheus API origin/base path |
| `ORPHEUS_API_KEY` | Required for serving | Orpheus bearer credential |
| `AGENTBOX_API_KEY` | Unset | Enables SDK preparation of attachment clarifications |
| `AGENTBOX_API_URL` | SDK default | Optional endpoint override; has no effect without the key |
| `WORKFLOWS_DIR` | `workflows` | Directory of workflow Markdown files |
| `LISTEN_ADDR` | `:8080` | Health/readiness/metrics listener |
| `HTTP_TIMEOUT` | `30s` | API request timeout |
| `MAX_REQUEST_BYTES` | `1048576` | Orpheus request budget, 4096–1048576 bytes |
| `MAX_PARALLEL_THREADS` | `8` | Concurrent thread reconciliations per connection, 1–128 |
| `AUTO_CONTINUE_FROM` | Unset | Fixed UTC RFC3339 time. Required when a workflow enables continuation without a mention. Posts before it do not continue a thread. Changing it requires a process restart. |

API URLs must be absolute HTTP(S) URLs without credentials, query, or fragment.
Credential-bearing requests do not follow redirects. Helpers receive the
Mattermost token via Orpheus `env_from`. Allow its variable name on API and worker
through a service or `HARNESS_ENV_ALLOWLIST`. Helpers do not receive the Orpheus
or AgentBox API key.

Files are loaded in filename order from `WORKFLOWS_DIR`, without recursion.
Hidden files, editor backups, and non-Markdown files are ignored. At least one
valid workflow is required. Deploy custom workflows outside the shipped example
directory to avoid accidentally loading both.

## Mattermost connection

Each workflow contains exactly two connection settings:

```yaml
mattermost:
  base_url: https://chat.example.com
  token_env: MATTERMOST_BOT_TOKEN
```

`token_env` names a secret in process ENV; it never contains the token itself.
Provide the same secret reference in the Orpheus worker for hook `env_from`.
The bot ID and username come from `/users/me`. Source identity is derived from
the normalized URL and bot ID; changing a token for the same bot preserves it.
There are no configured `source_id`, `expected_bot_id`, or mention aliases.

Workflows using the same connection share routing. Different bots or servers can
have independent generic workflows and DM owners. Use one `token_env` reference
for workflows sharing a bot. To enable tools in a particular direct message,
assign its actual Mattermost channel ID to a signed corporate workflow with
`direct_messages: true`, matching `agent_id` and `scope_context.agent_id`, and
`verify_account_cards: true`. The connector checks the participants through its
usual signed assignment. Other DMs keep their ordinary conversation workflow.
A DM workflow without signed access or ordinary admission requires exclusive
ownership of DMs on its connection. Changing URL or bot identity creates a different
source; finish the old source's work before switching. Rename the bot with care:
mentions are matched against its current username, including REST replay.

Optional SDK credentials affect only attachments in active-run clarifications.
With `AGENTBOX_API_KEY`, files are installed before the clarification is submitted.
Without it, text-only clarifications are immediate; a batch with files remains in
Mattermost until the next run can download them through `before_run`. The whole
batch waits so that text and its attachments stay together. `AGENTBOX_API_URL`
alone does not enable SDK access. Normal hooks always handle first-run inputs and
output uploads; neither requires SDK credentials in the connector.

A run accepts at most 32 clarification batches containing files. Further file
batches wait intact for the next run. This fixed limit needs no ENV or workflow
setting; see [file limits and failure behavior](FILES.md).

## Message context

Each accepted input is an ordered `messages` array in Orpheus. Each Mattermost post
is a separate user message with YAML front matter and Markdown body. The last
element's `metadata` contains the connector's input contract. It records the chosen trigger/context posts, their versions,
file request and publication settings for restart recovery. The connector reads
it from history and checks it against the session and message external keys.
Changing either part changes the input fingerprint. Accepted messages retain their
saved text during recovery, even if a user's profile or channel name has changed.

Each post starts with front matter like this:

```yaml
---
kind: thread
post_id: post-id
root_id: root-id
channel: {"id":"channel-id","name":"dev-test-group"}
author: {"id":"user-id","username":"alice","nickname":"Alice","email":"alice@example.com"}
created_at: 2026-10-01T07:00:00Z
---
```

`author.email` comes from the Mattermost user API, never from the post body.
It is omitted for bot and webhook posts: their profiles do not identify a human
requester. `channel.name` is Mattermost's `name` field (`dev-test-group` in
`~dev-test-group`), not its display title. Direct and group messages use generated
names (user IDs joined with `__` or a hash), not readable slugs.
Linked posts carry their own author's email and channel. Empty or unavailable
optional fields (including email, nickname, username, and channel name) are omitted,
not rendered as `null`. The channel ID remains present. Channel lookup 403/404
omits the name; other errors abort submission so reconciliation can retry.
These fields describe each post and do not enforce access to external tools.
The text field `channel_id` is replaced by `channel`; internal metadata, attachment
manifests, external keys, and `MM_CHANNEL_ID` keep their existing contracts.

For email-based tools, the connector's token must be able to read other users'
email addresses. For an ordinary bot this requires Mattermost's
[`PrivacySettings.ShowEmailAddress`](https://docs.mattermost.com/administration-guide/configure/site-configuration-settings#show-email-address)
to be enabled (the default). Privileged accounts may still see email when it is
disabled. Check `GET /api/v4/users/{human-user-id}` with the connector token before
deployment; do not infer availability from the bot's own profile. If email is
absent, the agent must not guess the schedule owner.

New inputs use renderer version 4. After accepting them, do not roll back to a
connector that only recognizes versions 1–3: it can treat those triggers as new
and submit duplicate runs. Roll forward with a fix that recognizes version 4.

For `harness_failed`, the connector sends a short notice without the model's
diagnostic. It can verify older notices against their original receipts. It
never republishes missing fragments of an old diagnostic. Cancelled runs and
token-limit notices keep their own wording. For other failures, renderer 4
quotes each line of a nonempty error message after `Run failed (<code>).`

On participant routes, a local input preparation error before the first
submission keeps the question pending and releases its capacity reservation.
The receiver reports the failed step without logging the input. If submission
may already have started, the existing reconciliation rules still apply.

## Workflow front matter

Required fields are `id`, `revision`, `reconcile_from`, `profile`, and
`sandbox_template`. Quote `revision` as a string. `reconcile_from` is a fixed UTC
time in RFC3339, not a moving lookback window. When transferring channel ownership,
set an explicit cutover for the new workflow to avoid replaying another owner's
old requests.

The Markdown body is the complete set of connector-provided agent instructions;
the connector does not append hidden instructions. See the suggested Mattermost
file-handling paragraph in the [README](../README.md). Changes to instructions, profile,
template, or semantic policy change the effective revision: the next request
starts a new session after the current run finishes. If an Orpheus profile or
AgentBox template changes under the same name, increment `revision` explicitly.
Channel routing, trigger selection, and batching/polling settings do not change
revision. The embedded file-script hash is part of the effective revision; script
changes rotate sessions after active work finishes. Link expansion remains a
semantic setting.

| Field | Default | Behavior |
| --- | --- | --- |
| `services` | `[]` | Unique catalog codes passed as `configuration.sandbox.services` to the agent session |
| `env_from` | `[]` | Worker ENV names passed as `configuration.sandbox.env_from` to the agent session |
| `include_ids`, `exclude_ids` | `[]` | Specialized workflows reserve their channels ahead of a generic workflow; they do not opt in to private or group channels |
| `direct_messages` | `false` | Routes direct messages without a mention. A signed agent workflow can own explicit DMs alongside the ordinary conversation fallback. |
| `private_channels`, `group_messages` | `false` | Explicit opt-in for private/group channels |
| `start_on_mention` | `true` | Require a mention to start a new channel thread |
| `auto_continue_single_human_threads` | `false` | After a published answer, the sole human author of an open or private thread can continue without a mention. A second human author requires a mention again |
| `trigger_names` | `[]` | Literal names accepted at the beginning of a post, besides `@username` |
| `trigger_name_regex` | `""` | Optional case-insensitive expression for a name at the beginning of a post |
| `trigger_bot_ids` | `[]` | Allow listed external bots/webhooks; the connector's bot is always excluded |
| `send_commentary_messages` | `true` | Publish completed progress messages before the run finishes |
| `admit_from` | `reconcile_from` | Optional UTC millisecond boundary for new participant inputs and model commands. Keep the original replay boundary for file and history checks. |
| `draining` | `false` | Deliver accepted results without admitting new requests |
| `message_batch_window` | `0` | Window from the first unaccepted trigger; `0` starts it immediately, so later posts are outside that batch |
| `poll_interval` | `30s` | Channel REST replay and known-thread reconciliation |
| `full_reconcile_interval` | `5m` | Rediscover all sessions in each workflow namespace |
| `max_concurrent_runs` | `10` | Active-run limit per workflow |
| `run_timeout_seconds` | `3600` | Orpheus run timeout |
| `hook_timeout_seconds` | `120` | File preparation deadline |
| `max_session_tokens` | `100000000` | Session token budget |
| `max_post_chars` | `12000` | Unicode code points, also capped by the server limit |
| `initial_context_token_budget` | `100000` | Approximate context budget, with separate API/ENV byte checks |

The connector automatically leaves every joined private channel that is not
routed to a workflow. It checks membership at startup, after configuration reload,
on Mattermost membership events, and during polling. Set `private_channels: true`
and, for an allowlist, `include_ids` before adding the bot. Removal failures block
readiness and new runs until a retry succeeds; a `404` means the membership is
already gone.

Set `MATTERMOST_LEAVE_UNROUTED_PRIVATE_CHANNELS=false` when an existing bot
must keep its memberships in private channels outside the configured routes.
The connector skips those channels during reconciliation. The default is
`true`. Restart the connector after changing the setting.

`services` contains unique codes from the Orpheus service catalog. Unknown codes
reject session creation. `env_from` can add individual ENV names. Configure the
same catalog and `HARNESS_ENV_ALLOWLIST` on Orpheus API and worker. Service ENV
names automatically join that allowlist. Values belong on the Orpheus worker.
Changing either selection rotates the session. Reordering it does not. If a
service definition changes under the same code, increment `revision` explicitly.
The Mattermost token reference remains run-scoped for file hooks unless selected
for the agent through a service or `env_from`.

```yaml
services: [gitlab]
```

After correcting an unknown profile, template or service, increase `revision`
and reload workflows. Rejected input is retried under the new effective revision
without restarting the connector. Rejection notices are deduplicated by revision,
reason and input.

A configured name must start the first line of an opening paragraph, in plain text. It may be followed by a space or by `,`, `:`, `!`, `?` or `…`. A period can follow the name before a space or the end of the line. `finn.example.com` is a hostname, not an address. Names are case-insensitive. `@username` remains an address anywhere the mention rules already allow it.

In an open or private thread, the sole human author can continue without a mention after the bot publishes its first answer, when `auto_continue_single_human_threads` is true. Authors of the root and visible replies count. Bots, webhooks and system posts do not. A progress post does not open this mode. Outside this case, subsequent channel requests require a mention even when `start_on_mention=false`.

Set `AUTO_CONTINUE_FROM` once to the installation time in UTC RFC3339 and keep it stable. Validation requires it whenever a workflow enables continuation.
Orpheus owns sandbox pauses and expires old paused sandboxes. Budget exhaustion,
sandbox deletion, lost sandbox/context, and revision changes can replace the
session on the next request. See [session continuation](CONTINUATION.md).

## Attachments and links

The `files` mapping has these defaults:

| Field | Default |
| --- | --- |
| `max_per_post` | `5` |
| `max_file_bytes` | `10485760` |
| `max_image_bytes` | `20971520` |
| `max_batch_bytes` | `104857600` |
| `max_output_files` | `5` |
| `max_output_bytes` | `31457280` |

`max_per_post` and `max_output_files` accept values from 1 to 100.
The Mattermost server must support the configured number of attachments per post.
`max_batch_bytes` cannot exceed 100 MiB. SDK import sends file metadata and raw
bytes sequentially; memory use is bounded by one file rather than the whole batch.
`max_output_bytes` applies to each outgoing file. Input errors and exceeded limits
are recorded explicitly in the manifest. Incomplete output snapshots are never
published.

The `link_expansion` mapping defaults to `enabled: true`, `max_links: 5`, and
`max_posts: 20`. Only links to the same Mattermost installation are expanded.
Selection includes the exact linked target, even far into a thread. Links within
the current thread do not expand it again. Repeated files reuse a path keyed by
file ID; missing or changed copies are restored. Linked images use the same local
image viewing path as images in the main thread.

The current request and its direct link targets take priority over the
thread root and other history. The file handler uses the same priority
when spending `max_batch_bytes`. Posts remain in conversation order and
files within each post retain their order and `max_per_post` limit.

Repeated links count once toward `max_links`. When the approximate history
budget runs out, the connector drops neighboring posts first. It checks
the encoded request, message count and file manifest before keeping the
exact targets and the eligible root. Protected workflows never expand links.

## Reload and operation

`SIGHUP` reloads the workflow directory atomically. A bad file leaves the active
configuration intact. Process ENV settings and credentials should be changed
through a restart. Adding a connection or changing its URL/token reference also
requires a restart; workflow policy changes on existing connections reload in place. Mount the directory when using containers so that atomic file
replacement is visible inside the container.

Before removing a workflow, set `draining: true` and wait for delivery to finish.
Removing it stops admission and cancels active work. During `finalizing`, the
connector waits for the worker and does not interrupt the sandbox through SDK.
Removed-workflow tracking is in memory only; after restart, the deleted
workflow's namespace will no longer be enumerated.

Run one connector replica per source with sequential replacement. One process can
serve several sources from workflow definitions. Its
`mattermost/<workflow>` namespaces must have no other run initiators or sandbox
controllers. On restart, the connector reconciles all session generations and
all accepted runs; there is no local database or persistent volume.

`/health` (`/healthz`) checks the process; `/ready` (`/readyz`) reports the latest
reconciliation. `/metrics` exposes Go runtime and process metrics alongside reconciliation/error/reconnect/retry counters,
duration, active runs, suspended threads (`orpheus_mattermost_suspended_threads`),
last success, replay lag, pending inputs/outputs, and age of the oldest uncertain
admission. Queue gauges describe the last reconciliation,
not an instantaneous Mattermost snapshot. JSON logs contain identifiers and error
classes, without message bodies or credentials.

Permanent POST failures and receipt conflicts suspend retries for that thread;
run state remains observed, releasing capacity when no active run remains.
During a delivery retry delay, rediscovery checks the current runs independently.
The pending delivery keeps its retry time. A failed run-state check backs off and
holds capacity until the connector confirms the current state.
Inspect the thread and settings before reloading to reset retries. Deleted bot
answers may be recreated. Exactly-once delivery across Mattermost and Orpheus is
not guaranteed: `pending_post_id` supplements durable receipts but has a short TTL.

WebSocket events enqueue only the affected thread; SSE events enqueue the owning
session's thread. Duplicate hints coalesce. The worker pool processes threads
independently, with one history snapshot per attempt and no barrier between
unrelated threads. Discovery runs separately. At most 4096 threads are queued;
REST discovery waits for queue space, and event overflow requests a rescan.
Unchanged thread fingerprints suppress redundant processing during channel polls;
threads without possible triggers are skipped. Active and pending work retains
periodic reconciliation. SSE starts at the watermark of the fetched history.

Full REST replay costs grow with history since `reconcile_from`. Concurrent writes
can shift pages; the next full scan catches omissions, while admission keys
suppress duplicates. Channel replay uses page/per-page, not `since` or `before`,
which can truncate results or lose posts sharing a timestamp at a page boundary.

## Protected service context (experimental fork)

A workflow can bind a private channel to provider-backed services:

```yaml
services: [protected-data]
private_channels: true
direct_messages: false
group_messages: false
include_ids: [cccccccccccccccccccccccccc]
start_on_mention: true
link_expansion:
  enabled: false
access_context:
  namespace: mattermost:example
  bot_id: bbbbbbbbbbbbbbbbbbbbbbbbbb
  scope_context:
    workspace: pilot
  identity_projection:
    actor_field: requester
    audience_field: readers
    subjects:
      hhhhhhhhhhhhhhhhhhhhhhhhhh: 42
      nnnnnnnnnnnnnnnnnnnnnnnnnn: 77
```

These are server-controlled integration identifiers, not model instructions.
The configured bot must match `/users/me`. The provider validates the binding
and its own data permissions. Bot choice and product instructions remain in the
workflow. An unconfigured workflow retains its existing behavior.

`scope_context` is a static JSON object expressed in YAML. `identity_projection`
adds the configured actor field and reader array using explicit source-user
mappings. The field names and service identities belong to the integration;
the connector has no provider-specific schema. For the example above, a request
from `hhhh...` with both mapped users present sends this opaque scope:

```json
{"workspace":"pilot","requester":42,"readers":[42,77]}
```

Mapped identities must be distinct nonempty strings (up to 128 UTF-8 bytes) or
canonical decimal integers (up to 128 characters). Integer identity values do
not pass through floating-point conversion. The provider validates its own ID
range and data policy. Booleans, null, arrays, objects and fractions are not
identities. A projection field cannot overlap the static context. Static context
is limited to 64 fields and 16 KiB; mappings are limited to 4,096 source users.
A missing mapping fails admission. Multiple source users cannot share one
service identity. The authenticated execution bot is the only excluded service
reader and must not appear in the mapping. Other bots are rejected by default, even if mapped. A binding may declare one
fixed peer recipient under `access_context.peer_recipient`, with its immutable
Mattermost `id` and a distinct provider scope `field`. Admission requires that
active bot, the execution bot, and exactly the mapped humans. The provider
must validate the peer ID in the named field before granting any data scope.
The peer has no input or trigger authority. No role or display-name fallback is used.

Corporate roles with several registered receive-only bots use a separate
`bot_recipients` registry and an explicit ownership projection field:

```yaml
access_context:
  verify_account_cards: true
  namespace: mattermost:example
  bot_id: bbbbbbbbbbbbbbbbbbbbbbbbbb
  scope_context: {agent_id: example, policy_space_id: reviewed-policy}
  identity_projection:
    actor_field: actor_user_id
    audience_field: reader_user_ids
    bot_owners_field: reader_bot_owners
    subjects: {hhhhhhhhhhhhhhhhhhhhhhhhhh: 42}
  bot_recipients:
    - {id: pppppppppppppppppppppppppp, bot_id: 71, owner_user_id: 77}
    - {id: qqqqqqqqqqqqqqqqqqqqqqqqqq, bot_id: 72, owner_user_id: 77}
```

These are synthetic identifiers, not a ready registration. A matching corporate
role supplies `agent_id: example`. Operators must confirm each exact immutable
source ID, registered bot ID and owner in the trusted registry before enabling
the route. Source IDs and bot registrations must be unique; owners may repeat.
Neither the execution bot nor a mapped human may appear in this list. The
ownership field must be distinct from the actor, reader and static context
fields. At most 1,000 bot registrations are accepted; the corporate assignment's
total reader limit still applies.

Only bots observed in the complete current audience enter the scope. Their
owners join `reader_user_ids` without duplicates, and each bot remains a separate
signed reader principal. Missing registration, inactive bot, changed owner or
unconfirmed human blocks admission. Receive-only bots are excluded from actor,
trigger and input authority. `peer_recipient` keeps its fixed-audience behavior
and cannot be mixed with this registry. Local-policy modes cannot use this list.
A signed corporate workflow may select `access_context.connector_input: true` when its receiver has the local input processor. The receiver verifies and projects the triggering posts and their attachments before signing the resulting assignment. The sandbox receives the selected services and their per-run credentials. The receiver retains its Mattermost credential. Configure `local_files` only with an installed local output exporter.

See [corporate bot verification](CORPORATE.md#registered-bot-recipients).
The trusted Provider must also support the separate read-only
`external.confirm_bot_audience` method, allowed on the receiver's service
credential. It verifies current tuple ownership, activity and owner entitlement
at admission, reconfirmation and before publication. Unsupported or ambiguous
responses deny access; the human-card method is not a fallback.

The confirmed Mattermost audience, excluding receive-only bot recipients, remains
in a separate `allowed_input_subjects` list of namespaced source identities.
The connector stores `access_proof` in its message metadata: the frozen source
audience and a digest of the projection configuration. Channel, root and source
identity remain in the existing envelope. Provider scope contains none of these
transport fields unless an integration explicitly configures such static data.

After a run slot is reserved, the connector reads the private channel and all
membership pages, including admins and bots. It checks counts before and after
pagination and rejects missing, duplicate, invalid or incomplete results. It
confirms each mapped reader through the user API, including account state and
bot status, before issuing credentials.
Mattermost has no transactional membership snapshot: equal-count replacements
concurrent with pagination cannot be detected by counts alone. Live acceptance
must verify the server's membership semantics. Public channels and DMs are not
supported by this pilot. The observation must complete in less than 60 seconds.
See the [Mattermost membership API](https://github.com/mattermost/mattermost/blob/master/api/v4/source/channels.yaml).

The invocation UUID depends only on source, workflow, channel, root and anchor.
Before acceptance, the existing pending input freezes the audience and context;
accepted metadata survives process restarts. Uncertain responses are reconciled
against accepted history before another submission. A lost, unaccepted pending
snapshot is not reconstructed transparently: the same invocation with different
context is rejected by the provider and needs a new mention.

On recovery, the connector validates the envelope binding, transport proof,
projection digest, projected service scope and explicit input list before
building context or preparing files. Missing legacy authority/proof, an invalid
projection or a mismatched namespace/list blocks updates to an active run.
The next run starts a clean session and history boundary. The connector never
derives missing input authority from service scope. An unreadable metadata
envelope still fails closed and requires repair.

Projection configuration participates in the existing workflow revision. A
mapping or static-context change does not reinterpret an active run: the current
response finishes with its frozen snapshot, no new clarifications are delivered
under the changed revision, and the next run starts clean. Frozen pending
admission retries retain the original projection and invocation.

Active clarifications use the initial explicit input list. Authors outside it remain
unaccepted in Mattermost; neither their text nor files enter `BuildMessages` or
`Sandbox.Prepare`. Every delivered item has its confirmed author in the existing
`SendMessage.access_context.input_subjects`. Renewal and publication do not fetch
a new audience.

Protected Mattermost threads show access notices from the workflow’s `reconcile_from` timestamp by default. When upgrading existing installations, set `MATTERMOST_ACCESS_NOTICES_FROM` once to the deployment timestamp (RFC 3339). `MATTERMOST_ACCESS_NOTICE_SERVICE` can name the account directory in the notice (for example `Kord`). Keep the value through restarts. Earlier requests do not generate notices. When a participant mapping is missing, the bot lists the current channel usernames and asks the requester to link the accounts and send a new mention. Notices contain no request text, provider output, email, or credentials. A denied input is recorded in the source thread and is not submitted automatically when the mapping changes. A blocked result remains subject to its original audience and the current policy. The local policy can return `identity_unconfirmed` or `participant_access_unconfirmed` with a list of Mattermost `participant_ids`, or a generic `channel_policy_denied` / `channel_policy_unavailable`. The connector verifies the live membership before displaying names.

For a new participant-routed corporate request, the connector selects the
addressed posts and eligible follow-ups before the first admission. It leaves
unaddressed side comments out of the new input. The history file policy checks
previously delivered attachments at this point, with current files first.
An existing session retains its history boundary and file index.

On an ordinary continuation, only `409 service_scope_changed` rotates a
reusable protected session after a refusal. The new session keeps the
invocation and rebuilds only the frozen triggering posts.
This includes a follow-up that the sole human author sent after the first
answer. The connector checks the original channel, thread and post IDs.
It reconfirms the audience and checks the tools before submission. For an
identical corporate assignment, it retains the original confirmation and
its expiry. Changed text, files, audience or tools cannot reuse that proof.
A clean retry can only revalidate the initial file selection. Dropping the
old index does not admit extra files into the request.
It does not transfer the old payload or file index. First admission and unknown
memory provenance use the same `trigger_only` builder mode. Accepted metadata
stores `context_start: {created_at, post_id}`; later builders filter before
reading files, even if the boundary post has been deleted. Linked-thread
expansion is disabled. Rejected clarifications from a finished run are not
transferred automatically for protected workflows; a new mention is required.
Delivery, outbox, external thread keys and the stock queue remain unchanged.

A [file script update](FILES.md#updating-file-scripts) reserves the original
posts permanently. After a confirmed scope change, the next independent
participant request gets its own invocation and a clean history boundary.
The history file policy still checks previously delivered files. The
previous session retains its history and file index.

When `channel_only: true` is set in the access binding, the connector requires
a fixed peer, an empty service list and no harness environment or bot triggers.
The host must supply a Unix policy socket at `/run/orpheus-policy/admission.sock`.
The connector posts the workflow, channel, execution bot, readership and
trigger authors to `/admit` before dispatch and checks again before delivery.
Only HTTP 204 permits the operation. These runs receive no business credentials.

Channel-only workflows also require a local input processor on
`/run/orpheus-input/input.sock`. It accepts a bounded POST to `/project`
with the input MIME type and returns approved UTF-8 text. A failed projection
blocks submission. The connector fetches and verifies the current post and its
attachments locally. The sandbox receives only the projected input, with no
Mattermost token, attachment hooks or business services. Each subsequent mention
starts a new session after the previous one finishes. Output is text only.


`local_services: true` explicitly enables selected business services with the
same host authorization and input projection as channel-only mode. Set
`channel_only: false`, choose a nonempty `services` list, and retain the fixed
peer, private channel allowlist, exact human mappings and mention-only triggers.
Harness `env_from` and bot triggers remain forbidden. Each mention starts a fresh
single-run session; the sandbox receives no Mattermost token, attachment hooks
or original channel files. Output is text only. The policy socket must permit
both dispatch and publication; unavailable or denying policy blocks either.
Only configure services whose credentials are intended for this exact local
owner policy. This mode does not request provider-issued credentials.

`continue_thread_sessions: true` lets a `local_provider_context` binding keep one
session per thread. With `local_files`, the pinned prepare hook moves the exporter's
`files/` folder to `previous-runs/<UTC time>-<id>/` (or `files.retired-<…>` if the
archive is unwritable) before every run, so an export never republishes files that
existed when the run started. A background process that survived the pause can
still write into the new `files/`; this is not a security boundary:

| | Default | `continue_thread_sessions` |
| --- | --- | --- |
| Session | single run, sandbox deleted | multiple runs, sandbox paused |
| Next mention | new clean session | run in the same session |
| Model input | the new mention only | the new mention only; earlier turns stay in model memory |
| Host policy and `/project` | every dispatch and publication | unchanged |

The core rechecks the provider scope on every run; `service_scope_changed`
starts a clean session. Lost context, a lost sandbox or the token limit also
start one. Enabling the flag changes the workflow revision. Mattermost tokens,
attachment hooks and original files still never reach the sandbox. A paused
sandbox keeps its workspace and process memory until the core's
`SANDBOX_PAUSED_RETENTION_DAYS` removes it; set that retention for the agent.

## Voice input

For ordinary workflows, set `transcribe_voice: true` and provide process settings
`TRANSCRIPTION_URL`, `TRANSCRIPTION_MODEL`, `TRANSCRIPTION_API_KEY_FILE` and optional
`TRANSCRIPTION_TIMEOUT` (default 2m, permitted 1s–5m). URLs require HTTPS; loopback
HTTP is allowed for local installations. The credential file is read only by the
connector and is never sent to the sandbox. Changing process settings requires a
restart; enabling voice changes the workflow revision.

Attachments with an `audio/` MIME type are fetched only after confirming their
post version, association and current access. The recognizer receives at most
20 MB per file, also respecting the workflow attachment limits. It must return
nonempty UTF-8 text of at most 64 KiB. Unsupported/overlong audio or a recognition
failure does not submit partial input. No HTTP redirect or transport retry is
allowed. A prepared transcript is frozen before admission; authoritative accepted
history prevents a duplicate run after a lost response.

Original attachments remain available through the normal file protocol. Each
transcript is appended to its author's message. Local-policy workflows cannot
use this option: their configured local input processor owns audio extraction and
masking, and must never send original audio to the model.

### Direct channel admission

Set `MATTERMOST_CHANNEL_ADMISSION_TRANSPORT=data` to call the shared authority
through the connector's private Data socket at `/run/kord-channel-data/api.sock`.
Mount the socket directory read-only and give the connector only its assigned
socket group. Mount a root-owned, read-only `/run/orpheus-channel-admission/client.json`
(mode 0440 or 0400) containing `token` and `binding`. Use the individual
channel client's existing `channel.admit` token. Pin the lower-case SHA-256
produced by Provider's `binding_digest(project_routes(settings))`. Publish
credential or pin changes as one atomic root-owned file in the mounted directory.

The connector reads the credential on each admission, checks the response's
request ID and binding, and repeats the decision before delivery. A closed
socket, a revoked credential, an invalid response or an unknown transport
blocks the operation. Invalid credentials or infrastructure errors report
unavailability, while a confirmed authority refusal keeps its documented reason.
Other workflows continue to use their configured transport. Keep credentials
outside workflow files, shared settings, logs and AgentBox mounts.

For read-only verification in the connector container, run
`/orpheus-mattermost list-channel-admission-bindings` to list the local
workflow and channel IDs. Run `/orpheus-mattermost check-channel-admission
-trace <32-lowercase-hex>` with a JSON object on stdin containing `workflow`,
`channel`, `bot`, `audience` and `authors`. Supply the private verification
fixtures on the deployment host. The command uses the ordinary client and its
own credentials. Its stdout contains correlated JSON events and a final object
with `status` (204, 403 or 503) and a bounded `code` for a refusal or failure.

A preapproved handover uses `orpheus.mattermost.method-approval.v4` in the existing method approval directory. The immutable file is named after the previous approval digest. Its fields are `schema`, `job_id`, `card_sha256`, `previous_approval_sha256`, `from_sha256`, `to_sha256`, `file_name`, `checkpoint_sha256`, `position`, `stage` and `checkpoint_run`. The last four fields identify an already delivered ZIP of the current method. Enable the card on the verified receiver before the original author posts the new program in the same thread:

    @bot /report-upgrade-after-checkpoint <job> <from> <to> <stage> <position> <checkpoint_sha256> <checkpoint_run>

The receiver waits for the current worker to finish. The first new ZIP must have a native timestamp strictly after this post, with its own predecessor strictly before it. The receiver verifies both deliveries, membership, the signed assignment, all earlier commands, and the exact method attachment. A delivered workbook completes the job. The publication journal serializes admission of the ordinary successor and the new method. A restart can repeat a prepared transfer only before the Core HTTP boundary, or reuse the identical frozen request and idempotency key. After an uncertain dispatch, reconcile against Core. A changed or ambiguous native receipt cannot start the replacement.

The source-error classifier has its own reviewed program and transport digests. A handover card authorizes execution of its attached program. Register an independently reviewed package digest before relying on package-specific diagnostic phases or automatic retries for typed catalog errors.

On the first stage of a v4 handover, a complete signed pre-upload calculation failure may retry the selected method and checkpoint with fresh authorization up to three times. The receiver verifies the preceding native receipt, the recorded Core dispatch and the opened writer before fencing that writer under the journal lock. Each replacement writer records its own request fingerprint before Core dispatch. A possibly submitted file, an unmatched failure, or an inconclusive Core dispatch with no exact frozen request stops the retry.

### Verify a participant activation without posting

Read `orpheus_mattermost_draining_workflows` and
`orpheus_mattermost_admit_from_milliseconds` from the receiver's metrics.
A single participant workflow exposes its configured UTC millisecond boundary
throughout the transition. A multi-workflow receiver or an unset boundary
reports zero. Confirm the expected boundary and one draining workflow before
activation. After SIGHUP, require the same boundary and zero draining workflows.
