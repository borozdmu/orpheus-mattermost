# Sandbox files

File operations use an embedded Python 3.9+ standard-library script. `before_run`
ships a compressed copy through the Orpheus hook API and atomically installs it
at `.orpheus/mattermost/code/<sha256>.py`. `after_run` verifies the installed bytes against the hash before executing them.
SDK clarification import bootstraps its matching script with `python3 -I -c`,
leaving stdin available for file records. Different script versions coexist.
There is no connector-specific template installation or runtime package download.
The full hook body counts toward the Orpheus API request size limit.

Failed hooks write their stage and a safe reason to stderr, visible in Orpheus
hook output. For example: `stage=bot_verification; HTTPError: HTTP 401`.
Diagnostics distinguish configuration, JSON, identity, DNS, TLS, timeout,
filesystem, preparation, import, and export failures. They include HTTP status,
OS error codes, and fixed protocol validation messages; they exclude credentials,
URLs, paths, HTTP bodies, file contents, and tracebacks. Hooks still exit with code
`1` and Orpheus records `hook_failed`.
SDK clarification imports use the same format. Because they are not Orpheus hooks,
the connector accepts one bounded diagnostic line of that exact format and writes
it to its structured log with workflow, session and run identifiers when the
import process fails. Other stderr is discarded.

Workspace files live under `.orpheus/mattermost/`:

| Path | Purpose |
| --- | --- |
| `input/files/<file_id>/<safe_name>` | Original file verified by size and SHA-256 |
| `input/batches/<anchor>/request.json` | Frozen preparation request |
| `input/batches/<anchor>/manifest.json` | Actual paths, hashes, and per-file errors |
| `runs/<run_id>/input-index.json` | Previous index and newly delivered batches |
| `current-run.json` | Current run, input index, and outbox |
| `output/<run_id>/outbox/` | Completed agent artifacts |
| `output/<run_id>/sealed/` | Atomically completed immutable snapshot |
| `output/<run_id>/upload-manifest.json` | Confirmed Mattermost uploads |

## Updating file scripts

The receiver compares the original workflow revision with the same workflow
hashed using the reviewed predecessor of `files.py`. All other revision inputs
stay in the comparison. Normal sandbox availability, audience, permissions
and service selection still apply. Local and connector-input workflows keep
their original credential-free hooks.

Deploy Core first. Approve the exact old and new Mattermost command pairs
in Core's `file_script_updates`. Check the hashes against the release builds.
For sessions with service installers, compare the first command using
`file_script_before_run_sha256`. The update itself pins the complete stored
`before_run` and `after_run` strings, including installers and line endings.
Core preserves the service programs when replacing the connector commands.
The session must also expose `file_script_attempts`. An empty list means the
journal is available. A missing field stops the script change.

The receiver waits for a new task after the active run ends. Only that
`CreateRun` carries `file_scripts`. Verify the same session and sandbox IDs,
the new pair and the accepted input in Core history. Before sending this
request, the receiver reserves the original trigger posts in Core's operations
journal with the same idempotency key and the SHA-256 of the exact request
body. Corporate requests sign the reservation and the run separately. Only
the caller receiving `submit: true` may send the prepared run once.

On recovery the receiver checks history and all reservations for the thread,
including sessions whose sandboxes were deleted. No reservation state allows
replay, even after a refusal, a lost response or a change in batching. A
reservation alone cannot stand in for the accepted input. Independent posts
remain eligible. Reconcile unresolved attempts before rolling back either
component. Keep both sides able to read the journal.

For participant requests, Core records a confirmed `409 service_scope_changed`
as `status: failed` with `reason: service_scope_changed` in the reservation.
The receiver reads it from Core on every reconciliation, including after a
restart. It matches the request key to the thread, original anchor, session
and latest run. The approved update must still be due. No reserved post may
already be accepted or overlap the new request.

Only the next independent input can start a clean session on this evidence.
It goes through the usual audience, tool and file checks. A local error,
an unknown outcome or an old `failed` entry without the reason leaves the
ordinary session selection rules in effect. Never resubmit the reserved posts.

To return, approve the reverse transition separately. Build the receiver
with the previous scripts **and their input format**, keeping the update
protocol and pinning the installed pair as its reviewed predecessor. For
clarifications with files, the previous scripts expect manifest paths in
`delivered_batches` and no `previous_batch`. Test a continuation with a
delivered attachment before rollout. A receiver predating this protocol
cannot request a reverse transition. The next eligible task follows the
same checks.
The manifest's `request_hash` covers the exact bytes of `request.json`, so
the previous scripts can verify batches written during the update.

## Incoming files

`before_run` prepares files from the accepted batch. A new run in the same session
adds files from new messages, including passive context preceding a mention.
Existing files survive a pause until Orpheus deletes the sandbox. After deletion,
a new session rebuilds attachments from available Mattermost sources. Files that
existed only in the old workspace are lost. See [session continuation](CONTINUATION.md).
A reference to an older attachment verifies its cached bytes and restores a
missing or changed copy;
it does not download the entire history again.

Preparation checks the current post and its post-scoped attachment list, then
downloads the exact file ID. A transient GET failure may be retried once. Denials,
redirects, changed associations and server retry delays are final for that attempt.
A failed file carries a stage and a safe reason in its manifest. The same reason
and file position are recorded even when the rest of the hook succeeds.

Operators can use `check-accepted-file -workflow ... -channel ... -root ... -run ... -post ... -file ... -sha256 ...`
to test a previously delivered protected trigger. Supply the digest from the original
artifact. The command authenticates the configured receiver, matches the immutable
Core input and current post version, and rechecks the actor and original audience
before reading and after hashing. It prints only the confirmed size and digest.
It creates no runs, posts, files or credentials.

The post's YAML front matter lists incoming files and their expected local paths.
The hook prepares them before the agent starts; a missing path means the file
could not be opened. The manifest and index are internal recovery metadata, not
required reading for the agent. Images from both the main thread and linked threads
can be opened with `view_image`. Same-thread links do not expand the thread again;
an explicitly referenced post omitted from earlier context is included once.
A previously delivered post can be referenced again with metadata only, so its
file paths are restored without repeating its text.
Cards in `props.attachments` are text context, not uploaded Mattermost files.
During continuation, the connector does not automatically feed its own answers or
notices back to the agent. Explicit references and initial context in a replacement
session can still include those posts and their files. Optional history is reduced
to the request/ENV budget with an omission notice before an input is rejected.

With optional `AGENTBOX_API_KEY`, clarification attachments are prepared by the
connector and installed through SDK stdin, one file at a time. A bounded JSON
request and per-file metadata precede raw file bytes; no batch-sized base64 JSON
is built. Only a complete, validated stream commits the manifest. Import inherits
the hook timeout and closes abandoned stdin to release the batch lock. The connector supplies the matching script with each SDK invocation; the
import protocol is internal.
Each file batch has a separate manifest and does not overwrite the running agent's index or `current-run.json`. Once delivered,
the batch enters the next run's input index. Text-only clarifications need neither
SDK access nor a separate manifest. Without the key, batches with files wait for
the next run's `before_run`; text and attachments are not split or silently dropped.
Preparing files does not establish that Orpheus accepted or delivered the input.
Each run accepts at most 32 clarification batches containing files, counted from
Orpheus admission history across connector restarts. Pending, uncertain, delivered,
and rejected admissions all consume this quota. Text-only clarifications do not.
At the limit, the next batch containing files stays in Mattermost for the next run;
its text and files stay together. The quota resets for each run. Already delivered
batches are never truncated from the next index. A batch waiting at the head of
the thread also holds up later messages to preserve order.

The ENV payload remains limited to 64 KiB, including the current request and index
references; oversized requests are rejected explicitly. Arbitrarily large
clarification deltas and additional paging are outside the supported contract.
A new run references the last run whose `before_run` completed successfully.
A failed preparation that never created an index does not break future runs.
The receiver takes the previous request and delivered file clarifications from
Orpheus history. Each reference binds the anchor post to the SHA-256 of the full
accepted request, including its preceding links. The hook checks these references
before following any links. It can rebuild a missing or damaged index from
`request.json` and recover a lost request from the manifest and index only on
an exact match. Recovery uses local files only. A new explicit reference still
goes through the normal Mattermost access checks.

The receiver checks the audience and source post for historical attachments
from the previous file-script revision. A recipient added since delivery
cannot inherit that receipt. The hook restores the exact request encoding
after checking the Core reference. If a batch manifest is lost, a cached
file can recover the batch only when its saved request hash matches. A
temporary absence preserves the expected file digest, so another upload
of the same size cannot replace an older version in the index.

The hook records repairs in its diagnostics. When recovery is incomplete,
`current-run.json` lists unavailable files by name and ID in `unavailable_files`
and unverified batches by anchor ID in `unverified_batches`. The hook stops at
an unverifiable predecessor and keeps the verified batches and new input.
Names and paths stay out of diagnostics.

`request.json` includes the run links. The batch hash excludes `previous_index`,
`previous_batch` and `delivered_batches` so a prepared, undelivered clarification
can become the next run's input without changing the batch identity.

An older request with only `previous_index` cannot establish the identity of
the preceding batch. The hook leaves these files intact and reports the gap.
For a verified batch, the hook checks cached file contents even if the file
size and manifest still match. Within one run it reuses a completed check
for an unchanged file. Before switching versions, verify access to existing
workspaces and drafts. A new workspace alone does not carry the old input tree.

## Outgoing files

### Original document receipts

For a local original export, the receiver reads the sealed manifest through
the relay socket. It uploads the files and publishes the answer under the
existing audience checks. A successful upload alone does not release the
originals for cleanup.

After publication, the receiver verifies its own first-part receipt, the
Core delivery record when enabled, and each file's link to a post in the same
thread. It sends the session ID, run ID and ordered artifact IDs to
`POST /delivered` on the same local socket. The relay must match the complete
sealed set. Rendered derivatives do not use this operation.

Each original needs a distinct live Mattermost file ID. The ID must be listed
on the answer or on that original's repair post, and the file must point back
to that post. A reported channel must match the destination. A repair needs
its own confirmed Core record when the delivery journal is enabled.

The receiver reads and checks all missing originals before uploading any.
Temporary relay or file lookup errors leave this run pending without an
`attachments_failed` notice. Other answers in the thread can proceed.

If the acknowledgement is lost, the next reconciliation uses the bot's
existing post to verify delivery again. It retries the acknowledgement
without uploading or posting the files again. A missing acknowledgement
keeps the original set pending at the relay. The sandbox cannot acknowledge
its own output.

Core tracks uncertain post creation across restarts. An upload with no usable
file ID has no Core post attempt yet. The running receiver holds that run
instead of retrying an ambiguous write. This in-memory hold also covers
unconfirmed posts without Core. After a restart, only persisted receipts can
establish what happened. An unlinked upload may be repeated.

### Export and publication

The agent closes completed files and moves them atomically into the current run's
outbox. `after_run` first seals a snapshot, then uploads its files. It persists the
manifest after each upload. Retries use the sealed bytes, not a changed outbox.
Symlinks and workspace escapes are rejected. Per-file and per-run locks serialize
preparation and export; incomplete temporary copies cannot be published.

One output set belongs to `Run.final_message.id`, the last answer. Files attach
to its first text chunk. If there is no final message, the connector creates a
file-only post. Earlier answers and progress messages do not consume the set.

The connector verifies actual `post.file_ids` and `FileInfo.post_id`, not just
expected IDs in receipt properties. Partial attachment creates a separate repair
post without repeating the answer. Artifact identity derives from run ID,
relative path, and content hash.
A lost upload response can leave an unused file on the server.

For sandbox hook exports, if output is unavailable or an uploaded file has disappeared, the connector
publishes one durable `attachments_failed` notice and delivers the available text.
It does not read sandbox manifests, rerun export, reupload files, or manage sandbox
pauses through SDK. Ordinary publication retries still use verified receipts and
available file IDs. The next run gets a new outbox.

A link to the bot's previous output uses the input cache or downloads its
Mattermost upload, with the same access checks as other input files. The sealed
result remains available locally. Automatic receipt-to-snapshot reuse is outside
the supported contract; repeated download is acceptable.
