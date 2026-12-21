# Continuing an accepted Mattermost report

The operator mounts one read-only JSON card at `MM_REPORT_JOB_CARD`. The file
and its directory must be root-owned and protected against group or other
writes. With no card the ordinary mention and file workflows remain available.

The card records `schema: orpheus.mattermost.report-card.v1`, `job_id` (a UUID),
`workflow`, `channel_id`, `root_post_id`, `actor_id`, `method_sha256`,
`source_id`, `source_revision` and `gateway_url`. Its gateway is
`https://beta-kord.skillum.ai/mattermost-report/v1/jobs/`. The operator checks
the method's SHA-256 and confirms its intended source and native reader group.
The named author posts a reply with exactly `@<bot> /report <job_id>` and
attaches the checked program. A stage reads the program from this attachment.

Each stage runs the program in a separate, normally authorized Core session.
The hook supplies the native `.orpheus/mattermost/report-job.json` and, after
the first stage, the exact `report-checkpoint.zip` confirmed by the receiver.
The program writes one checkpoint with a strictly greater position, or the
final `MQL_2026_RetailCRM.xlsx`, in its own outbox. The receiver checks the
current stage, author, thread, audience, source, file digest and attachment
receipt before publication. A checkpoint is visible to members of the same
closed thread. The next stage starts automatically after the previous run
has ended. An edited or deleted original command cannot authorize more work.

A short-lived stage credential reaches only the receiver's method, checkpoint
and result handlers. It is absent from the calculation subprocess. Each
checkpoint restore, upload and publication obtains its own fresh decision
from Core. The public edge uses the existing HTTPS entry point. Its upstream
response timeout must exceed the 210-second receiver operation budget.

The receiver reconciles uncertain delivery against native posts, checks
attachments, and never sends a generic repair post for an accepted report.
Stages may retry a verified pre-upload temporary failure after 1, 2 and
4 minutes. The receiver checks the current grant each time. Without a
confirmed checkpoint, workbook or safe retry witness, it sends one short
technical stop notice subject to the original audience check.

For an older calculation that stopped before accessing its outbox, the receiver
recognizes the single complete pre-upload failure line from the old hook. It
rechecks the previous native checkpoint and opens one diagnostic session for
the same stage and position. Another diagnostic failure stops that stage. The
child process reports only a predefined class of failure through its exit
status. The hook records this as `report-calculation-v1` without copying the
program's output, error text or input values. A confirmed new checkpoint
resumes the normal sequence.

A replacement method that produced the earlier hook's complete
`report-calculation-v1 source_validation` failure before submission can
receive one diagnostic attempt from the same confirmed checkpoint. Both
author commands, the source, the audience and the file are checked again.
The reviewed client's package lookup and source listing have separate,
fixed diagnostic codes. A further failure on that checkpoint stops the stage.
On ordinary stages, a confirmed `data_service_unavailable` during either
operation uses the same signed pre-submission retry and its existing limit
of three attempts. Access denials and unknown source errors stop the stage.
A signed submission attempt always takes precedence over a retry marker.

For a later ordinary stage of a checkpoint-approved method, a delayed worker
observation can arrive after the hook deadline. One diagnostic is possible
only from an intact native archive after the sandbox was deleted and Core
recorded a complete pre-upload source failure with exit code 1. Under the
publication lock, an exact opening and the prior receipt authorize the
`source-handoff` event. Any previous delivery attempt prevents it. A restart
before the SDK records `method-submit` may reconstruct that exact diagnostic.
After dispatch, a fresh process waits for Core evidence of acceptance.

One earlier hook reduced catalog errors from the reviewed projected-date
program to `source_validation`. If an ordinary stage's first run returned a
verified, signed pre-upload retry and its first retry stopped with exactly
that old diagnostic, the receiver may use one remaining attempt to obtain a
specific outcome. It verifies the two native run contracts, their order, the
same approval, audience and checkpoint, and both exact openings in the
publication journal. A previous output intent or a missing receipt prevents
this recovery. The check consumes the existing attempt budget. A second
unclassified failure cannot start another attempt through this rule.

For that program the hook reports only predefined catalog, control and
partition errors. An explicit temporary catalog outage uses the regular
signed pre-upload retry. Unknown transport errors, access denials and
invalid query results do not receive this classification. Only a delivered
checkpoint with a strictly greater position advances the calculation.

If the sandbox's temporary DNS lookup fails before it connects to the
configured gateway or proxy, the hook can reopen the same submission once,
within its original time budget. The receiver rechecks access on arrival.
If the hook terminates with the complete Linux `EAI_AGAIN` error on this
connection attempt, the receiver can run an ordinary checkpointed stage
once more. It verifies the signed attempt, previous native receipt and
current audience. Under the publication journal lock it requires the
unique original opening and no recorded result, then fences the old writer
before admitting the new one. A response timeout, HTTP error, changed
receipt or uncertain write leaves the stage stopped.
If the receiver restarts after fencing the old writer and Core has no
recorded successor, reconciliation stops. The journal names the intended
successor but cannot prove whether Core or its credential provider accepted
the admission. Check both services before any further action. If Core
recorded the successor, the receiver discovers it normally.


## Approving a replacement program

A separate root-owned, read-only JSON file at `MM_REPORT_METHOD_APPROVAL`
pins one transition. Its fields are `schema`
(`orpheus.mattermost.method-approval.v1`), `job_id`, `card_sha256`,
`from_sha256`, `to_sha256` and `file_name`. The original job card remains
in place. The same author attaches exactly that file to a new reply in the
original thread with the following command.

```text
@<bot> /report-upgrade <job UUID> <old program SHA-256> <new program SHA-256>
```

The receiver waits for a confirmed checkpoint. If the latest stage failed
before it submitted anything, the replacement can use its previous confirmed
checkpoint. An indeterminate submission requires a native delivery receipt.
A final workbook closes the job. The first stage of the new program, including
a safe retry of that stage, receives `method_transition` with the old and new
SHA-256. Subsequent stages use the new program normally. All restored bytes
come from the verified bot receipt. The receiver checks the original command
and approval reply again before material is released or the result is posted.

## Recording external file delivery

Before enabling staged reports, mount the publication journal as a writable
file at `MM_REPORT_PUBLICATION_JOURNAL`. Mount its operator registration
read-only at `MM_REPORT_RECOVERY_APPROVAL`. Ordinary conversations need
neither file. The receiver never creates or replaces a missing journal.

The registration schema is `orpheus.mattermost.report-journal.v1`. Its
remaining fields are `job_id`, `card_sha256`, `journal_id` (a fresh UUID),
`device` and `inode`. The operator creates a regular file owned by root
and the receiver's group, mode 0660, with one hard link. Write the following
single line with its terminating newline, then set the Linux append-only
file flag before starting the receiver.

```text
orpheus.mattermost.publication.v1 <journal_id> <job_id> <card_sha256>
```

The signed stage identifies that registration. The receiver records the
opening of the stage and each attempt to deliver a result. It holds a file
lock while checking prior records and synchronizing each new record to disk.
Fresh source and audience checks precede the external upload and post. A
lost reply leaves the attempt recorded across restarts. Only an exact native
delivery receipt can confirm the post. Incomplete records, changed
registration and unconfirmed sends stop further publication. The journal
contains identifiers and digests; the checkpoint stays in the original
thread.

For one audited interruption predating the journal, a root-owned
`orpheus.mattermost.report-recovery.v1` registration may additionally
certify the terminal run, its assignment, both author commands, checkpoint,
receiver version, audit interval and revocations. The two completed restore
decisions and the first CRM operation must precede revocation, with no
subsequent permission to upload or post. The operator verifies the complete
durable audit before issuing this time-limited certificate. The receiver
rechecks the commands, audience and native checkpoint, then records a
single recovery claim before requesting a fresh assignment. If the process
stops after the claim, check Core for that assignment. The receiver does
not resubmit an unconfirmed claim.

If the recovered program returns its signed temporary failure before
inspecting the outbox, the receiver can use the remaining ordinary retry.
The journal must contain the exact previous opening and no result intent.
The receiver rechecks the two commands, readers and native checkpoint,
then records the transfer of publication to a fresh invocation under the
same file lock used for a result. A delayed request from the former run
can no longer publish. A missing opening, an uncertain submission or an
unknown hook outcome stops the job. Each stage has at most three retries.

### Change the method after a page-size failure at a confirmed checkpoint

If an ordinary stage stopped before publication with the exact trusted
`marker_size_rejected` outcome on its first attempt, a second method can take
over from the preceding native checkpoint. The first approval stays mounted. A separate
root-owned read-only file at `MM_REPORT_SECOND_METHOD_APPROVAL` uses schema
`orpheus.mattermost.method-approval.v2`. Its fields bind the original job and
card, the first approval digest, both program digests, the new filename, and
the checkpoint digest, position and stage. The original person attaches the
approved program to a new post in the original thread with this command:

```text
@<bot> /report-upgrade-from-checkpoint <job UUID> <old program SHA-256> <new program SHA-256> <position> <checkpoint SHA-256>
```

The receiver verifies all three native posts, the original recipients and
current source access. It checks the previous native checkpoint and the
complete output and deadline of the bound hook. The protected journal must
contain the preceding successful receipt and one opening of the stopped
stage by its original invocation, with no result intent. The receiver
checks both stages under the same lock. The lock serializes the method change with any
earlier writer. The new invocation may publish one result for that stage.
If Core did not acknowledge the new invocation, check its actual state
before any further action. A confirmed checkpoint starts the next ordinary
stage. An uncertain upload or incomplete journal stops the transfer.

### Approve another program after a confirmed checkpoint

For further method changes, the operator mounts a root-owned, read-only
directory at `MM_REPORT_METHOD_APPROVAL_DIR`. Each approved transition
has a JSON file named `<previous approval SHA-256>.json`. Keep every
earlier approved file in place so subsequent stages can recheck the full
history. The new file uses schema `orpheus.mattermost.method-approval.v3`
and the same fields as v2. It also includes `stopped_run`, the exact UUID
of the terminal run, and `failure`, the exact diagnostic code attested by
the calculation hook. The receiver recognizes `marker_size_rejected` and
`unresolved_history_order_site` for this transition. The author attaches
the reviewed program to a fresh reply in the original thread.

```text
@<bot> /report-upgrade-from-checkpoint <job UUID> <current program SHA-256> <new program SHA-256> <position> <checkpoint SHA-256> <stopped run UUID>
```

The preceding program must already have produced its own confirmed
checkpoint in this job. The receiver rechecks every author command, file
binding, audience and source. It requires complete hook output from the
named, finished stage before its deadline. It verifies the preceding
receipt and exclusive opening for the latest writer under the publication
journal lock. That same write closes the former writer before submitting
the new invocation. A stage admits at most one such method change.
Returning to an earlier program digest requires a new job. An unsettled
upload, publication, or Core admission stops the transfer. If a native
receipt arrives late, the receiver continues from that delivered file.

The first session request for a v3 transition uses the deterministic invocation
and Core idempotency key for the same human post and stopped run. Under the
publication lock, the receiver may resume an identical `method-link` if no
new writer opened, no result was attempted, and no session request reached the
HTTP dispatch boundary. It verifies the entire chain of approvals, current
audience, original posts, attachment and previous native receipt again.

Immediately before HTTP, `method-submit` records the digest of the idempotency
key and exact outgoing request bytes. While the original signed request is
still available and current, the receiver can resubmit those exact bytes with
that key. After a restart or expiry, a recorded dispatch requires an accepted
session in Core before processing continues. If acceptance is still unknown,
the receiver waits for history. The journal contains no signed request or
credential. Local validation errors before a dispatch remain recoverable.


## Report-job access and cancellation

With a compatible Core and source authority, the first accepted report stage
establishes the signed assignment for the job. Subsequent stages reference the
immediately preceding accepted invocation, including a failed attempt before
a diagnostic retry. A job already running on the previous protocol obtains
its first assignment at an ordinary verified admission. The original author,
command, channel, thread and approved method chain stay bound to that job.
A stage verifies its protected archive and native receipts. Upload and
publication of protected CRM files also verify the current channel recipients.

At the last HTTP boundary the journal records `job-submit` for each signed
successor. This identifies the request that may have reached Core. Acceptance
is confirmed by Core. An explicit Core cancellation or a native final workbook
receipt fixes the close outcome and target invocation under the same lock.
The receiver retries an unacknowledged close with its original identifier
after a restart. It keeps any unsettled external publication recorded.

The receiver reads existing publication journals. After the first new
`source-handoff`, `job-submit`, `job-delivered` or `job-cancelled` record, earlier binaries
reject the journal as an unknown format. Rollback of an active bound job
requires a receiver that understands these records and the signed Core
contract. Preserve the original journal inode and all events throughout a
rollback. Deleting or restoring a previous copy would remove dispatch and
publication evidence.

## Recovering report file delivery

The receiver records the result digest, the start of its transfer checks,
the external upload boundary, and the returned native file ID, name and size.
A temporary failure before an external write records which check stopped.
The hook may repeat the same POST once with identical bytes, capability and
deadline after an explicit receiver response. Uncertain external writes
require native reconciliation. A late genuine post takes precedence.

On a later ordinary stage, the first failed attempt can transfer once to a
diagnostic successor after its sandbox has closed. This requires the complete
authenticated hook outcome and the exact journal boundary under the same lock
that fences the former writer. The successor verifies the original commands,
method, audience, job authority and prior native checkpoint. If the file was
already uploaded, the successor reads only the recorded native file, verifies
its owner, unattached state, length and SHA-256 and publishes those same bytes
using that file ID. Its successor restores the native delivery and receives the
run ID of the program that produced the checkpoint.

For the older receiver which wrote its upload intent before checking source
access, an operator can place a protected `<run UUID>.upload-audit.json` in
`MM_REPORT_METHOD_APPROVAL_DIR` after reconciling both issuers against the
same persistent provider audit. The card binds the exact installed receiver,
job, native commands, stage, source assignment, previous native receipt and
result. Its evidence must cover both issues through revocation, two distinct
restore allows before any business reads, and zero later allows or denials.
The approved run can transfer only from its original upload intent. A missing
record, uncertain authority, observed native write or mismatched receipt
requires further reconciliation.

Older binaries reject new file-transfer journal records and the new handoff.
After the first such record, preserve the original inode and use a compatible
receiver for any recovery or rollback.

### Replace a method after two confirmed validation stops

A protected report using a v4 checkpoint-selected method or a previously accepted v5 replacement can change its program at a later ordinary stage when both an ordinary stage and its single diagnostic replay stopped during source validation. The operator reviews a new `orpheus.mattermost.method-approval.v5` document in the existing approval directory. Keep the v3 fields and command, set `failure` to `source_validation`, and bind three distinct runs. `checkpoint_run` produced the delivered archive, `first_stopped_run` was attempt zero, and `stopped_run` was its diagnostic replay. The file name is the preceding approval digest followed by `.json`.

After both attempts have finished and the card is installed, the original author posts the single reviewed program with the exact command in the original thread. Both hooks must have completed with exit code 1 before deadline and with the complete two-line calculation failure. Both sandboxes must be deleted. The receiver confirms both original assignments, the previous archive, the same native readers, the posted program and its SHA-256. The source grant remains bound to the same job.

The ledger must show exactly two dispatches, each followed by the corresponding opening, for the two old writers. The first dispatch must follow the actual checkpoint producer. The second must follow the first stopped run. The receiver fences both old writers before the SDK can submit the new stage. A result, an additional dispatch, a cancellation or an uncertain external transfer holds the change. A lost Core submission response is reconciled against accepted native history. The replacement uses the original checkpoint and the usual single upload and publication path.

The first stage of the approved v5 method permits one retry only after a signed, complete, temporary pre-upload failure. The registered new writer must have opened the same archive. The journal and original readers are checked again. An unsigned source validation failure or an ambiguous upload cannot authorize that retry.

A later v5 change requires a higher stage and a strictly higher native checkpoint position from the previous method. Every new program and all three run identifiers must be distinct from every earlier method change.

### Continue a single-source my report after a retired Google check

For a registered report with `source_id=my` on its protected original card, every signed stage requests only the Kord service. Core receives the same signed source scope, actor, readers and job binding. The authenticated request includes the resolved service selection. Other source cards, ordinary conversations and historical submissions without a report grant keep their workflow configuration.

An older accepted stage may still have been stopped by its Google audience check. An operator can register `orpheus.mattermost.report-retired-google.v1` at the same protected per-run path. Collect the matching worker and receiver diagnostics, with their timestamps and the exact Google path, the immutable Core session service list, journal, and preceding native checkpoint. Use the service-stop fields with the four directory/ingress downtime timestamps omitted. This form records the specific check that stopped the stage. The receiver verifies that the old session had both services, confirms the original audience afresh and requests a new Kord credential on the same grant. A session that requested only Kord cannot use this recovery. The normal journal handoff permits one writer and blocks an uncertain or already recorded result.

### Resume after a verified interruption of the corporate directory

For a registered report using Google and Kord, an operator can approve one diagnostic attempt at the same ordinary stage after an independently witnessed directory outage. Collect the original Core and receiver diagnostics, both container downtime intervals, the accepted assignment, the released sandbox, the journal and the preceding native checkpoint. Both logs must identify the same invocation and the failed Google audience check. Both times must fall inside the directory and ingress outages. The protected file `<run UUID>.service-stop.json` belongs in the existing `MM_REPORT_METHOD_APPROVAL_DIR`. Its evidence digest identifies the retained observations. See `internal/reportjob/service_stop.go` for its strict fields.

The receiver requires the saved dispatch and opening, the completed native checkpoint, the original writer, the same method and a fresh positive confirmation of the original corporate audience. It fences the old writer and repeats the audience and checkpoint checks before submitting the child. Core issues fresh credentials for the services requested by the authenticated successor. An outstanding result or dispatch, cancellation, changed audience or missing authorization keeps the stage stopped. A retry before the Core HTTP boundary keeps the same child identity. An uncertain dispatch is reconciled against accepted runs. The first confirmed checkpoint of that child resumes ordinary processing.

The handoff uses the existing journal format. Once the new stage is recorded, use a compatible receiver for reconciliation. Older releases cannot validate this child's invocation against its signed assignment.

### Import a delivered workbook into an authorised private job

The Telegram receiver may import one aggregate workbook after a real private
button response. An operator first pins the completed source session/run,
native post/file, file SHA-256 and size, calculation program, source revision,
semantic profile, corporate subject and both native account IDs in an immutable
`orpheus.report-workbook-import.v1` grant. Both receivers pin the same raw JSON
digest. The receiver serving the file also requires the signed original source
assignment, the authenticated append-only `job-delivered` record, the recorded
native upload with its FileID, and the current genuine delivery receipt. Only
the final workbook qualifies. A checkpoint or a file supplied by the caller
cannot be imported.

`source_id` is the public catalog ID of the calculation. `provider_source`
is the identifier on the access service and the native Mattermost job card.
The reviewed calculation reads the catalog and validates that a single entry
has both identifiers with the required operation. The private receiver checks
both identifiers and `source_revision` against its original job. Mattermost
checks the provider identifier and revision against its original card. Both
receivers verify the digest of this same immutable grant.

One HMAC-authenticated POST goes through the existing HTTPS route
`/mattermost-report/v1/jobs/<grant UUID>/result`. The independent
`Orpheus-Report-Import` credential signs the bytes
`orpheus.report-import.v1\n` followed by the exact JSON body. The body contains
`job_id`, `invocation_id`, `telegram_chat_id`, `telegram_user_id`,
`telegram_message_id`, `grant_sha256`, `nonce` and `issued_at`. The last value
is Unix time in seconds. The private receiver signs only after checking its
native click and active private job, and signs again before actual delivery.
The ordinary Bearer stage API uses its original authorization.

The initial permission requires an active human and active team/channel
membership on the exact private local channel. The native post and file info
must agree on the attached file, its creator and route. Mattermost's role API
must explicitly confirm `read_channel_content` on a current matching explicit
role, a standard role with confirmed default team/channel schemes, or an
unambiguous standard `channel_user` role. The current account mapping or the
corporate directory must resolve that native account to the reviewed corporate
subject. A recipient may have joined the channel after the source job began.
The receiver persists the positive decision for that grant, private job and
native click before returning any bytes. A lost response or later invocation
of the same private job uses the original permission. The receiver rechecks the
authentic source file, route, grant and digest. A changed recipient, different
click, missing/corrupt receipt or positive cancellation cannot authorise a new
private delivery.

The endpoint returns the verified workbook with
`X-Orpheus-File-SHA256`, `X-Orpheus-Grant-SHA256` and `Cache-Control: no-store`.
A known temporary service failure returns 503, a missing grant 425 and an
unconfirmed identity, permission or result 403. These failures return no file.
No public link or delegated human token is involved.

The receiver reads `MM_REPORT_IMPORT_GRANT_DIR/<grant UUID>.json` in a
root-controlled directory and `MM_REPORT_IMPORT_SECRET_FILE` from a separate
root-owned secret file readable by the service group. `MM_REPORT_IMPORT_STATE_DIR`
is a dedicated persistent directory, owned by the Mattermost process with mode
0700. Preserve it, the grant and the existing audience-signing key across
updates. Other services and sandboxes must not mount this directory. It stores
only a signed record, never the workbook. Startup with the feature unconfigured
leaves the ordinary report workflow available.

### Delivered reports after a participant migration

The receiver reconciles a completed report in a registered former workflow
when the sealed journal identifies the delivered run, invocation and stage.
It resolves the original readers through the directory and checks the signed
assignment and exact original projection digest against a temporary copy of
the workflow. A failed check leaves the report pending investigation.

The receiver retries a missing close acknowledgement under the same request
ID. An acknowledged historical delivery cannot start a successor or republish
the file. New requests in the thread still use current participant permissions.
A private import uses the original card and completed run for provenance.
The recipient check still uses the current workflow and the file permission
for that grant. The reconstructed identities never become current grants.
