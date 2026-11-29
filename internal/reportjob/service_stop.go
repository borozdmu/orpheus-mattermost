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

const outageServiceStopSchema = "orpheus.mattermost.report-service-stop.v1"
const RetiredGoogleSchema = "orpheus.mattermost.report-retired-google.v1"

// ServiceStop is the operator's immutable correlation of the worker and
// receiver diagnostics with one interrupted invocation. It grants no access.
type ServiceStop struct {
	Schema         string    `json:"schema"`
	Job            string    `json:"job_id"`
	Card           string    `json:"card_sha256"`
	Storage        string    `json:"storage_sha256"`
	Session        string    `json:"session_id"`
	Run            string    `json:"run_id"`
	Invocation     string    `json:"invocation_id"`
	Assignment     string    `json:"assignment_sha256"`
	Binding        string    `json:"binding_sha256"`
	Method         string    `json:"method_sha256"`
	Stage          int       `json:"stage"`
	Prior          Output    `json:"checkpoint"`
	WorkerPath     string    `json:"worker_path"`
	WorkerCode     string    `json:"worker_code"`
	ReceiverCode   string    `json:"receiver_code"`
	Evidence       string    `json:"evidence_sha256"`
	Finished       time.Time `json:"finished_at"`
	DirectoryDown  time.Time `json:"directory_down_at,omitzero"`
	DirectoryUp    time.Time `json:"directory_up_at,omitzero"`
	IngressDown    time.Time `json:"ingress_down_at,omitzero"`
	IngressUp      time.Time `json:"ingress_up_at,omitzero"`
	ReceiverDenied time.Time `json:"receiver_denied_at"`
	WorkerDenied   time.Time `json:"worker_denied_at"`
}

func LoadServiceStop(run string) (ServiceStop, error) {
	dir := os.Getenv("MM_REPORT_METHOD_APPROVAL_DIR")
	if dir == "" {
		return ServiceStop{}, os.ErrNotExist
	}
	if !GUID(run) || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return ServiceStop{}, errors.New("invalid service stop location")
	}
	raw, err := readMethodApproval(filepath.Join(dir, run+".service-stop.json"))
	if err != nil {
		return ServiceStop{}, err
	}
	return decodeServiceStop(raw, run)
}

func decodeServiceStop(raw []byte, run string) (ServiceStop, error) {
	var doc ServiceStop
	fields := "schema job_id card_sha256 storage_sha256 session_id run_id invocation_id assignment_sha256 binding_sha256 method_sha256 stage checkpoint worker_path worker_code receiver_code evidence_sha256 finished_at receiver_denied_at worker_denied_at"
	var nested struct {
		Checkpoint json.RawMessage `json:"checkpoint"`
	}
	priorFields := strings.Fields("post_id file_id sha256 position run_id session_id")
	if json.Unmarshal(raw, &doc) != nil || doc.Run != run || json.Unmarshal(raw, &nested) != nil {
		return ServiceStop{}, errors.New("invalid service stop evidence")
	}
	switch doc.Schema {
	case outageServiceStopSchema:
		fields += " directory_down_at directory_up_at ingress_down_at ingress_up_at"
	case RetiredGoogleSchema:
		// This document witnesses the stopped service, without an outage claim.
	default:
		return ServiceStop{}, errors.New("unknown service stop evidence")
	}
	if !exactJSONFields(raw, strings.Fields(fields)...) {
		return ServiceStop{}, errors.New("invalid service stop evidence")
	}
	if doc.Prior.Producer != "" {
		priorFields = append(priorFields, "producer_run_id")
	}
	if !exactJSONFields(nested.Checkpoint, priorFields...) {
		return ServiceStop{}, errors.New("invalid service stop evidence")
	}
	return doc, nil
}

func (a ServiceStop) Matches(c Card, s Stage, session, run, inv, assignment, binding string, start, end time.Time) bool {
	if start.IsZero() || a.ReceiverDenied.Before(start) || a.WorkerDenied.Before(start) ||
		a.ReceiverDenied.After(end) || a.WorkerDenied.After(end) {
		return false
	}
	switch a.Schema {
	case RetiredGoogleSchema:
		if c.Source != "my" || a.WorkerDenied.Before(a.ReceiverDenied) ||
			!a.DirectoryDown.IsZero() || !a.DirectoryUp.IsZero() || !a.IngressDown.IsZero() || !a.IngressUp.IsZero() {
			return false
		}
	case outageServiceStopSchema:
		for _, denied := range []time.Time{a.ReceiverDenied, a.WorkerDenied} {
			if a.DirectoryDown.IsZero() || a.IngressDown.IsZero() || !denied.After(a.DirectoryDown) || !denied.Before(a.DirectoryUp) ||
				!denied.After(a.IngressDown) || !denied.Before(a.IngressUp) {
				return false
			}
		}
	default:
		return false
	}
	return c.Valid() && s.Valid(c) && a.WorkerPath == "marketing-google/audience" &&
		a.WorkerCode == "audience_unconfirmed" && a.ReceiverCode == "audience_unconfirmed" && sha.MatchString(a.Evidence) &&
		a.Job == c.Job && a.Card == c.Digest() && s.Job == a.Job && s.Card == a.Card && a.Stage == s.Number &&
		s.Method != nil && a.Method == s.Method.To && s.Prior != nil && a.Prior == *s.Prior &&
		s.Storage != "" && a.Storage == s.Storage && a.Session == session && a.Run == run && a.Invocation == inv &&
		a.Assignment == assignment && a.Binding == binding && !end.IsZero() && a.Finished.Equal(end)
}

func (a ServiceStop) Digest() string {
	b, _ := json.Marshal(a)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
