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

func TestServiceStopBindsOutageAndNativeInput(t *testing.T) {
	old, c, s := syntheticUploadAudit(t)
	start, end := old.IssuedAt, old.Finished
	v := ServiceStop{Schema: "orpheus.mattermost.report-service-stop.v1", Job: c.Job, Card: c.Digest(), Storage: s.Storage, Session: uuid.NewString(), Run: old.Run, Invocation: old.Invocation, Assignment: old.Assignment, Binding: old.Binding, Method: s.Method.To, Stage: s.Number, Prior: *s.Prior, WorkerPath: "marketing-google/audience", WorkerCode: "audience_unconfirmed", ReceiverCode: "audience_unconfirmed", Evidence: old.Audit, Finished: end, DirectoryDown: start.Add(time.Second), DirectoryUp: end, IngressDown: start, IngressUp: end.Add(time.Second), ReceiverDenied: start.Add(3 * time.Second), WorkerDenied: start.Add(4 * time.Second)}
	matches := func(a ServiceStop) bool {
		return a.Matches(c, s, v.Session, v.Run, v.Invocation, v.Assignment, v.Binding, start, end)
	}
	if !matches(v) {
		t.Fatal("complete observation rejected")
	}
	t.Run("retired Google service", func(t *testing.T) {
		doc := v
		doc.Schema = RetiredGoogleSchema
		doc.DirectoryDown, doc.DirectoryUp = time.Time{}, time.Time{}
		doc.IngressDown, doc.IngressUp = time.Time{}, time.Time{}
		raw, err := json.Marshal(doc)
		if err != nil || !matches(doc) || doc.Digest() == v.Digest() {
			t.Fatal("retired service observation not distinct from outage", err)
		}
		got, err := decodeServiceStop(raw, doc.Run)
		if err != nil || got != doc || !matches(got) {
			t.Fatal("retired service evidence round trip", err)
		}
		for _, from := range []string{"directory_down_at", "directory_up_at", "ingress_down_at", "ingress_up_at"} {
			if strings.Contains(string(raw), from) {
				t.Fatalf("unexpected downtime field %s", from)
			}
			extra := strings.Replace(string(raw), "{", `{"`+from+`":null,`, 1)
			if _, err := decodeServiceStop([]byte(extra), doc.Run); err == nil {
				t.Fatalf("accepted extraneous field %s", from)
			}
		}
		for _, bad := range []string{
			strings.Replace(string(raw), RetiredGoogleSchema, outageServiceStopSchema, 1),
			strings.Replace(string(raw), RetiredGoogleSchema, "other", 1),
			strings.Replace(string(raw), `"worker_path":`, `"worker_path":"marketing-google/audience","worker_path":`, 1),
		} {
			if _, err := decodeServiceStop([]byte(bad), doc.Run); err == nil {
				t.Fatal("invalid retired service evidence accepted")
			}
		}
		for _, change := range []func(*ServiceStop){
			func(b *ServiceStop) { b.WorkerPath = "kord/audience" },
			func(b *ServiceStop) { b.ReceiverDenied = time.Time{} },
			func(b *ServiceStop) { b.WorkerDenied = b.ReceiverDenied.Add(-time.Second) },
			func(b *ServiceStop) { b.DirectoryDown = start },
			func(b *ServiceStop) { b.ReceiverCode = "confirmed" },
		} {
			bad := doc
			change(&bad)
			if matches(bad) {
				t.Fatal("conflicting observation accepted")
			}
		}
		other := c
		other.Source = "other"
		otherStage := s
		otherStage.Card = other.Digest()
		doc.Card = otherStage.Card
		if doc.Matches(other, otherStage, v.Session, v.Run, v.Invocation, v.Assignment, v.Binding, start, end) {
			t.Fatal("retired service evidence accepted for another source")
		}
	})
	for name, change := range map[string]func(*ServiceStop){
		"directory response outside outage": func(b *ServiceStop) { b.DirectoryUp = b.ReceiverDenied },
		"front returned before worker":      func(b *ServiceStop) { b.IngressUp = b.WorkerDenied },
		"unknown time":                      func(b *ServiceStop) { b.DirectoryDown = time.Time{} },
		"worker before hook":                func(b *ServiceStop) { b.WorkerDenied = start.Add(-time.Second) },
		"different worker error":            func(b *ServiceStop) { b.WorkerCode = "permission_denied" },
		"different issuer":                  func(b *ServiceStop) { b.WorkerPath = "kord/audience" },
		"no receiver witness":               func(b *ServiceStop) { b.ReceiverCode = "request_unconfirmed" },
		"no evidence":                       func(b *ServiceStop) { b.Evidence = "" },
		"different job":                     func(b *ServiceStop) { b.Job = uuid.NewString() },
		"different binding":                 func(b *ServiceStop) { b.Binding = b.Card },
		"different signed assignment":       func(b *ServiceStop) { b.Assignment = b.Card },
		"different invocation":              func(b *ServiceStop) { b.Invocation = uuid.NewString() },
		"different session":                 func(b *ServiceStop) { b.Session = uuid.NewString() },
		"different storage":                 func(b *ServiceStop) { b.Storage = b.Card },
		"different method":                  func(b *ServiceStop) { b.Method = b.Card },
		"incorrect stage":                   func(b *ServiceStop) { b.Stage++ },
		"different file":                    func(b *ServiceStop) { b.Prior.File = b.Prior.Post },
		"different bytes":                   func(b *ServiceStop) { b.Prior.SHA = b.Card },
		"different producer":                func(b *ServiceStop) { b.Prior.Producer = uuid.NewString() },
		"different position":                func(b *ServiceStop) { b.Prior.Position++ },
		"different completion":              func(b *ServiceStop) { b.Finished = b.Finished.Add(time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			b := v
			change(&b)
			if matches(b) || b.Digest() == v.Digest() {
				t.Fatal("changed evidence accepted")
			}
		})
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	val, err := decodeServiceStop(raw, v.Run)
	if err != nil || val != v || val.Digest() != v.Digest() {
		t.Fatal("protected evidence cannot be decoded", err)
	}
	for _, bad := range []string{string(raw) + "{}", strings.Replace(string(raw), `"stage":`, `"stage":5,"stage":`, 1), strings.Replace(string(raw), `"post_id":`, `"unexpected":true,"post_id":`, 1), strings.Replace(string(raw), `"file_id":`, `"file_id":"ambiguous","file_id":`, 1)} {
		if _, err := decodeServiceStop([]byte(bad), v.Run); err == nil {
			t.Fatal("ambiguous JSON accepted")
		}
	}
	t.Setenv("MM_REPORT_METHOD_APPROVAL_DIR", "")
	if _, err := LoadServiceStop(v.Run); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("MM_REPORT_METHOD_APPROVAL_DIR", dir)
	p := filepath.Join(dir, v.Run+".service-stop.json")
	if err := os.WriteFile(p, raw, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadServiceStop(v.Run)
	if os.Geteuid() != 0 {
		if err == nil {
			t.Fatal("user owned evidence accepted")
		}
		return
	}
	if err != nil || got != v {
		t.Fatal("protected evidence unreadable", err)
	}
	if err := os.Rename(p, p+".src"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(p+".src", p); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadServiceStop(v.Run); err == nil {
		t.Fatal("linked evidence accepted")
	}
}
