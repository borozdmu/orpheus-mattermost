# Continuing after sandbox deletion

Orpheus expires paused reusable sandboxes after a configured retention period
(default 14 days). When the previous sandbox is deleting, deleted, or unavailable,
the next new request starts a new session in the same Mattermost thread. The
connector rebuilds context and attachments from the available thread history.
Files and processes created only inside the old sandbox cannot be restored.

If deletion races with submission, the connector rereads acceptance history
before rebuilding unaccepted input. A run that was accepted and then failed with
`sandbox_lost` is reported as failed and is not automatically rerun. Send a new
request to continue.

An undelivered clarification from a successfully completed run can be transferred
to the next run. When it moves to a new session, for example after sandbox expiry, the connector
preserves the saved clarification and rebuilds surrounding context and attachments. It does not transfer input from failed or cancelled runs.

Deploy Mattermost connector v0.6.3 or newer before starting a core worker with
paused sandbox retention (Orpheus v0.7.0 or newer).

## Recovering an assignment after cleanup

On the first request after sandbox deletion the receiver checks the last
session in the same thread. For a participant-routed workflow using the
standard file handler it matches the signed assignments, author, installation,
team, audience, permissions, and services. A team channel requires a signed
team binding. The lookup does not depend on a list of agent names.

Preparation parameters contain references and checksums. Before execution
the handler reads the posts again and checks the thread, authors, versions,
and membership. It rebuilds the optional read-only `recovery` section in
`.orpheus/mattermost/current-run.json` for each run. Historical commands are
never appended to the new input. A previous section cannot authorize access.

- `version: 1`, `conversation_id`, and `request_id` identify the format,
  conversation, and original request. Each entry in `turns` includes the
  request and run IDs, the author's posts, and references to verified replies.
- The handler provides a local path and checksum only for an authorized,
  prepared input file. It checks each reply attachment against its post
  without re-exporting the reply or its files.
- `confirmed/reuse` permits reusing references to a delivered reply.
  External actions require their own confirmation. Missing receipts,
  including older runs without the delivery journal, or missing files
  yield `unknown/reconcile`. The receiver never automatically repeats an action.
- Access denial, a changed audience, expired evidence, or insufficient
  space in the preparation request or record prevents recovery. The new
  sandbox cannot reuse old authorizations.

For a private channel, both signed assignments must identify the same
Mattermost team. If either lacks that evidence, the old text and attachments
stay in their original conversation. New input is processed as usual.
Historical files require their own fresh audience and post checks even
when the transcript is unavailable.

New participant assignments outside the continuous mode sign
`delivery_journal`. This authorizes a receipt for the original thread.
Publication still requires an unexpired assignment and a fresh check
of the current readers. A group direct message requires a complete roster.
