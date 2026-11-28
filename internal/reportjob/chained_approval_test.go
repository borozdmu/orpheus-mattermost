package reportjob

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestChainedApprovalBindsEveryRevision(t *testing.T) {
	card, first, second := secondApprovalFixture()
	post := func(c string) string { return strings.Repeat(c, 26) }
	hash := func(c string) string { return strings.Repeat(c, 64) }
	b := MethodRevision{Original: post("1"), OriginalHash: hash("1"), Post: post("2"), PostHash: hash("2"), File: post("b"), From: card.Method, To: first.To, Approval: first.Digest(), First: 2}
	c := MethodRevision{Previous: &b, Original: b.Post, OriginalHash: b.PostHash, Post: post("3"), PostHash: hash("3"), File: post("c"), From: b.To, To: second.To, Approval: second.Digest(), First: 4}
	a := ChainedApproval{Schema: "orpheus.mattermost.method-approval.v3", Job: card.Job, Card: card.Digest(), Previous: c.Approval, From: c.To, To: hash("d"), FileName: "method.pyz", Checkpoint: hash("f"), Position: 51, Stage: 6, StoppedRun: uuid.NewString(), Failure: "marker_size_rejected"}
	if !a.Valid(card, &c) || !strings.HasSuffix(a.Command("mark"), a.Checkpoint+" "+a.StoppedRun) {
		t.Fatal("correctly linked approval rejected")
	}
	for name, change := range map[string]func(*ChainedApproval){
		"other-job":                 func(v *ChainedApproval) { v.Job = uuid.NewString() },
		"root-method":               func(v *ChainedApproval) { v.To = card.Method },
		"intermediate-method":       func(v *ChainedApproval) { v.To = b.To },
		"same-method":               func(v *ChainedApproval) { v.To = c.To },
		"wrong-previous":            func(v *ChainedApproval) { v.Previous = first.Digest() },
		"method-without-checkpoint": func(v *ChainedApproval) { v.Stage = c.First },
		"unknown-failure":           func(v *ChainedApproval) { v.Failure = "timeout" },
		"missing-run":               func(v *ChainedApproval) { v.StoppedRun = "" },
		"path":                      func(v *ChainedApproval) { v.FileName = "../method.pyz" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := a
			change(&bad)
			if bad.Valid(card, &c) || bad.Digest() == a.Digest() {
				t.Fatal("accepted invalid approval")
			}
		})
	}
	d := MethodRevision{Previous: &c, StoppedRun: a.StoppedRun, Original: c.Post, OriginalHash: c.PostHash, Post: post("4"), PostHash: hash("4"), File: post("d"), From: c.To, To: a.To, Approval: a.Digest(), First: a.Stage}
	restored, _ := json.Marshal(d)
	var copy MethodRevision
	if json.Unmarshal(restored, &copy) != nil || !d.valid(card) || !d.Match(copy) {
		t.Fatal("valid chain failed round trip")
	}
	copy.Previous.Previous.PostHash = hash("5")
	if d.Match(copy) || copy.valid(card) {
		t.Fatal("accepted modified ancestor")
	}
	cycle := d
	cycle.Previous = &cycle
	if cycle.valid(card) || cycle.Match(cycle) {
		t.Fatal("cycle accepted")
	}
	dir := t.TempDir()
	t.Setenv("MM_REPORT_METHOD_APPROVAL_DIR", dir)
	path := filepath.Join(dir, c.Approval+".json")
	data, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if _, err := LoadChainedApproval(card, &c); err == nil {
			t.Fatal("untrusted owner")
		}
		return
	}
	if actual, err := LoadChainedApproval(card, &c); err != nil || actual != a {
		t.Fatal("trusted indexed file", err)
	}
	for _, malformed := range []string{string(data) + " {}", strings.Replace(string(data), `"failure":`, `"failure":"marker_size_rejected","failure":`, 1), strings.Replace(string(data), `"schema":`, `"extra":true,"schema":`, 1)} {
		if err := os.WriteFile(path, []byte(malformed), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadChainedApproval(card, &c); err == nil {
			t.Fatal("ambiguous approval accepted")
		}
	}
}
