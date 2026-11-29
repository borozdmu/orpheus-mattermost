package reportjob

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func importRequest() ImportRequest {
	return ImportRequest{Job: uuid.NewString(), Invocation: uuid.NewString(), Chat: 9, User: 9, Message: 12, GrantSHA: strings.Repeat("6", 64), Nonce: uuid.NewString(), Issued: time.Now().Unix()}
}

func TestWorkbookImportRequest(t *testing.T) {
	r := importRequest()
	const secret = "1234567890123456789012345678901234567890"
	now := time.Unix(r.Issued, 0)
	sign := func(b []byte) string {
		m := hmac.New(sha256.New, []byte(secret))
		m.Write([]byte("orpheus.report-import.v1\n"))
		m.Write(b)
		return ImportAuthorization + hex.EncodeToString(m.Sum(nil))
	}
	check := func(q ImportRequest) bool {
		b, _ := json.Marshal(q)
		_, ok := VerifyImportRequest(b, sign(b), secret, now)
		return ok
	}
	if !check(r) {
		t.Fatal("valid request rejected")
	}
	for name, change := range map[string]func(*ImportRequest){"foreign room": func(q *ImportRequest) { q.Chat++ }, "group": func(q *ImportRequest) { q.User = -1; q.Chat = -1 }, "no click": func(q *ImportRequest) { q.Message = 0 }, "stale": func(q *ImportRequest) { q.Issued -= 61 }, "future": func(q *ImportRequest) { q.Issued += 6 }, "nonce": func(q *ImportRequest) { q.Nonce = "" }, "invocation": func(q *ImportRequest) { q.Invocation = "" }, "grant": func(q *ImportRequest) { q.GrantSHA = "" }, "job": func(q *ImportRequest) { q.Job = "" }} {
		t.Run(name, func(t *testing.T) {
			q := r
			change(&q)
			if check(q) {
				t.Fatal("invalid request accepted")
			}
		})
	}
	b, _ := json.Marshal(r)
	for _, extra := range []string{",\"other\":1}", ",\"job_id\":\"" + r.Job + "\"}", "}{}"} {
		raw := append([]byte(nil), b[:len(b)-1]...)
		raw = append(raw, extra...)
		if _, ok := VerifyImportRequest(raw, sign(raw), secret, now); ok {
			t.Fatal("unexpected request structure")
		}
	}
	for _, auth := range []string{"Bearer " + secret, sign(append(b, ' ')), sign(b) + "x"} {
		if _, ok := VerifyImportRequest(b, auth, secret, now); ok {
			t.Fatal("bad signature accepted")
		}
	}
}

func TestPersistOnePrivateWorkbookPermission(t *testing.T) {
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("s", 64))
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MM_REPORT_IMPORT_STATE_DIR", dir)
	req := importRequest()
	g := WorkbookGrant{ID: uuid.NewString(), Chat: req.Chat, User: req.User, TargetJob: req.Job}
	var checks atomic.Int32
	var workers sync.WaitGroup
	failures := make(chan error, 5)
	for range 5 {
		workers.Go(func() {
			failures <- ConfirmWorkbookImport(t.Context(), g, req, func() error { checks.Add(1); return nil })
		})
	}
	workers.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	if checks.Load() != 1 {
		t.Fatal("concurrent permission check", checks.Load())
	}
	denied := func() error { return errors.New("new source permission denied") }
	second := req
	second.Invocation = uuid.NewString()
	if err := ConfirmWorkbookImport(t.Context(), g, second, denied); err != nil {
		t.Fatal("saved decision lost", err)
	}
	changed := req
	changed.Message++
	if err := ConfirmWorkbookImport(t.Context(), g, changed, denied); err == nil {
		t.Fatal("foreign click reused permission")
	}
	changed = req
	changed.GrantSHA = strings.Repeat("7", 64)
	if err := ConfirmWorkbookImport(t.Context(), g, changed, denied); err == nil {
		t.Fatal("different card reused permission")
	}
	path := filepath.Join(dir, g.ID+".json")
	if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ConfirmWorkbookImport(t.Context(), g, req, func() error { t.Fatal("re-authorized corrupted record"); return nil }); err == nil {
		t.Fatal("corrupt grant accepted")
	}
}
