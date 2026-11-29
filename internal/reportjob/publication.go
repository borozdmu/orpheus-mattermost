package reportjob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const journalHeader = "orpheus.mattermost.publication.v1 "

// This attestation format proves absence of an upload only for a receiver
// whose two mandatory restore checks and separate upload check were audited.
const AuditedReceiverSHA = "d0264b7599aa584394156d5b1d420111a2ee98bb78bdf3117e3e84eeb271a527"

// RecoveryApproval is the operator's statement about one historic run. Its
// file identity pins the publication journal independently of its contents.
type RecoveryApproval struct {
	Schema         string    `json:"schema"`
	Job            string    `json:"job_id"`
	Card           string    `json:"card_sha256"`
	Journal        string    `json:"journal_id"`
	Device         uint64    `json:"device"`
	Inode          uint64    `json:"inode"`
	Run            string    `json:"run_id"`
	Session        string    `json:"session_id"`
	Invocation     string    `json:"invocation_id"`
	Assignment     string    `json:"assignment_sha256"`
	Original       string    `json:"original_post"`
	Upgrade        string    `json:"upgrade_post"`
	Method         string    `json:"method_sha256"`
	Checkpoint     string    `json:"checkpoint_sha256"`
	CheckpointPost string    `json:"checkpoint_post"`
	Stage          int       `json:"stage"`
	Position       int64     `json:"position"`
	Receiver       string    `json:"old_receiver_sha256"`
	Audit          string    `json:"audit_sha256"`
	FirstID        int64     `json:"audit_first_id"`
	LastID         int64     `json:"audit_last_id"`
	Events         int64     `json:"audit_events"`
	Allows         int       `json:"assignment_allows"`
	LaterAllows    int       `json:"allows_after_restore"`
	RestoreFirst   time.Time `json:"first_restore_at"`
	RestoreSecond  time.Time `json:"second_restore_at"`
	CRM            time.Time `json:"first_crm_at"`
	Revoked        time.Time `json:"revoked_at"`
	Approved       time.Time `json:"approved_at"`
	Expires        time.Time `json:"expires_at"`
}

func (a RecoveryApproval) Digest() string {
	b, _ := json.Marshal(a)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Registration is stable when a historical approval is retired or expires.
func (a RecoveryApproval) Registration() string {
	b, _ := json.Marshal([]any{"orpheus.mattermost.report-storage.v1", a.Job, a.Card, a.Journal, a.Device, a.Inode})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (a RecoveryApproval) Valid(c Card) bool {
	return a.Schema == "orpheus.mattermost.report-recovery.v1" && a.Job == c.Job && a.Card == c.Digest() &&
		GUID(a.Journal) && a.Device != 0 && a.Inode != 0 && GUID(a.Run) && GUID(a.Session) && GUID(a.Invocation) &&
		sha.MatchString(a.Assignment) && id.MatchString(a.Original) && id.MatchString(a.Upgrade) && a.Original != a.Upgrade &&
		sha.MatchString(a.Method) && sha.MatchString(a.Checkpoint) && id.MatchString(a.CheckpointPost) && a.Position > 0 && a.Stage >= 2 &&
		a.Receiver == AuditedReceiverSHA && sha.MatchString(a.Audit) && a.FirstID > 0 && a.LastID >= a.FirstID && a.Events >= 5 &&
		a.LastID-a.FirstID+1 == a.Events && a.Allows == 2 && a.LaterAllows == 0 &&
		!a.RestoreFirst.IsZero() && a.RestoreFirst.Before(a.RestoreSecond) && a.RestoreSecond.Before(a.CRM) && a.CRM.Before(a.Revoked) &&
		!a.Approved.Before(a.Revoked) && a.Expires.After(a.Approved) && a.Expires.Sub(a.Approved) <= 24*time.Hour
}

func (a RecoveryApproval) registration(c Card) bool {
	return a.Job == c.Job && a.Card == c.Digest() && GUID(a.Journal) && a.Device != 0 && a.Inode != 0
}

type Publication struct {
	Approval RecoveryApproval
	File     *os.File
}

func OpenPublication(card Card) (*Publication, error) {
	raw, err := readMethodApproval(os.Getenv("MM_REPORT_RECOVERY_APPROVAL"))
	if err != nil {
		return nil, err
	}
	var a RecoveryApproval
	if json.Unmarshal(raw, &a) != nil || !a.registration(card) {
		return nil, errors.New("invalid report publication control")
	}
	fields := "schema job_id card_sha256 journal_id device inode"
	switch a.Schema {
	case "orpheus.mattermost.report-journal.v1":
	case "orpheus.mattermost.report-recovery.v1":
		if !a.Valid(card) {
			return nil, errors.New("invalid historical report approval")
		}
		fields += " run_id session_id invocation_id assignment_sha256 original_post upgrade_post method_sha256 checkpoint_sha256 checkpoint_post stage position old_receiver_sha256 audit_sha256 audit_first_id audit_last_id audit_events assignment_allows allows_after_restore first_restore_at second_restore_at first_crm_at revoked_at approved_at expires_at"
	default:
		return nil, errors.New("invalid report publication control")
	}
	if !exactJSONFields(raw, strings.Fields(fields)...) {
		return nil, errors.New("invalid report publication control fields")
	}
	path := os.Getenv("MM_REPORT_PUBLICATION_JOURNAL")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("invalid journal path")
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0660 || !trustedJournalFile(f, st, a) {
		_ = f.Close()
		return nil, errors.New("untrusted publication journal")
	}
	return &Publication{Approval: a, File: f}, nil
}

type PublicationEvent struct {
	ValidationBinding string `json:"validation_binding_sha256,omitempty"`
	FirstRun          string `json:"first_stopped_run,omitempty"`
	FirstAssignment   string `json:"first_assignment_sha256,omitempty"`
	Stage             int    `json:"stage"`
	Run               string `json:"run"`
	Invocation        string `json:"invocation"`
	Action            string `json:"action"`
	Digest            string `json:"digest"`
	Former            string `json:"previous_invocation,omitempty"`
	PriorRun          string `json:"checkpoint_run,omitempty"`
	PriorSHA          string `json:"checkpoint_sha256,omitempty"`
	Connector         string `json:"connector,omitempty"`
	Source            string `json:"source,omitempty"`
	File              string `json:"file_id,omitempty"`
	Name              string `json:"file_name,omitempty"`
	Size              int64  `json:"file_size,omitempty"`
	ResultSHA         string `json:"stopped_result_sha256,omitempty"`
	AuditSHA          string `json:"upload_audit_sha256,omitempty"`
}

type publicationState struct {
	validationTrail []PublicationEvent // First five events suffice to distinguish the required four from any other history.
	opens           map[string]string
	result          PublicationEvent
	uploaded        PublicationEvent
	last            string
	claim           string
	handedOff       bool
	replaced        bool
	continuation    PublicationEvent
	methodLinked    bool
	link            PublicationEvent
	submit          PublicationEvent
	retry           PublicationEvent
	retryCount      int
}

func (s *publicationState) apply(v PublicationEvent) (bool, error) {
	if v.Stage < 1 || !GUID(v.Run) || !GUID(v.Invocation) || !sha.MatchString(v.Digest) {
		return false, errors.New("invalid publication event")
	}
	conflict := errors.New("report publication already attempted or not covered")
	switch v.Action {
	case "claim":
		if s.claim != "" || s.last != "" || len(s.opens) > 0 {
			return false, conflict
		}
		s.claim = v.Invocation
	case "handoff":
		if s.claim == "" || s.replaced || s.handedOff || s.claim == v.Invocation || s.last != "" ||
			s.opens[v.Run] != s.claim+" "+v.Digest {
			return false, conflict
		}
		s.claim = v.Invocation
		s.handedOff = true
	case "method-change", "dns-handoff", "method-link", "source-handoff":
		if v.Stage < 2 || !GUID(v.Former) || !GUID(v.PriorRun) || !sha.MatchString(v.PriorSHA) ||
			v.Invocation == v.Former || v.PriorRun == v.Run || s.last != "" || s.opens[v.Run] != v.Former+" "+v.Digest {
			return false, conflict
		}
		if v.Action == "method-link" && s.claim == v.Former {
			if s.methodLinked {
				return false, conflict
			}
			// All earlier generations are fenced. Require the current opening
			// to be unique, and never give an earlier invocation its rights back.
			for run, opening := range s.opens {
				if strings.HasPrefix(opening, v.Invocation+" ") || run != v.Run && strings.HasPrefix(opening, v.Former+" ") {
					return false, conflict
				}
			}
		} else if s.claim != "" || s.replaced || len(s.opens) != 1 {
			return false, conflict
		}
		if v.Action == "source-handoff" && s.continuation.Action != "" &&
			(s.continuation.Invocation != v.Former || s.continuation.PriorRun != v.PriorRun || s.continuation.PriorSHA != v.PriorSHA) {
			return false, conflict
		}
		s.claim, s.replaced = v.Invocation, true
		s.methodLinked = v.Action == "method-link" || v.Action == "source-handoff"
		if s.methodLinked {
			s.link = v
		}
	case "upload-handoff":
		// A confirmed file can transfer for publication only before a native Create.
		required := "upload-not-started"
		if v.File != s.uploaded.File || v.Name != s.uploaded.Name || v.Size != s.uploaded.Size {
			return false, conflict
		}
		if v.File != "" {
			if v.AuditSHA != "" || s.uploaded.Digest != v.ResultSHA || s.uploaded.Run != v.Run || s.uploaded.Invocation != v.Former {
				return false, conflict
			}
			required = "publish-not-started"
		}
		if v.AuditSHA != "" {
			if !sha.MatchString(v.AuditSHA) {
				return false, conflict
			}
			required = "upload"
		}
		if v.Stage < 2 || !GUID(v.Former) || !GUID(v.PriorRun) || !sha.MatchString(v.PriorSHA) ||
			v.Invocation == v.Former || v.PriorRun == v.Run || s.last != required || s.result.Digest != v.ResultSHA ||
			s.result.Run != v.Run || s.result.Invocation != v.Former || s.opens[v.Run] != v.Former+" "+v.Digest ||
			len(s.opens) != 1 || s.claim != "" || s.replaced || s.openedInvocation(v.Invocation) {
			return false, conflict
		}
		if s.continuation.Action != "" && (s.continuation.Invocation != v.Former || s.continuation.PriorRun != v.PriorRun || s.continuation.PriorSHA != v.PriorSHA) {
			return false, conflict
		}
		s.claim, s.replaced, s.methodLinked, s.link = v.Invocation, true, true, v
		s.last, s.result = "", PublicationEvent{}
	case "validation-method-link":
		if s.claim != "" || s.last != "" || s.replaced || len(s.opens) != 2 || s.openedInvocation(v.Invocation) {
			return false, conflict
		}
		s.claim, s.replaced, s.methodLinked, s.link = v.Invocation, true, true, v
	case "checkpoint-link", "checkpoint-continue":
		if v.Stage < 2 || !GUID(v.Former) || v.Former == v.Invocation || v.PriorRun != v.Run || !sha.MatchString(v.PriorSHA) {
			return false, conflict
		}
		if v.Action == "checkpoint-continue" && s.continuation == v {
			return false, nil
		}
		if s.claim != "" || s.continuation.Action != "" || s.last != "" || len(s.opens) != 0 {
			return false, conflict
		}
		if v.Action == "checkpoint-link" {
			s.claim, s.methodLinked, s.link = v.Invocation, true, v
		} else {
			s.continuation = v
		}
	case "checkpoint-retry":
		baseOpens, limit := 1, 3
		if s.link.Action == "validation-method-link" {
			baseOpens, limit = 3, 1
		} else if s.link.Action != "checkpoint-link" {
			return false, conflict
		}
		if s.submit.Action != "method-submit" || s.submit.Invocation != v.Former ||
			s.claim != v.Former || s.claim == v.Invocation || s.last != "" || s.retryCount >= limit ||
			v.Run == v.PriorRun || v.PriorRun != s.link.PriorRun || v.PriorSHA != s.link.PriorSHA || len(s.opens) != s.retryCount+baseOpens ||
			s.opens[v.Run] != v.Former+" "+v.Digest || s.openedInvocation(v.Invocation) {
			return false, conflict
		}
		s.claim, s.retry, s.submit = v.Invocation, v, PublicationEvent{}
		s.retryCount++
	case "method-submit":
		sourceRun := s.link.Run
		if s.retry.Action != "" {
			sourceRun = s.retry.Run
		}
		if !s.methodLinked || sourceRun != v.Run || s.claim != v.Invocation || s.last != "" || s.openedInvocation(v.Invocation) {
			return false, conflict
		}
		if s.submit.Action != "" {
			if s.submit != v {
				return false, conflict
			}
			// Same request and Core idempotency key, while the writer is unopened.
			return false, nil
		}
		s.submit = v
	case "open":
		if s.claim != "" && s.claim != v.Invocation {
			return false, conflict
		}
		key := v.Invocation + " " + v.Digest
		if previous, ok := s.opens[v.Run]; ok {
			if previous != key {
				return false, conflict
			}
			return false, nil
		}
		if s.last != "" {
			return false, conflict
		}
		s.opens[v.Run] = key
	case "result":
		if s.claim != "" && s.claim != v.Invocation || !strings.HasPrefix(s.opens[v.Run], v.Invocation+" ") || s.last != "" {
			return false, conflict
		}
		s.result = v
		s.last = v.Action
		if s.link.Action == "upload-handoff" && s.link.File != "" {
			if s.link.ResultSHA != v.Digest {
				return false, conflict
			}
			s.last = "uploaded"
		}
	case "upload-check", "upload-not-started", "upload", "uploaded", "publish-check", "publish-not-started", "publish", "receipt":
		if s.result.Run != v.Run || s.result.Invocation != v.Invocation || s.result.Digest != v.Digest {
			return false, conflict
		}
		switch v.Action {
		case "upload-check":
			if s.last != "result" && s.last != "upload-not-started" {
				return false, conflict
			}
		case "upload-not-started":
			if s.last != "upload-check" && s.last != "upload" {
				return false, conflict
			}
		case "upload":
			// Prior binaries recorded upload before their final check. Without
			// an independently verified historical audit it remains ambiguous.
			if s.last != "result" && s.last != "upload-check" {
				return false, conflict
			}
		case "uploaded":
			if s.last != "upload" || !id.MatchString(v.File) || v.Name != CheckpointName && v.Name != WorkbookName || v.Size <= 0 || v.Size > 32<<20 {
				return false, conflict
			}
			s.uploaded = v
		case "publish-check":
			if s.last != "uploaded" && s.last != "publish-not-started" {
				return false, conflict
			}
		case "publish-not-started":
			if s.uploaded.File == "" || s.last != "publish-check" && s.last != "publish" {
				return false, conflict
			}
		case "publish":
			if s.last != "upload" && s.last != "publish-check" {
				return false, conflict
			}
		case "receipt":
			if s.last == "receipt" {
				return false, nil
			}
			if s.last != "publish" {
				return false, conflict
			}
		}
		s.last = v.Action
	default:
		return false, errors.New("unknown publication event")
	}
	return true, nil
}

func (s *publicationState) openedInvocation(invocation string) bool {
	for _, opening := range s.opens {
		if strings.HasPrefix(opening, invocation+" ") {
			return true
		}
	}
	return false
}

// PrepareMethodLink may re-use an exact, recorded handover before Core HTTP.
// A process restart cannot reconstruct a request after its dispatch boundary.
func (p *Publication) PrepareMethodLink(ctx context.Context, v PublicationEvent) error {
	if v.Action != "method-link" && v.Action != "checkpoint-link" && v.Action != "checkpoint-retry" && v.Action != "source-handoff" && v.Action != "upload-handoff" && v.Action != "validation-method-link" {
		return errors.New("invalid method link preparation")
	}
	return p.visit(ctx, v, prepareMethodLink, nil, nil)
}

func (p *Publication) Record(ctx context.Context, v PublicationEvent) error {
	return p.visit(ctx, v, recordEvent, nil, nil)
}

// PrepareResult selects a previously confirmed file or accepts the first result.
func (p *Publication) PrepareResult(ctx context.Context, v PublicationEvent) (PublicationEvent, error) {
	var uploaded PublicationEvent
	if v.Action != "result" {
		return uploaded, errors.New("invalid publication preparation")
	}
	err := p.visit(ctx, v, prepareResult, nil, &uploaded)
	return uploaded, err
}

// UploadBoundary identifies the previous positive evidence for this exact
// opening, including after an interrupted handoff. It never authorizes a write.
func (p *Publication) UploadBoundary(ctx context.Context, opening PublicationEvent) (PublicationEvent, error) {
	var selected PublicationEvent
	err := p.visit(ctx, opening, readUploadBoundary, nil, &selected)
	return selected, err
}

// CarriedFile returns the exact file already acknowledged by the native server
// for the predecessor. Looking it up cannot advance publication.
func (p *Publication) CarriedFile(ctx context.Context, opening PublicationEvent) (PublicationEvent, error) {
	var selected PublicationEvent
	err := p.visit(ctx, opening, readCarriedFile, nil, &selected)
	return selected, err
}

// Before a new admission, reject a stage carrying an unsettled result.
func (p *Publication) CheckUnsubmitted(ctx context.Context, v PublicationEvent) error {
	return p.visit(ctx, v, checkUnsubmitted, nil, nil)
}

func publicationBoundary(action string) bool {
	switch action {
	case "method-change", "dns-handoff", "method-link", "checkpoint-link", "checkpoint-continue", "checkpoint-retry", "source-handoff", "upload-handoff", "validation-method-link":
		return true
	}
	return false
}

type journalOperation int

const (
	recordEvent journalOperation = iota
	checkUnsubmitted
	prepareMethodLink
	readAuthorityClose
	readDeliveredFile
	selectAuthorityClose
	checkAuthorityStage
	checkAuthorityDispatch
	readUploadBoundary
	readCarriedFile
	prepareResult
)

type retryHistory struct {
	first PublicationEvent
	prior Output
}

// CheckRetryHistory requires both independently authenticated native runs to
// have opened the same ordinary stage. Its storage must still contain exactly
// those two openings and the previous checkpoint's completed delivery.
func (p *Publication) CheckRetryHistory(ctx context.Context, first, second PublicationEvent, prior Output) error {
	return p.visit(ctx, second, checkUnsubmitted, &retryHistory{first, prior}, nil)
}

func (p *Publication) visit(ctx context.Context, v PublicationEvent, operation journalOperation, history *retryHistory, selected *PublicationEvent) error {
	f := p.File
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	const maxJournal = 32 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxJournal+1))
	if err != nil {
		return err
	}
	lines := bytes.Split(data, []byte{'\n'})
	if len(data) > maxJournal || len(lines) < 2 || len(lines[len(lines)-1]) != 0 ||
		string(lines[0]) != journalHeader+p.Approval.Journal+" "+p.Approval.Job+" "+p.Approval.Card {
		return errors.New("incomplete publication journal")
	}
	states := map[int]*publicationState{}
	state := func(stage int) *publicationState {
		s := states[stage]
		if s == nil {
			s = &publicationState{opens: make(map[string]string)}
			states[stage] = s
		}
		return s
	}
	authority := authorityJournal{children: make(map[string]PublicationEvent)}
	apply := func(v PublicationEvent) (bool, error) {
		if v.Action != "uploaded" && v.Action != "upload-handoff" && (v.File != "" || v.Name != "" || v.Size != 0) {
			return false, errors.New("unexpected native file evidence")
		}
		if v.Action != "upload-handoff" && (v.ResultSHA != "" || v.AuditSHA != "") {
			return false, errors.New("unexpected upload recovery evidence")
		}
		st := state(v.Stage)
		if v.Action == "validation-method-link" {
			prior := states[v.Stage-1]
			if prior == nil || !validationOpenings(st.validationTrail, prior.result, v) {
				return false, errors.New("incomplete validation pair")
			}
		} else if v.FirstRun != "" || v.FirstAssignment != "" || v.ValidationBinding != "" {
			return false, errors.New("unexpected validation pair")
		}
		if len(st.validationTrail) < 5 {
			st.validationTrail = append(st.validationTrail, v)
		}
		if authorityEvent(v.Action) {
			return authority.apply(v, state(v.Stage))
		}
		if v.Connector != "" || v.Source != "" {
			return false, errors.New("unexpected report authority route")
		}
		if authority.close.Action != "" && v.Action != "receipt" {
			return false, errAuthorityClosed
		}
		if publicationBoundary(v.Action) {
			prior := states[v.Stage-1]
			if prior == nil || prior.last != "receipt" || prior.result.Run != v.PriorRun || prior.result.Digest != v.PriorSHA {
				return false, errors.New("prior checkpoint receipt changed")
			}
			validationRetry := v.Action == "checkpoint-retry" && st.link.Action == "validation-method-link"
			if validationRetry {
				sent, ok := authority.children[st.link.Run]
				if !ok || sent.Invocation != v.Former || sent.Former != st.link.Former || sent.Digest != st.link.ValidationBinding {
					return false, errors.New("validated writer dispatch unconfirmed")
				}
			}
			if validationRetry || v.Action == "source-handoff" || v.Action == "upload-handoff" || v.Action == "validation-method-link" {
				if _, ok := authority.children[v.Run]; ok {
					return false, errors.New("report successor already dispatched")
				}
				for stage := range states {
					if stage > v.Stage {
						return false, errors.New("a later report stage is already recorded")
					}
				}
			}
			if v.Action == "checkpoint-link" || v.Action == "checkpoint-continue" {
				if prior.result.Invocation != v.Former || prior.opens[v.Run] != v.Former+" "+v.Digest {
					return false, errors.New("previous writer not confirmed")
				}
			}
		} else if v.Former != "" || v.PriorSHA != "" || v.PriorRun != "" {
			return false, errors.New("unexpected checkpoint references")
		}
		return state(v.Stage).apply(v)
	}
	for _, line := range lines[1 : len(lines)-1] {
		var old PublicationEvent
		if len(line) > 1024 || json.Unmarshal(line, &old) != nil {
			return errors.New("corrupt publication journal")
		}
		fields := []string{"stage", "run", "invocation", "action", "digest"}
		if old.Action == "uploaded" || old.Action == "upload-handoff" && old.File != "" {
			fields = append(fields, "file_id", "file_name", "file_size")
		}
		if old.Action == "upload-handoff" {
			fields = append(fields, "stopped_result_sha256")
			if old.AuditSHA != "" {
				fields = append(fields, "upload_audit_sha256")
			}
		}
		if old.Action == "validation-method-link" {
			fields = append(fields, "first_stopped_run", "first_assignment_sha256", "validation_binding_sha256")
		}
		if publicationBoundary(old.Action) {
			fields = append(fields, "previous_invocation", "checkpoint_run", "checkpoint_sha256")
		}
		if authorityEvent(old.Action) {
			fields = append(fields, "connector", "source")
			if old.Action == "job-submit" || old.Former != "" {
				fields = append(fields, "previous_invocation")
			}
		}
		if !exactJSONFields(line, fields...) {
			return errors.New("corrupt publication journal")
		}
		add, err := apply(old)
		if err != nil || !add {
			return errors.New("inconsistent publication journal")
		}
	}
	if operation == readDeliveredFile {
		st := states[v.Stage]
		if st == nil || st.last != "receipt" || authority.close.Action != "job-delivered" ||
			authority.close.Stage != v.Stage || authority.close.Run != v.Run || authority.close.Invocation != v.Invocation ||
			authority.close.Digest != v.Digest || authority.close.Source != v.Source || authority.close.Connector != "mattermost" ||
			st.result.Run != v.Run || st.result.Invocation != v.Invocation || st.result.Digest != v.ResultSHA ||
			st.uploaded.File != v.File || st.uploaded.Size != v.Size || st.uploaded.Name != WorkbookName {
			return errors.New("delivered workbook unconfirmed")
		}
		return ctx.Err()
	}
	if operation == readAuthorityClose {
		*selected = authority.close
		return ctx.Err()
	}
	if operation == selectAuthorityClose {
		if authority.close.Action != "" {
			if authority.close.Digest != v.Digest || authority.close.Source != v.Source || authority.close.Connector != v.Connector {
				return errors.New("report closure binding changed")
			}
			*selected = authority.close
			return f.Sync()
		}
		if v.Action == "job-cancelled" {
			if child, ok := authority.children[v.Run]; ok {
				if child.Former != v.Invocation || child.Digest != v.Digest || child.Source != v.Source || child.Connector != v.Connector {
					return errors.New("report successor identity changed")
				}
				v.Invocation, v.Former = child.Invocation, child.Former
			}
		}
		*selected = v
	} else if authority.close.Action != "" && v.Action != "receipt" {
		return errAuthorityClosed
	}
	if operation == checkAuthorityDispatch {
		if v.Action != "job-submit" || authority.children[v.Run] != v {
			return errors.New("original report dispatch unconfirmed")
		}
		return ctx.Err()
	}
	current := state(v.Stage)
	if operation == readCarriedFile {
		if current.claim != v.Invocation || current.link.Action != "upload-handoff" || current.link.File == "" ||
			current.opens[v.Run] != v.Invocation+" "+v.Digest || current.last != "" && current.last != "uploaded" && current.last != "publish-not-started" {
			return errors.New("no confirmed native file for this writer")
		}
		*selected = current.uploaded
		return ctx.Err()
	}
	if operation == readUploadBoundary {
		if current.opens[v.Run] != v.Invocation+" "+v.Digest {
			return errors.New("report opening changed")
		}
		if link := current.link; link.Action == "upload-handoff" && link.Run == v.Run && link.Former == v.Invocation && link.Digest == v.Digest {
			*selected = link
			return ctx.Err()
		}
		if current.result.Run == v.Run && current.result.Invocation == v.Invocation && (current.last == "upload-not-started" || current.last == "upload" || current.last == "publish-not-started") {
			*selected = current.result
			selected.File, selected.Name, selected.Size = current.uploaded.File, current.uploaded.Name, current.uploaded.Size
			selected.Action = current.last
		}
		return ctx.Err()
	}
	if operation == checkAuthorityStage {
		if current.claim != "" && current.claim != v.Invocation || current.last != "" && current.result.Invocation != v.Invocation {
			return errors.New("report writer changed")
		}
		return ctx.Err()
	}
	if history != nil {
		first, prior := history.first, states[v.Stage-1]
		if first.Stage != v.Stage || first.Run == v.Run || first.Invocation == v.Invocation || len(current.opens) != 2 ||
			current.claim != "" || current.last != "" || current.opens[first.Run] != first.Invocation+" "+first.Digest ||
			current.opens[v.Run] != v.Invocation+" "+v.Digest || prior == nil || prior.last != "receipt" ||
			prior.result.Run != history.prior.Run || prior.result.Digest != history.prior.SHA {
			return errors.New("checkpoint or diagnostic retry openings changed")
		}
	}
	if operation == prepareResult && current.last == "" && current.link.File != "" {
		*selected = current.uploaded
	}
	if operation == prepareResult && current.last != "" {
		if current.result != v {
			return errors.New("different report result")
		}
		switch current.last {
		case "result", "upload-not-started":
			return ctx.Err()
		case "uploaded", "publish-not-started":
			*selected = current.uploaded
			return ctx.Err()
		default:
			return errors.New("external report transfer unsettled")
		}
	}
	if operation == checkUnsubmitted {
		if current.last != "" || current.claim != "" && current.claim != v.Invocation {
			return errors.New("unsettled report publication")
		}
		if opened, ok := current.opens[v.Run]; ok && opened != v.Invocation+" "+v.Digest {
			return errors.New("report opening changed")
		}
		return ctx.Err()
	}
	if operation == prepareMethodLink && (current.link == v || current.retry == v) {
		if _, sent := authority.children[v.Run]; sent || current.claim != v.Invocation || current.last != "" || current.submit.Action != "" || current.openedInvocation(v.Invocation) {
			return errors.New("method registration already dispatched or opened")
		}
		return f.Sync()
	}
	add, err := apply(v)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !add {
		return f.Sync()
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if len(data)+len(raw) > maxJournal {
		return errors.New("publication journal full")
	}
	n, err := f.Write(raw)
	if err != nil {
		return err
	}
	if n != len(raw) {
		return io.ErrShortWrite
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("publication persistence: %w", err)
	}
	return nil
}

// RecordMethodSubmit runs after local validation, at the SDK request boundary.
// Only a fingerprint is persisted. No credentials or signed payloads enter the journal.
func RecordMethodSubmit(ctx context.Context, card Card, stage Stage, invocation, requestDigest string) error {
	j, err := OpenPublication(card)
	if err != nil {
		return err
	}
	defer func() { _ = j.File.Close() }()
	if !stage.Valid(card) || stage.MethodSubmitPredecessor() == "" || stage.Storage != j.Approval.Registration() {
		return errors.New("invalid method registration")
	}
	return j.Record(ctx, PublicationEvent{Stage: stage.Number, Run: stage.MethodSubmitPredecessor(), Invocation: invocation, Action: "method-submit", Digest: requestDigest})
}
