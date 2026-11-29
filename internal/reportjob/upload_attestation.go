package reportjob

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// These bytes performed two distinct audited restore checks before running
// the calculation and required another successful check before the first upload.
const uploadAuditReceiverCommit = "c042f8106224d671b45ff1890204c9974019effc"
const uploadAuditReceiverSHA = "4594106d393eeb14997b8e7ba5e078b31ab4e5183a2d4082f8301d1651edcac8"

// UploadAudit is the operator's attestation for one native run and result.
// Its two evidence digests cover the audit interval and independently verified
// storage identities. The live receiver also checks its own native journal.
type UploadAudit struct {
	Schema          string    `json:"schema"`
	Job             string    `json:"job_id"`
	Card            string    `json:"card_sha256"`
	Storage         string    `json:"storage_sha256"`
	Actor           string    `json:"actor_id"`
	Channel         string    `json:"channel_id"`
	Thread          string    `json:"root_post_id"`
	Original        string    `json:"original_post"`
	ApprovalPost    string    `json:"approval_post"`
	Method          string    `json:"method_sha256"`
	Stage           int       `json:"stage"`
	Run             string    `json:"run_id"`
	Invocation      string    `json:"invocation_id"`
	Assignment      string    `json:"assignment_sha256"`
	Binding         string    `json:"binding_sha256"`
	Result          string    `json:"result_sha256"`
	CheckpointPost  string    `json:"checkpoint_post"`
	CheckpointFile  string    `json:"checkpoint_file"`
	PreviousSession string    `json:"checkpoint_session"`
	PreviousRun     string    `json:"checkpoint_run"`
	Checkpoint      string    `json:"checkpoint_sha256"`
	Position        int64     `json:"position"`
	ReceiverCommit  string    `json:"receiver_commit"`
	ReceiverSHA     string    `json:"receiver_sha256"`
	Audit           string    `json:"audit_sha256"`
	StorageProof    string    `json:"storage_proof_sha256"`
	FirstID         int64     `json:"audit_first_id"`
	LastID          int64     `json:"audit_last_id"`
	Events          int64     `json:"audit_events"`
	Issued          int       `json:"issued"`
	Revoked         int       `json:"revoked"`
	RestoreAllows   int       `json:"restore_allows"`
	DistinctRestore int       `json:"distinct_restore_requests"`
	LaterAllows     int       `json:"later_allows"`
	Denies          int       `json:"denies"`
	CRMReads        int       `json:"crm_reads"`
	CRMReleases     int       `json:"crm_releases"`
	IssuedAt        time.Time `json:"issued_at"`
	RestoreFirst    time.Time `json:"first_restore_at"`
	RestoreSecond   time.Time `json:"second_restore_at"`
	FirstCRM        time.Time `json:"first_crm_at"`
	LastCRM         time.Time `json:"last_crm_at"`
	Finished        time.Time `json:"finished_at"`
	FirstRevoke     time.Time `json:"first_revoke_at"`
	LastRevoke      time.Time `json:"last_revoke_at"`
	Approved        time.Time `json:"approved_at"`
}

func (a UploadAudit) valid() bool {
	for _, digest := range []string{a.Card, a.Storage, a.Method, a.Assignment, a.Binding, a.Result, a.Checkpoint, a.Audit, a.StorageProof} {
		if !sha.MatchString(digest) {
			return false
		}
	}
	for _, nativeID := range []string{a.Actor, a.Channel, a.Thread, a.Original, a.ApprovalPost, a.CheckpointPost, a.CheckpointFile} {
		if !id.MatchString(nativeID) {
			return false
		}
	}
	return a.Schema == "orpheus.mattermost.upload-audit.v1" && GUID(a.Job) && GUID(a.Run) && GUID(a.Invocation) &&
		GUID(a.PreviousRun) && GUID(a.PreviousSession) && a.Run != a.PreviousRun && a.Run != a.Invocation &&
		a.Original != a.ApprovalPost && a.ReceiverCommit == uploadAuditReceiverCommit && a.ReceiverSHA == uploadAuditReceiverSHA &&
		a.Stage >= 2 && a.Position > 0 && a.Audit != a.StorageProof &&
		a.FirstID > 0 && a.LastID >= a.FirstID && a.Events >= 6 && a.LastID-a.FirstID+1 == a.Events &&
		a.Issued == 2 && a.Revoked == 2 && a.RestoreAllows == 2 && a.DistinctRestore == 2 && a.LaterAllows == 0 && a.Denies == 0 &&
		a.CRMReads > 0 && a.CRMReleases == a.CRMReads &&
		!a.IssuedAt.IsZero() && a.IssuedAt.Before(a.RestoreFirst) && a.RestoreFirst.Before(a.RestoreSecond) &&
		a.RestoreSecond.Before(a.FirstCRM) && !a.LastCRM.Before(a.FirstCRM) && a.LastCRM.Before(a.Finished) &&
		a.Finished.Before(a.FirstRevoke) && !a.LastRevoke.Before(a.FirstRevoke) && !a.Approved.Before(a.LastRevoke)
}

func (a UploadAudit) Matches(card Card, stage Stage, run, inv, assignment, binding, origin, result string, finished, now time.Time) bool {
	if !a.valid() || !card.Valid() || !stage.Valid(card) || stage.Method == nil || stage.Method.CompletedRun == "" ||
		stage.Number <= stage.Method.First || stage.Attempt != 0 || stage.Diagnostic || stage.Recovery != "" || stage.Prior == nil {
		return false
	}
	first := stage.Method
	for first.Previous != nil {
		first = first.Previous
	}
	prior := Output{Post: a.CheckpointPost, File: a.CheckpointFile, Session: a.PreviousSession,
		Run: a.PreviousRun, SHA: a.Checkpoint, Position: a.Position}
	return a.Job == card.Job && a.Card == card.Digest() && a.Storage == stage.Storage && a.Actor == card.Actor &&
		a.Channel == card.Channel && a.Thread == card.Thread && a.Original == first.Original && a.ApprovalPost == origin &&
		origin == stage.Method.Post && a.Method == stage.Method.To && a.Stage == stage.Number && *stage.Prior == prior &&
		a.Run == run && a.Invocation == inv && a.Assignment == assignment && a.Binding == binding && a.Result == result &&
		a.Finished.Equal(finished) && !now.Before(a.Approved)
}

func (a UploadAudit) Digest() string {
	b, _ := json.Marshal(a)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func LoadUploadAudit(run string) (UploadAudit, error) {
	dir := os.Getenv("MM_REPORT_METHOD_APPROVAL_DIR")
	if dir == "" {
		return UploadAudit{}, os.ErrNotExist
	}
	if !GUID(run) || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return UploadAudit{}, errors.New("invalid report upload audit location")
	}
	raw, err := readMethodApproval(filepath.Join(dir, run+".upload-audit.json"))
	if err != nil {
		return UploadAudit{}, err
	}
	return decodeUploadAudit(raw, run)
}

func decodeUploadAudit(raw []byte, run string) (UploadAudit, error) {
	const fields = "schema job_id card_sha256 storage_sha256 actor_id channel_id root_post_id original_post approval_post method_sha256 stage " +
		"run_id invocation_id assignment_sha256 binding_sha256 result_sha256 checkpoint_post checkpoint_file checkpoint_session checkpoint_run checkpoint_sha256 position " +
		"receiver_commit receiver_sha256 audit_sha256 storage_proof_sha256 audit_first_id audit_last_id audit_events issued revoked restore_allows distinct_restore_requests " +
		"later_allows denies crm_reads crm_releases issued_at first_restore_at second_restore_at first_crm_at last_crm_at finished_at first_revoke_at last_revoke_at approved_at"
	var a UploadAudit
	// encoding/json accepts null for an integer, including a count required to
	// be zero. An explicit zero is evidence; an unknown decision count is not.
	var zeroCounts struct {
		Later  *int `json:"later_allows"`
		Denies *int `json:"denies"`
	}
	if !exactJSONFields(raw, strings.Fields(fields)...) || json.Unmarshal(raw, &zeroCounts) != nil ||
		zeroCounts.Later == nil || zeroCounts.Denies == nil || json.Unmarshal(raw, &a) != nil ||
		a.Run != run || !a.valid() {
		return UploadAudit{}, errors.New("invalid report upload audit")
	}
	return a, nil
}
