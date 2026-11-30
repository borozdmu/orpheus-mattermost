package reportjob

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestOwnerWorkbookCorrectionDocument(t *testing.T) {
	id1 := func(c string) string { return strings.Repeat(c, 26) }
	hash := func(c string) string { return strings.Repeat(c, 64) }
	g := WorkbookGrant{ID: uuid.NewString(), File: id1("f"), Post: id1("p"), SHA: hash("b"), MethodSHA: hash("6"), Run: uuid.NewString(), Session: uuid.NewString()}
	c := OwnerWorkbookCorrection{Schema: "orpheus.mattermost.owner-workbook-correction.v1", Grant: g.ID, GrantSHA: hash("a"), OriginalMethod: hash("5"), OriginalPost: id1("o"), OriginalFile: id1("i"), OriginalSHA: hash("c"), OriginalSize: 777, CheckpointRun: uuid.NewString(), CheckpointSession: uuid.NewString(), CheckpointFile: id1("j"), CheckpointPost: id1("k"), CheckpointPosition: 98, CheckpointSHA: hash("1"), OwnerPostSHA: hash("d"), OwnerPostAt: 45, Name: "Book.xlsx"}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if got, e := decodeOwnerWorkbookCorrection(raw, g, c.GrantSHA); e != nil || got != c {
		t.Fatal(e)
	}
	if os.Geteuid() == 0 {
		d := t.TempDir()
		t.Setenv("MM_REPORT_IMPORT_GRANT_DIR", d)
		if err := os.WriteFile(filepath.Join(d, g.ID+".owner-correction.json"), raw, 0440); err != nil {
			t.Fatal(err)
		}
		if got, err := LoadOwnerWorkbookCorrection(g, c.GrantSHA); err != nil || got != c {
			t.Fatal("protected correction", err)
		}
	}
	for key, replacement := range map[string]any{"schema": "other", "grant_id": uuid.NewString(), "grant_sha256": hash("4"), "original_file_sha256": g.SHA, "original_post_id": g.Post, "original_file_id": g.File, "original_method_sha256": g.MethodSHA, "original_file_size": -1, "checkpoint_position": 0, "checkpoint_run_id": g.Run, "checkpoint_session_id": g.Session, "checkpoint_post_id": g.Post, "checkpoint_file_id": g.File, "checkpoint_sha256": "x", "owner_post_at": 0, "owner_post_sha256": "x", "file_name": "../Book.xlsx", "extra": "extra"} {
		t.Run(key, func(t *testing.T) {
			var m map[string]any
			if e := json.Unmarshal(raw, &m); e != nil {
				t.Fatal(e)
			}
			m[key] = replacement
			b, e := json.Marshal(m)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = decodeOwnerWorkbookCorrection(b, g, c.GrantSHA); e == nil {
				t.Fatalf("accepted %s", key)
			}
			delete(m, key)
			b, e = json.Marshal(m)
			if e != nil {
				t.Fatal(e)
			}
			if key != "extra" {
				if _, e = decodeOwnerWorkbookCorrection(b, g, c.GrantSHA); e == nil {
					t.Fatal("accepted missing field")
				}
			}
		})
	}
}
