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

If hook output is unavailable or an uploaded file has disappeared, the connector
publishes one durable `attachments_failed` notice and delivers the available text.
It does not read sandbox manifests, rerun export, reupload files, or manage sandbox
pauses through SDK. Ordinary publication retries still use verified receipts and
available file IDs. The next run gets a new outbox.

A link to the bot's previous output uses the input cache or downloads its
Mattermost upload, with the same access checks as other input files. The sealed
result remains available locally. Automatic receipt-to-snapshot reuse is outside
the supported contract; repeated download is acceptable.
