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
	Stage      int    `json:"stage"`
	Run        string `json:"run"`
	Invocation string `json:"invocation"`
	Action     string `json:"action"`
	Digest     string `json:"digest"`
	Former     string `json:"previous_invocation,omitempty"`
	PriorRun   string `json:"checkpoint_run,omitempty"`
	PriorSHA   string `json:"checkpoint_sha256,omitempty"`
	Connector  string `json:"connector,omitempty"`
	Source     string `json:"source,omitempty"`
}

type publicationState struct {
	opens        map[string]string
	result       PublicationEvent
	last         string
	claim        string
	handedOff    bool
	replaced     bool
	continuation PublicationEvent
	methodLinked bool
	link         PublicationEvent
	submit       PublicationEvent
	retry        PublicationEvent
	retryCount   int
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
		if s.link.Action != "checkpoint-link" || s.submit.Action != "method-submit" || s.submit.Invocation != v.Former ||
			s.claim != v.Former || s.claim == v.Invocation || s.last != "" || s.retryCount >= 3 ||
			v.Run == v.PriorRun || v.PriorRun != s.link.PriorRun || v.PriorSHA != s.link.PriorSHA || len(s.opens) != s.retryCount+1 ||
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
	case "upload", "publish", "receipt":
		if s.result.Run != v.Run || s.result.Invocation != v.Invocation || s.result.Digest != v.Digest {
			return false, conflict
		}
		if v.Action == "receipt" && s.last == "receipt" {
			return false, nil
		}
		required := map[string]string{"upload": "result", "publish": "upload", "receipt": "publish"}
		if s.last != required[v.Action] {
			return false, conflict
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
	if v.Action != "method-link" && v.Action != "checkpoint-link" && v.Action != "checkpoint-retry" && v.Action != "source-handoff" {
		return errors.New("invalid method link preparation")
	}
	return p.visit(ctx, v, prepareMethodLink, nil, nil)
}

func (p *Publication) Record(ctx context.Context, v PublicationEvent) error {
	return p.visit(ctx, v, recordEvent, nil, nil)
}

// Before a new admission, reject a stage carrying any unsettled result
// intent, even if an inconsistent hook claims it was safe to run again.
func (p *Publication) CheckUnsubmitted(ctx context.Context, v PublicationEvent) error {
	return p.visit(ctx, v, checkUnsubmitted, nil, nil)
}

func publicationBoundary(action string) bool {
	switch action {
	case "method-change", "dns-handoff", "method-link", "checkpoint-link", "checkpoint-continue", "checkpoint-retry", "source-handoff":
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
	selectAuthorityClose
	checkAuthorityStage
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
			if v.Action == "source-handoff" {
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
	current := state(v.Stage)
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
