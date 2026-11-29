package reportjob

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func syntheticUploadAudit(t *testing.T) (UploadAudit, Card, Stage) {
	t.Helper()
	c, first, second := secondApprovalFixture()
	nativeID := func(s string) string { return strings.Repeat(s, 26) }
	sum := func(s string) string { return strings.Repeat(s, 64) }
	b := MethodRevision{Original: nativeID("1"), OriginalHash: sum("1"), Post: nativeID("2"), PostHash: sum("2"), File: nativeID("b"), From: c.Method, To: first.To, Approval: first.Digest(), First: 2}
	m := MethodRevision{Previous: &b, Original: b.Post, OriginalHash: b.PostHash, Post: nativeID("3"), PostHash: sum("3"), File: nativeID("c"), From: b.To, To: second.To, Approval: second.Digest(), First: 4}
	current := MethodRevision{Previous: &m, Original: m.Post, OriginalHash: m.PostHash, Post: nativeID("4"), PostHash: sum("4"), File: nativeID("d"),
		From: m.To, To: sum("d"), Approval: sum("d"), First: 7, CompletedRun: uuid.NewString(), CompletedSHA: sum("5"), CompletedPosition: 17}
	prior := Output{Post: nativeID("6"), File: nativeID("7"), SHA: sum("6"), Position: 80, Run: uuid.NewString(), Session: uuid.NewString()}
	s := Stage{Job: c.Job, Card: c.Digest(), Storage: sum("7"), Number: 9, Method: &current, Prior: &prior}
	start := time.Unix(1800000000, 0).UTC()
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	a := UploadAudit{Schema: "orpheus.mattermost.upload-audit.v1", Job: c.Job, Card: s.Card, Storage: s.Storage,
		Actor: c.Actor, Channel: c.Channel, Thread: c.Thread, Original: b.Original, ApprovalPost: current.Post,
		Method: current.To, Stage: s.Number, Run: uuid.NewString(), Invocation: uuid.NewString(), Assignment: sum("8"), Binding: sum("9"),
		Result: sum("0"), CheckpointPost: prior.Post, CheckpointFile: prior.File, PreviousSession: prior.Session, PreviousRun: prior.Run,
		Checkpoint: prior.SHA, Position: prior.Position, ReceiverCommit: uploadAuditReceiverCommit, ReceiverSHA: uploadAuditReceiverSHA,
		Audit: sum("1"), StorageProof: sum("2"), FirstID: 50, LastID: 121, Events: 72, Issued: 2, Revoked: 2,
		RestoreAllows: 2, DistinctRestore: 2, CRMReads: 9, CRMReleases: 9, IssuedAt: at(0), RestoreFirst: at(2), RestoreSecond: at(3),
		FirstCRM: at(4), LastCRM: at(20), Finished: at(21), FirstRevoke: at(23), LastRevoke: at(24), Approved: at(26)}
	return a, c, s
}

func TestUploadAuditRequiresExactNativeJobAndCompleteEvidence(t *testing.T) {
	a, c, stage := syntheticUploadAudit(t)
	match := func(v UploadAudit) bool {
		return v.Matches(c, stage, a.Run, a.Invocation, a.Assignment, a.Binding, a.ApprovalPost, a.Result, a.Finished, a.Approved)
	}
	if !match(a) {
		t.Fatal("synthetic closed interval not confirmed")
	}
	cases := map[string]func(*UploadAudit){
		"schema": func(v *UploadAudit) { v.Schema = "unknown" }, "job": func(v *UploadAudit) { v.Job = uuid.NewString() },
		"card": func(v *UploadAudit) { v.Card = v.Storage }, "storage": func(v *UploadAudit) { v.Storage = v.Card },
		"actor": func(v *UploadAudit) { v.Actor = v.ApprovalPost }, "channel": func(v *UploadAudit) { v.Channel = v.Actor },
		"thread": func(v *UploadAudit) { v.Thread = v.ApprovalPost }, "origin": func(v *UploadAudit) { v.Original = v.CheckpointFile },
		"approval-post": func(v *UploadAudit) { v.ApprovalPost = stage.Method.Original }, "method": func(v *UploadAudit) { v.Method = stage.Method.From },
		"stage": func(v *UploadAudit) { v.Stage++ }, "run": func(v *UploadAudit) { v.Run = uuid.NewString() },
		"invocation": func(v *UploadAudit) { v.Invocation = uuid.NewString() }, "assignment": func(v *UploadAudit) { v.Assignment = v.Binding },
		"binding": func(v *UploadAudit) { v.Binding = v.Assignment }, "result": func(v *UploadAudit) { v.Result = v.Method },
		"prior-post": func(v *UploadAudit) { v.CheckpointPost = v.ApprovalPost }, "prior-file": func(v *UploadAudit) { v.CheckpointFile = v.Actor },
		"prior-session": func(v *UploadAudit) { v.PreviousSession = uuid.NewString() }, "prior-run": func(v *UploadAudit) { v.PreviousRun = uuid.NewString() },
		"prior-sha": func(v *UploadAudit) { v.Checkpoint = v.Method }, "position": func(v *UploadAudit) { v.Position++ },
		"unreviewed-commit": func(v *UploadAudit) { v.ReceiverCommit = strings.Repeat("a", 40) },
		"unreviewed-binary": func(v *UploadAudit) { v.ReceiverSHA = v.Result }, "no-storage-proof": func(v *UploadAudit) { v.StorageProof = "" },
		"no-audit-proof": func(v *UploadAudit) { v.Audit = "" }, "single-proof": func(v *UploadAudit) { v.StorageProof = v.Audit },
		"missing-id": func(v *UploadAudit) { v.Events-- }, "missing-grant": func(v *UploadAudit) { v.Issued-- },
		"not-revoked": func(v *UploadAudit) { v.Revoked-- }, "extra-allow": func(v *UploadAudit) { v.LaterAllows++ },
		"unseen-deny": func(v *UploadAudit) { v.Denies++ }, "too-few-restores": func(v *UploadAudit) { v.RestoreAllows-- },
		"same-request-id": func(v *UploadAudit) { v.DistinctRestore-- }, "unfinished-read": func(v *UploadAudit) { v.CRMReleases-- },
		"restore-after-data": func(v *UploadAudit) { v.RestoreSecond = v.LastCRM }, "missing-reading": func(v *UploadAudit) { v.CRMReads, v.CRMReleases = 0, 0 },
		"earlier-finished": func(v *UploadAudit) { v.Finished = v.LastCRM }, "different-finish": func(v *UploadAudit) { v.Finished = v.Finished.Add(time.Millisecond) },
		"early-revocation": func(v *UploadAudit) { v.FirstRevoke = v.FirstCRM }, "premature-audit": func(v *UploadAudit) { v.Approved = v.FirstRevoke },
		"future-audit": func(v *UploadAudit) { v.Approved = a.Approved.Add(time.Second) },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			v := a
			change(&v)
			if match(v) || v.Digest() == a.Digest() {
				t.Fatal("accepted a different audit")
			}
		})
	}
	stage.Attempt, stage.Diagnostic, stage.RetryRun = 1, true, uuid.NewString()
	if match(a) {
		t.Fatal("accepted an audit for a different attempt")
	}
}

func TestUploadAuditUsesOneProtectedExactFile(t *testing.T) {
	a, _, _ := syntheticUploadAudit(t)
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	read, err := decodeUploadAudit(raw, a.Run)
	if err != nil || read != a || read.Digest() != a.Digest() {
		t.Fatal("valid audit was lost", err)
	}
	s := string(raw)
	for _, malformed := range []string{
		s + "{}", strings.Replace(s, `"denies":0`, `"denies":null`, 1), strings.Replace(s, `"later_allows":0`, `"later_allows":null`, 1),
		strings.Replace(s, `"denies":0,`, "", 1), strings.Replace(s, `"denies":0`, `"denies":0,"denies":0`, 1),
		strings.Replace(s, `"denies":0`, `"denies":0,"other":true`, 1),
	} {
		if _, err := decodeUploadAudit([]byte(malformed), a.Run); err == nil {
			t.Fatal("accepted ambiguous audit fields")
		}
	}
	if _, err := decodeUploadAudit(raw, uuid.NewString()); err == nil {
		t.Fatal("accepted audit for another filename")
	}
	t.Setenv("MM_REPORT_METHOD_APPROVAL_DIR", "")
	if _, err := LoadUploadAudit(a.Run); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected result with no configured approvals", err)
	}
	dir := t.TempDir()
	t.Setenv("MM_REPORT_METHOD_APPROVAL_DIR", dir)
	if _, err := LoadUploadAudit("../" + a.Run); err == nil {
		t.Fatal("accepted invalid run path")
	}
	path := filepath.Join(dir, a.Run+".upload-audit.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadUploadAudit(a.Run)
	if os.Geteuid() != 0 {
		if err == nil {
			t.Fatal("accepted user-owned approval")
		}
		return
	}
	if err != nil || loaded != a {
		t.Fatal("trusted approval failed", err)
	}
	actualFile := filepath.Join(dir, "another.json")
	if err := os.Rename(path, actualFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actualFile, path); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadUploadAudit(a.Run); err == nil {
		t.Fatal("accepted linked audit")
	}
}
