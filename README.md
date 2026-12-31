<p align="center">
  <a href="https://orpheus-agents.github.io/">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset=".github/orpheus-logo.svg">
      <img src=".github/orpheus-logo-light.svg" alt="Orpheus" width="240">
    </picture>
  </a>
</p>

# Orpheus + Mattermost

A Go connector for Mattermost. It requires Orpheus `v0.6.0` or newer.
It routes thread messages,
prepares conversation context and attachments, delivers clarifications to running
agents, and publishes progress, answers, and output files. For local original
documents, the receiver [confirms delivery](docs/FILES.md#original-document-receipts)
only after checking the published post and every attached file.

The connector has no local database: Orpheus records accepted inputs and execution
history, Mattermost stores source posts and delivery receipts, and AgentBox keeps
workspace files. WebSocket and SSE events accelerate reconciliation; REST replay
restores work after disconnects and restarts. When a protected workflow changes its access
projection, replay skips missing posts from completed runs under the retired
projection and continues processing the thread. Existing delivery receipts stay intact.
On participant routes, a confirmed credential conflict remains terminal for
the exact rejected post versions after a workflow update. The connector checks
the original bot receipt and the input versions. New posts still go through
normal admission. Configuration errors can be retried after a correction.

The connector sends each rendered Mattermost post as a separate item in `messages`.
Its [front matter](docs/CONFIGURATION.md#message-context) includes the author's
Mattermost email and the post's channel ID and name, including linked threads.
Its durable input contract (accepted post IDs and versions, attachment manifest,
and reply settings) is stored in the last item's `metadata`. Orpheus returns this
object in message history and events but sends only each item's `text` to the agent.
External keys identify the thread
and anchor post; they do not replace the accepted input snapshot.

## Trace a Mattermost message

Take the post ID after `/pl/` in its link. In the connector's structured logs,
filter for `msg=message_trace`, `transport=mattermost` and that exact
`message_id` or `reply_id`. Follow events by bot, channel, input and run ID.
A thread root alone is not a request ID. Each mention in a batch has its own
record. Context-only posts do not inherit an answer. Ordinary WebSocket events
and changed thread scans produce separate observations. A replay observation
does not mean a new run or a repeat delivery.
When the feed misses a passive post, the scan records the reason for
skipping it before admission. Within the running process, both paths share
the same post ID and edit time to avoid logging that skip on every poll.
An edit that calls the bot still follows ordinary admission.

For `route/failed/member_unconfirmed`, `member_issue` reports the first mismatch.
`id_mismatch` means the profile ID differs from the requested ID. With matching
IDs, `deleted` means the profile is marked deleted. Otherwise the profile type
differs from the expected type (`expected_bot_got_human` or
`expected_human_got_bot`). No member identity is added. Older events lack this
field and cannot distinguish these cases.

Read `stage`, `result` and `reason` together. A directory grant does not
imply that Core accepted the run. A completed run does not establish delivery.
Only `delivery/sent` confirms a new post. Check the reason to distinguish a
substantive answer from progress, a model command, an access notice or a
failure notice. Each part of a split response has a separate reply ID.
For a split answer, `answer_part` gives the one-based position within the
message and `answer_parts` gives its total part count. A later receipt can
confirm the same part without another post. Look for its `delivery/sent`
event in the same run before interpreting a previous interruption.
With `journal=unconfirmed`, Mattermost returned a matching post, but Core
did not acknowledge the receipt. Subsequent parts wait for reconciliation.
An uncertain result leaves delivery unconfirmed. Never retry a real request
just to diagnose it.

The trace uses the existing JSON logger and its retention. It records only
identifiers, timestamps, part numbers, counts and fixed codes. It does not record conversation
content, attachment metadata, credential values or remote error messages.
If no matching event is available, the outcome is unknown. The trace cannot
reconstruct what happened before it was enabled.

## Chat model settings

On routes without participant model selection, channel administrators and system administrators can post `@bot /model` to list the current selection and the available model and effort pairs. Post `@bot /model <model> <effort>` to select one for new threads in that channel. In direct messages, a system administrator can use `/model`. The bot stores the selection in its own Mattermost preferences. Configure the workflow's base profile and any named variants (`<base>--<variant>`) in Orpheus. Existing conversations retain their selected profile.

## Run

1. Copy `.env.dist` to `.env` and set the Orpheus URL and credentials.
2. Copy `workflows/assistant.md` into an ignored `workflows.local/` directory and
   set `WORKFLOWS_DIR=workflows.local`. Edit its YAML front matter and Markdown
   instructions. Under `mattermost`, set `base_url` and `token_env` (the name of
   the ENV variable holding the bot token). Set `reconcile_from` once to your deployment's UTC cutover time.
3. Use a Linux AgentBox template with `python3` (3.9 or later). File hooks are
   embedded in the connector and installed automatically; no template rebuild or
   pip dependencies are needed.
4. Configure the Orpheus profile and service catalog. Include the Mattermost
   token's ENV name in a service or `HARNESS_ENV_ALLOWLIST` on API and worker,
   and supply its value to the worker for file hooks. Select tool services in
   the workflow's `services`, for example `services: [gitlab]`. Optional
   `env_from` adds individual ENV names. The connector does not need tool values.
5. Run `make start`; use `make stop` to shut down.

Process settings come from ENV. Mattermost URL and token reference, workflow policy,
and agent instructions live in the same Markdown file. The connector discovers
the bot ID and username through `/users/me`; no source ID, expected bot ID, or
mention-alias setting is needed.

`AGENTBOX_API_KEY` is optional. When set, the connector prepares attachment
clarifications immediately through SDK. Without it, text clarifications remain
immediate and batches containing files wait for the next run's `before_run`.
`AGENTBOX_API_URL` optionally overrides the SDK endpoint. Incoming/outgoing files
through ordinary hooks work without these variables. There is no automatic SDK
recovery of output manifests, reupload, or pause sweep.

Optional `transcribe_voice: true` workflows transcribe audio attachments before
admission through a configured HTTPS speech endpoint. The transcript stays with
its author and original attachment; credentials remain in the connector.
Local-policy workflows use their own input processor so masking still precedes
model access. See [voice configuration](docs/CONFIGURATION.md#voice-input).

The application does not read `.env` itself; Docker
Compose supplies it. See [configuration](docs/CONFIGURATION.md) and the
[sandbox file protocol](docs/FILES.md).

Before a new run, the file hook checks the input history against the
requests accepted by Orpheus. It reports unavailable files and unverified
batches in `current-run.json` and keeps verified input available. Recovery
does not download an attachment or send a message.

An [approved file script update](docs/FILES.md#updating-file-scripts)
keeps the existing session and workspace. Deploy Core with the approved
transition and the submission journal first. The next eligible task applies
it during admission. The receiver checks the journal across restarts before
selecting any input for that thread.

To update skills between runs, configure the standard Mattermost file hooks
in the workflow front matter. Both fields are optional for existing workflows.

```yaml
sandbox_template: assistant-next
skill_bundle_sha256: "<64 lowercase hex characters>"
compatible_sandbox_templates: [assistant-previous]
```

Use the SHA-256 of the exact UTF-8 manifest bytes built by Box. The receiver
adds `# orpheus-skills-sha256=<digest>` immediately after the shebang in
both commands. New sessions use the current template and the marked pair.
Local and connector-input hooks remain separate and cannot use this option.

List only reviewed previous template names. The list requires a digest.
For a retained workspace, the original revision must match the actual
template returned by Core. The first and latest run must match the workflow
with only a listed template or the current template and known file commands.
Keep the workflow revision, profile, instructions and policy unchanged.
Each new task still checks its audience and permissions. A scope change
keeps the normal clean-session boundary.

Deploy Core first. Approve the command transition and configure
`[[skill_bundles]]` for the namespace, profile, physical session template,
both marked command hashes before wrapping and the manifest. Core verifies
the package and applies the change during the next eligible run. The receiver
preserves the prior input index, reserves the request once and skips an
already installed pair. For a return, approve the reverse transition with
its own manifest and digest. Include the outgoing template in the compatible
list and keep the original physical templates eligible. Reconcile pending
attempts before switching releases. Removing the digest cannot undo an update.

A signed skill transition includes the input digest and ordered post versions
in the reservation. Core alone determines the final refusal. On restart,
match the original session, request and post versions before recovering a
missing notice. Recheck the audience before delivery. A failed reservation
by itself never permits a retry. If Core also confirms loss of the sandbox
for that exact reservation, an edit still requires a valid grant. A changed
request cannot use the grant for the original post. Ask the author to send
a new message. Keep a compatible receiver while reconciling pending notices.

Suggested workflow text:

> Do not edit input files in place. If you need to attach a result, read
> `.orpheus/mattermost/current-run.json`, put the completed file in its `outbox`
> using an atomic rename, and then send your final answer. The connector
> attaches outbox files to the last answer of the run.

Binary commands: `serve`, `validate`, `healthcheck`, and `export-checkpoint`. The embedded Python
script handles `prepare-input`, `export-output`, and SDK `import-input`.
File hooks upload files but never create Mattermost posts.

For recovery after sandbox deletion, see [session continuation](docs/CONTINUATION.md).

## Transferring a channel

A disabled workflow can import an [admission checkpoint](docs/ADMISSION_CHECKPOINT.md)
from a drained previous transport. It preserves consumed IDs and the inclusive
replay boundary, and starts a clean ownership period. This is not a switch
command or a live handover acceptance. The read-only `export-checkpoint` command
verifies native history and delivery receipts for a return to the previous transport.

## Development

Docker, Compose, and Make are required. Go 1.27 and pinned checking tools run in
containers.

```sh
make fix gofix check
make smoke
```

`check` includes offline Python file-protocol tests and Go/Python integration
tests. It also covers formatting, `go fix`, module consistency, `go vet`, golangci-lint,
hadolint, dead code, unit/integration tests, the race detector, govulncheck, Trivy,
and compilation. `smoke` validates configuration, readiness, and graceful SIGTERM
using the production image and local mock dependencies.

## CI and releases

After merging into `main`, wait for this project's exact SHA to appear in the
[latest verified manifest](https://github.com/borozdmu/ai-agents-releases-ci/blob/latest-verified/latest.json)
before releasing. If it is absent, inspect the
[`cross-repository.yml` run history](https://github.com/borozdmu/ai-agents-releases-ci/actions/workflows/cross-repository.yml)
for pending product CI or cross-repository failures. To run it manually, select
**Run workflow** on `main` with `latest: true`; add `force: true` to retry after a
failure. A previous success does not verify a new SHA. This check itself
installs nothing.

Merging to `main` does reach production: once the SHA is verified and built, the
deploy agent updates Mark's receiver (`ec-live-mark-connector-1`) when it is idle.
The receiver restarts briefly and rolls back automatically if it does not come up.
Every merged commit is deployed this way, including documentation-only changes.
Only Mark's receiver is automatic. CXAssist and other Mattermost connections are
still installed manually with separate approval. See the
[deploy agent guide](https://github.com/borozdmu/ai-agents-releases-ci/blob/main/ops/deploy-agent/README.md#mattermost-марка).

Pull requests and pushes to `main` run `make check` and `make smoke`.
Pushing a version tag such as `v0.1.0` builds and publishes
`retailcrm/orpheus-mattermost:0.1.0` for `linux/amd64` and `linux/arm64`.
Tags run the publishing job without repeating branch checks. Tag a reviewed,
passing commit. Docker Hub authentication uses the `DOCKERHUB_USERNAME` repository
variable and `DOCKERHUB_TOKEN` secret.

## Manual acceptance tests

External services and their credentials are never used in CI. Manual tests use
build tag `live`; `make test-live` reads the ignored `.env.live` file.
Set `MM_TEST_URL`, `MM_TEST_BOT_ID`, `MM_TEST_CHANNEL_ID`, and
`MATTERMOST_BOT_TOKEN` for the Mattermost transport test. The channel must be named
`dev-test-group`; the test creates and deletes its own posts and uploads.
For the agent scenario, also provide `ORPHEUS_TEST_URL`, `ORPHEUS_API_KEY`, and
`AGENTBOX_API_KEY`, with an Orpheus profile named `live` and an AgentBox template
named `codex` that runs the image-capable agent. This test creates disposable sessions and uses
the same embedded hooks as production, without installing a connector binary.

With `AGENTBOX_API_KEY`, `TestLiveSandboxFileHooks` also checks file preparation,
SDK clarification import, output publication and memory pause/resume directly on
the stock `codex` template, without requiring an Orpheus worker or model call.

The agent test covers image recognition in the initial run, clarification,
resumed run and linked thread, plus output-file delivery and publication replay
with fresh connector objects. Memory resume requires a template rebuilt with
envd `0.6.16` or later. Orpheus `v0.2.0` includes the hook polling fix and the
batched message API.

See [acceptance testing](docs/TESTING.md) for worker crash injection, offline fault
coverage and the 1,000-thread recovery workload. A passing local suite does not
establish compatibility with a different template or agent profile.
Supported limits and file-error behavior are documented in [FILES.md](docs/FILES.md).

## Progress history and model cost

With `BOT_FEEDBACK_SINCE` set to a Unix timestamp, newly accepted runs publish a
working post and user-facing agent progress. These short messages stay in the
thread after success, failure or cancellation. The connector never deletes
progress after an answer: Mattermost displays live deletions as "message deleted"
placeholders. Delivery receipts prevent duplicate progress and final answers
after retries or restarts. Restarting does not replay terminal progress. Typing
is refreshed every four seconds independently of model events.

`BOT_COST_FILE` points to a read-only JSON file with dated `fx` USD/RUB rates and
per-million-token `models` prices (`input`, `cached`, `output`). The final message
contains a model-cost estimate from run usage. Cached input replaces normal input;
reasoning is included in output. Missing usage, prices or a recent exchange rate
produce an explicit unavailable message. This is a standard short-context model
estimate, excluding cache-write surcharges, tools, sandbox compute and taxes.
Exchange rates are selected at run creation in Moscow time. Persisted final
receipts freeze the footer for retries. Pre-cutover runs keep their original
rendering, so existing immutable receipts remain valid.

On hosts with exhausted Docker default address pools, set `SMOKE_SUBNET` to an
unused explicit subnet for the temporary smoke-test network. The test removes
only the network and containers it created.

### Local tools and approved output files

A workflow with `access_context.local_services: true` installs only clients supplied
by its selected services. Each `ORPHEUS_LOCAL_TOOL_<NAME>` variable contains a
base64 JSON object with `directory`, `source_b64`, and `sha256`. Directories are
single hidden workspace directories; every client receives a private
`current-run.json`. The hook has no Mattermost credential or source attachment.
Unselected, modified or escaping tool definitions fail closed.

`access_context.local_provider_context: true` also forwards the observed identity
and reader projection to selected credential providers. It requires local services
and a `scope_context.policy_space_id` ending in `.` followed by the configured peer
bot ID. The peer must still be observed in the exact channel audience; it cannot
author inputs. Its separate peer field is omitted from the provider envelope.
Transport credentials remain absent, and local input processing is unchanged.

`local_before_run_python` is optional trusted administrator Python, not message
content. It runs only after the standard local initialization succeeds. It requires
local services, has a 64 KiB source limit, forbids NUL, and must fit the 64 KiB
encoded hook limit. Initialization or bootstrap failure stops the run. It does not
replace the local export hook. Changes invalidate the workflow revision.

`access_context.local_files: true` additionally requires exactly one selected tool
with `after_run: true`. The after hook runs its service-pinned bytes, ignoring
workspace edits. Before each run, local initialization moves that tool's earlier
`files/` folder to `previous-runs/`, so a continued session exports only new results. The tool must seal its approved results in the host relay.
The connector obtains that manifest and bytes only through
`/run/orpheus-output/output.sock`, verifies identities, size and hash, rechecks
the accepted assignment and native address before each participant upload and publication, and uploads using its own token.
Only the relay's text derivative formats are accepted, unless
`access_context.local_files_original: true` is set: then the connector accepts
the relay's verified original XLSX, DOCX, PDF, CSV, TXT or MD files under the
agent's own names (no path separators or leading dot, unique, up to 10 MB each).
Choose it only with a relay that validates formats itself and for an audience
entitled to the full documents. Existing bot receipts
prevent duplicate uploads after reconciliation. Incomplete exports are not
published. Transport secrets and original Mattermost input files never enter this output path. A run keeps the `local_files_original` value accepted with its input, also after reconciliation or transfer.
A signed corporate workflow with `connector_input: true` uses the same pinned
prepare and export hooks and this output path when `local_files` is set.

The accepted input freezes whether the run exports local files. Reconciliation
also recognizes the exact pinned local export hook in immutable session history
for inputs accepted before that flag existed. Enabling output files later does
not reinterpret old hookless runs or add failure notices to delivered answers.
Runs admitted with local files still require a complete export before publication.

## External agent memory client

A selected static service can provide `AGENT_MEMORY_URL`, `AGENT_MEMORY_KEY`,
`AGENT_MEMORY_CLIENT_B64`, and `AGENT_MEMORY_CLIENT_SHA256`. Before each run,
the file hook verifies the bundled client checksum and installs it as
`.agent-memory/memory.py`, together with a private current session/run context.
The service key remains in the selected service environment. Without these
variables the hook behaves as before. Partial configuration or a bad checksum
fails preparation. This does not enable or expose Mattermost history or files
across channels; the common factual store and agent policy live outside this
connector.

## Deployment notes for cost-enabled builds

Builds with `BOT_COST_FILE` support need read access to the cost file and traversal
access to its mounted directory. See [cost-file permissions](docs/COST_FILE_PERMISSIONS.md)
for installation, repair and acceptance checks. This guide applies to the
cost-enabled runtime; it does not enable that feature in other builds.

### Confirm members against the account directory

Set `access_context.verify_account_cards: true` on a protected workflow and
set `scope_context.agent_id` to the agent registered in the account directory.
Configure `ORPHEUS_ACCOUNT_DIRECTORY_URL` on the receiver with the trusted
HTTPS endpoint ending in `/internal/v1/call`. Assign its dedicated
`ORPHEUS_ACCOUNT_DIRECTORY_TOKEN` the `external.confirm_audience` method. Bindings
with registered bot recipients additionally require the read-only
`external.confirm_bot_audience` method; neither method edits identities or grants.
The receiver checks every observed human's stable Mattermost ID, expected
internal account and agent grant. An unknown account, denial or unavailable
directory blocks admission. Bot and peer checks remain part of the binding.
The directory credential stays with the receiver.

For shared Box roles, the common assignment and complete current-reader checks,
see [corporate bindings](docs/CORPORATE.md). Public-team access is explicit and
fails closed unless unrestricted membership visibility is proven.

Corporate bindings can include several [registered receive-only bots](docs/CORPORATE.md#registered-bot-recipients).
Their owners participate in the common data scope; the bots retain separate
reader identities and cannot author inputs or trigger model runs. Operators
must confirm each source account, bot registration and owner before activation.

### Ordinary text conversations

Для роли с проверкой участников через Provider можно указать
`access_context.service_recipient` — идентификатор служебного бота
Mattermost. Приёмник проверяет, что это действующая учётная запись бота.
Она может видеть ответы, но не может быть автором запроса или добавлять
права участникам. При входе или выходе бота до публикации приёмник
удерживает подготовленный ответ и файлы. Все люди проходят проверку
назначений, включая групповые личные беседы в текстовом режиме.

A resource-free workflow can set `access_context.ordinary_agent_use: true`,
`channel_only: true`, an identity namespace and its own bot ID. Give it a
distinct workflow ID, an audited role profile, a clean sandbox template and the
approved role instructions. Leave the workflow body empty when the role instructions
are registered in the Orpheus profile. Disable link expansion and commentary. Leave its
room lists, identity projection, external services, environment and memory
empty. Explicit existing workflows retain their state and routing priority.

The connector observes the destination and full current audience via Mattermost.
For a public channel, enable `public_team_audience` only where the receiver can
validate the complete team roster. Private channels, DMs and group DMs require
two matching complete channel membership scans. In every case the channel must
confirm that it is local and active. The shared authorization service decides
whether the human author and this audience can use this specific agent.
It receives the observed account IDs and types, the destination and a timestamp.
The connector checks the matching request ID, purpose and observation digest.
Each submission and each new reply fragment requires a fresh decision.

Only the initiating text enters a fresh session. A mention with an attachment
or above the input size limit gets a fixed rejection notice instead. The notice
needs the same fresh agent-use decision and consumes the mention, so later
mentions in the thread proceed. Ordinary mode has no
attachments, previous workspace, business services, provider context, action
credentials or access to transport secrets. A workflow declaration does not
prove that its model profile or sandbox image is clean. Verify their effective
configuration and image before enabling the workflow. A deployment also needs
its own provider registration and explicit agent-use entitlements. This mode
does not authorize disclosures from protected sources or actions on behalf of
the author.

## Participant routing

Set `participant_routing: true` on a corporate bot workflow without
`include_ids`, `exclude_ids`, `chat_access` or predefined human mappings.
The workflow needs verified account cards and the agent's audience policy
space. Keep the existing channel type settings, mention trigger and disabled
link expansion. Explicit channel settings and denials retain priority.

The receiver binds each request to the actual conversation. It resolves
the complete current audience through the directory and signs the assignment.
A public channel needs team-wide visibility and a matching team revision.
An incomplete membership, an unconfirmed local channel or a failed directory
lookup blocks the protected run. Recovery keeps the original channel and
cannot use the generic workflow to reopen a reserved conversation.

In a group message or private channel, an earlier mention from a former
participant can wait while a current participant makes a separate request.
The receiver confirms every current reader before starting the new run.
The original stays in Mattermost. Only its version digest travels in the
connector metadata. When the author returns, the exact mention and files
go through fresh admission in an isolated session. A pending audience
check for a new question or a model command creates no public rejection
receipt. An uncertain submission still requires reconciliation with Core.

Mattermost reports a local channel with either `"shared": false` or an
explicit `"shared": null`. A missing field cannot establish locality.
The receiver blocks shared channels, malformed values and duplicate flags.
This check also covers ordinary audience reads, report delivery and file
permissions. A local channel still needs a complete audience and all applicable
directory and Provider checks.

Provider selects the optional services for all current recipients at admission.
The old `participant_tools` list remains part of historical configuration and
cannot grant, deny or activate a tool. The connector uses the authenticated
Core catalog (`GET /api/v1/services`) to check installation only. A missing
installation logs `tool_not_installed` and leaves other grants usable.
An unreadable catalog logs `service_catalog_unavailable`. The connector never
infers permissions from the installed catalog or retries an uncertain submission
with a different service set.

### Personal schedules on participant routes

Provider asks the receiver for the original conversation at
`/internal/schedule-audience/v1` and for a signed route at
`/internal/schedule-route-proof/v2`. Both use the receiver's audience endpoint.

Set `ORPHEUS_MATTERMOST_SCHEDULE_SOCKETS=1` for direct local access.
Mount two empty directories owned by the receiver (UID 65532, mode 02750),
each with the group of its own client. The receiver creates `witness.sock`
with mode 0660 in each directory, using the existing request handlers.
Provider uses `/run/orpheus-mm-schedule-audience` for audience and route
proofs. Box uses `/run/orpheus-mm-native-witness` for occurrences and
assignment signatures. Swapped routes are rejected. Both endpoints must
be ready at startup. The default configuration leaves them disabled.
The receiver identifies the active Core assignment, author, chat and root
post. The caller cannot choose a thread. A direct message has one human
reader, the author, and the authenticated bot. Work confirms the installation
separately. The receiver neither grants membership nor requires Telegram.

The read-only directory `/run/orpheus-schedule-audience` holds per-source
`<source>.request.key`, `<source>.response.key` and `<source>.proof.key` (distinct
hex-encoded keys and Ed25519 seed). Core uses a separate binary key at
`<source>.<workspace>.<key-id>.witness.key`. Keep both directories root-owned
and grant the receiver read access only to its own files.

For each new occurrence Box must publish the approved registration in
`/run/approved-schedule-occurrences`. The receiver checks the original root,
current participants and owner. It returns an assignment, then signs the
exact Core session request at the occurrence's `/assignment-request` endpoint.
Core independently confirms the signed assignment. A changed registration
or missing approval stops confirmation. Legacy schedules keep their approved
destination, owner and workflow revision. Each occurrence checks the current
readers and their rights. The legacy `ReadersDigest` describes the audience
at registration and grants no access. Signed assignments remain bound to
the readers checked at launch. These endpoints create no jobs and send no
messages.

### Current readers for a completed schedule

Before each text part, Provider asks the receiver for
`POST /internal/v1/schedule-delivery/audience` through the local audience endpoint.
The transport must preserve the exact request and response bytes, localhost host,
and `X-Schedule-Delivery-MAC` header. The request names the workspace,
schedule, occurrence and payload digest. It cannot supply an owner, route,
reader list or final message.

Box must publish the same protected accepted-pair record as for Telegram at
`/run/approved-schedule-deliveries/<occurrence>.json` with an empty
`FileJobID`. Keep the original occurrence registration available for the
comparison. Use distinct hex keys in `/run/orpheus-schedule-audience` named
`<source>.<workspace>.delivery.request.key` and
`<source>.<workspace>.delivery.response.key`. A missing record or key blocks
the response.

For participant schedules the joint snapshot starts at the original Box
registration's `AuthorizedAt`. The receiver checks the freshness of the
Mattermost membership read separately. Its launch revision binds the issuer
key, dispatch, slot, Core settings and original root.

After a restart the receiver reads the completed Core message and checks the
current channel, root, readers and employee accounts again. It compares the
entire assignment at the original snapshot time with the `AssignmentDigest`
in the protected Box record. The delivery approval has its own expiry and
cannot renew the launch. A different issuer or audience, a missing original
registration or an unreproducible digest stops delivery. No new assignment
or run is requested. Provider checks current rights. Only Box can send the
message and record its receipt.

### Keep an admitted run through delivery

For ordinary signed participant requests, the receiver signs both Core admission
paths and sets `continuous_run` before sealing the assignment. Provider decides
permissions for the full audience at admission. A new task needs its own
assignment. The accepted task retains its original permissions through renewal
and answer delivery. Before uploading files or posting, the receiver verifies
the sealed assignment, bot, original channel, thread and local channel type.
For every ordinary signed continuous participant answer, the receiver
also compares the complete current audience with the signed roster and
checks the readers before publication. This includes the two reviewed
Counsel requests. A registered receive-only bot can read a reply but
cannot submit a question, approve an action or grant access.

Enable this receiver only after Core accepts audience_revoked and
send_not_started for each of these assignments. A confirmed change of
readers or a revoked permission closes the remaining parts of the answer.
A temporary failure to observe membership or verify permission defers
publication. Only the current sender can record send_not_started after a
claim and before attempting a post. Neither outcome resubmits the question.
Independent questions in the same thread can proceed. Scheduled delivery,
decision cards, isolated replies and reports retain their existing checks.

For these answers verify the signed route first and claim the actual post
or repair part before observing readers for delivery. Verify readers under
that claim before any upload and again immediately before Create. If Core
cannot acknowledge a denial, the bot also tries its private refusal receipt
and checks it by reading it back. This opaque receipt can only veto the
corresponding run. It cannot grant access or settle a send.

Even if both denial writes fail and the process dies, the original claim
survives. Hold that part and other pending parts of the run. A restart
must never turn sending or uncertain into send_not_started. Only a verified
native receipt may settle an ambiguous attempt. A failed membership check
before any outgoing write can be marked send_not_started by the claimant.
A failed attachment lookup after a confirmed post is retried by verifying
the same receipt, without creating another post or uploading again.

Core records an attempt in the existing session operations journal before
Mattermost receives a post. Only the winning claim can send. A missing response
holds that part and the rest of the answer across restarts. A verified receipt
can resume the remaining parts. A confirmed post stays final after deletion.
An explicit rate-limit rejection permits a new claim. Unknown and permanent
failures remain visible in the run's delivery records and technical trace,
without posting another notice or blocking independent tasks.

Drain the previous receiver before switching. Its completed assignments have
no durable attempt record and remain history. If an earlier run is still open,
stop the rollout and let that receiver finish. Preserve prior history namespaces,
the original replay boundary and deferred roots. Changing the supported channel
types or queue concurrency alone does not reset a private thread. Reopening
file references requires the same thread, an unchanged source post and coverage
of all current readers by the original grant. Public references stay on their
original team. Static pre-migration imports retain their private-channel scope.

Set `admit_from` to a fixed UTC millisecond before draining the previous
receiver. The rollout must abort if that receiver accepts another request.
New posts at or after this instant, including those created while the process
is stopped, are eligible for admission. Prior posts can still supply context
and authorized attachments. Never move `reconcile_from` to activate a channel
type or new permissions.

### Hold unanswered roots during a cutover

Keep the original posts in Mattermost. Before switching, reconcile pending
inputs against the source, verify that Core has no accepted runs or outstanding
deliveries, and save the workflow. Set `reconcile_from` one millisecond after
the last held input. Check that the existing process has applied the boundary
and that the queue is idle. Stop the rollout on any discrepancy.

For a verified private participant workflow, `deferred_root_sha256` can
identify unanswered original posts. Each entry is the lowercase SHA-256 of
`bot_id:channel_id:post_id:author_id:create_at:message` with the original timestamp in
milliseconds and the original UTF-8 message. Store only the hash. These receipts cannot route messages or grant permissions.
A root before the boundary can supply attributed context for the first new
explicit request in its own thread. The new message determines the author
and the invocation ID. An edited, deleted, automated or file-bearing root
cannot be restored this way. Preserve attachments in the source and verify
their separate access policy. Never automatically resubmit previous jobs.

If Core reports a changed data scope on an ordinary continuation, the
connector starts a clean session from the selected posts. A follow-up
admitted under the single-author rule keeps its place without another mention.
During a [file script update](docs/FILES.md#updating-file-scripts), Core
reserves those posts against replay. A confirmed scope change in that
reservation lets the next independent participant request start clean,
including after a restart. The connector checks the audience and available
tools again. See [protected sessions](docs/CONFIGURATION.md).

If a participant sandbox disappears during a new run request, Core can
record a pre-admission `409 session_unavailable` in `session_refusals`.
The receiver checks accepted history first, including after a restart.
It rechecks the author, audience, tools and files against the unchanged
question and original assignment. Only a unique, unexpired refusal for the
latest completed run can authorize one replacement session. Core consumes
the reference when it accepts the replacement. Capacity errors, uncertain
responses, reports and file script updates cannot authorize this transition.
Upgrade Core first and reconcile pending refusals before rolling back.

For protected group requests, a final HTTP 403 with `service_access_denied`
or `input_subject_denied` ends only the refused input versions. The receiver
saves their fingerprints in the bot’s private Mattermost preferences and
reads them back before logging `access_refusal` with an opaque receipt.
It posts no access notice to the group. New or edited requests still need
their own admission. Transient errors never create this receipt. An older
receiver that only recognizes public notices cannot recover these receipts.

For a workflow with `retry_thread_access: true`, an explicit 403
`service_access_denied` on a new run in a previously accepted thread
triggers one fresh admission for the same identities, audience and scope.
In direct messages a second refusal delays the notice until two minutes
after the refresh. The receiver waits without
reserving a run slot. First contact, uncertain outcomes, credential
conflicts, local policies, reports, active runs and replacement sessions
do not use this retry.

With `participant_models: true` on a participant route, a verified member
may use `@bot /model` or send `/model` in a direct message. The receiver
checks the entire current audience before showing or changing a selection.
The catalog hides GPT versions below 6.0 and includes other model families. An explicit selection must match a configured profile and effort for this agent. The choice applies to the next task in the channel, including existing threads. A running task keeps its model.

If Core rejects an incompatible selection, the bot asks the user to choose
another model with `/model` and send a fresh request. Attachments stay intact.
After a restart, the receiver reconciles Core's `model_refusals` with the
original post versions and delivery receipts. Only a missing notice can be
retried. A new question remains eligible. Before rolling back, check that
the receiver and Core can still reconcile any outstanding refusals.

### История при объединении сценариев

В `history_namespaces` общего сценария с `participant_routing` можно перечислить прежние имена сценариев этого бота. Приёмник ищет сохранённые диалоги по идентификатору источника и чата. В Mattermost он учитывает и корень ветки. Новые разговоры получают текущее имя. Прежнее имя сохраняет связь с историей. Состав участников и доступ к инструментам определяются заново. Изменение набора имён требует перезапуска после завершения активных задач и сверки очередей.

`history_file_policy` identifies the retired policy space and its card verification flag. In a private channel, a fresh participant session can recover delivered trigger files from the same thread before the cutover. The connector matches the old identity digest against current directory bindings, checks the audience and original post version, and uses the normal file download path. It never imports an old sandbox index or replays the old request.

For completed reports, see [delivery confirmation and private imports after a participant migration](docs/REPORT_JOBS.md#delivered-reports-after-a-participant-migration).

For current private threads the receiver can also recover an unchanged original
attachment after a tool change. All current recipients must be covered by the
prior assignment. A change to an unrelated service does not revoke the file.
The receiver rechecks the thread and signs the rebuilt input after a definitive
service scope conflict. For a private response with a service recipient,
remaining readers must match their original account identities. A new reader
or a switch to a public channel still prevents publication.

## One-time confirmation

The original author replies in the same thread. Copy the full affirmative or negative response with its question ID from the prompt. A bare yes never authorizes an action. Orpheus checks the existing permission again before accepting the decision. Do not retry an action if its result is unknown.

## Подтверждённый ответ Counsel при расхождении профиля

Если автор остаётся в группе P или G, а проверка профиля другого читателя дала
`member_unconfirmed`, приёмник может обработать один адресованный боту текст
в отдельном сеансе. Для этого нужны согласованные версии ядра и Provider,
подтверждённый автор и действующее решение независимого рецензента.
Без решения исходное обращение остаётся в истории для штатной повторной сверки.

Приёмнику нужны открытый ключ рецензента `ORPHEUS_MM_REPLY_REVIEW_PUBLIC_KEY`
в Base64 и каталог решений `ORPHEUS_MM_REPLY_EVIDENCE`, доступный только для
чтения. Файл `<InvocationID>.route.json` содержит область, адрес назначения,
время выдачи, срок действия и подпись Ed25519. [Проверка](internal/service/reader_authority.go)
связывает решение с конкретным автором, вопросом и редакцией привязки.
Приёмник не подписывает решения. Область `question_only` допускает ввод только
из текста вопроса. Для `author_sources` нужен существующий личный диалог D
именно с автором, которому разрешён Counsel. Выбор сохраняется в задании.

Подпись маршрута не разрешает публикацию ответа. Приёмник повторно сверяет
получателя и решение Provider. Ядро проверяет фактическую изоляцию и разрешение
на точный ответ. Запрос одной отправки включает отпечаток текста. При неизвестном
результате отправки приёмник ищет штатную квитанцию и не отправляет заново.
У сообщений `message_trace` исходная ветка служит для связи с обращением.
Личный адрес и содержимое переписки в журнал не передаются.

Для уже готового результата прежняя подпись служит только для сверки
задания на момент зафиксированного ядром принятия. Разрешение на новый
запуск по истёкшему заданию не выдаётся. При выдаче приёмник и ядро
повторно проверяют условия. Отдельное подтверждение
`mattermost-reply-delivery.v1` действует только во время запроса выдачи
для совпадающих сеанса, запуска, итогового сообщения, попытки и текста.
При остановке процесса подтверждение утрачивает силу. Результат и
квитанция сохраняются в ядре.

Если по уже принятому вопросу ещё нет решения для первой выдачи, следующее
явное обращение в той же ветке проходит свою проверку без ожидания старой
выдачи. Обычный ответ доступен после подтверждения всех читателей. Приёмник
не добавляет в новый запрос изолированное обращение или его ответ.
Если исход отправки неизвестен, сохраняется прежний порядок сверки квитанции.
