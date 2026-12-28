package sandbox

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLocalHookDefaultBytesUnchanged(t *testing.T) {
	code := fmt.Sprintf(`import base64,hashlib
source=base64.b64decode(%q)
assert hashlib.sha256(source).hexdigest()==%q
exec(compile(source,"local-tools","exec"),{"__name__":"__main__"})
`, base64.StdEncoding.EncodeToString(localSource), LocalDigest())
	prefix := "#!/bin/sh\nset -eu\nexec python3 -I -c '" + code + "' "
	if LocalBeforeRun("") != prefix+"prepare\n" || LocalAfterRun() != prefix+"export\n" {
		t.Fatal("default local hooks changed")
	}
}

func TestLocalBootstrapRunsAfterPreparationAndFailsClosed(t *testing.T) {
	for _, scenario := range []string{"valid", "prepare failure", "bootstrap failure"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			source := []byte("print('client must not execute')")
			raw, err := json.Marshal(map[string]any{"directory": ".agent-memory", "source_b64": base64.StdEncoding.EncodeToString(source), "sha256": fmt.Sprintf("%x", sha256.Sum256(source))})
			if err != nil {
				t.Fatal(err)
			}
			script := `import os,json
from pathlib import Path
p=Path(os.environ['ORPHEUS_WORKSPACE_PATH'])
assert (p/'.agent-memory/client.py').read_text()=="print('client must not execute')"
assert json.loads((p/'.agent-memory/current-run.json').read_text())['run_id']==os.environ['ORPHEUS_RUN_ID']
(p/'bootstrap-done').write_text("safe ' quotes ; $()")
`
			run := "22222222-2222-4222-8222-222222222222"
			if scenario == "prepare failure" {
				run = "invalid"
			}
			if scenario == "bootstrap failure" {
				script = "raise RuntimeError('synthetic bootstrap failure')\n" + script
			}
			cmd := exec.CommandContext(t.Context(), "sh", "-c", LocalBeforeRun(script))
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "ORPHEUS_WORKSPACE_PATH=" + dir, "ORPHEUS_SESSION_ID=11111111-1111-4111-8111-111111111111", "ORPHEUS_RUN_ID=" + run, "ORPHEUS_LOCAL_TOOL_MEMORY=" + base64.StdEncoding.EncodeToString(raw)}
			out, err := cmd.CombinedOutput()
			if (err == nil) != (scenario == "valid") {
				t.Fatalf("hook: %v %s", err, out)
			}
			_, err = os.Stat(filepath.Join(dir, "bootstrap-done"))
			if (err == nil) != (scenario == "valid") {
				t.Fatal("bootstrap ran after failed preparation or failure was swallowed")
			}
		})
	}
}

func TestPublishedDraftDataOnly(t *testing.T) {
	const sid = "11111111-1111-4111-8111-111111111111"
	const rid = "22222222-2222-4222-8222-222222222222"
	const op = "33333333-3333-4333-8333-333333333333"
	const label = "draft.txt"
	for _, mode := range []string{"ok", "different_run", "different_session", "bad_hash", "size", "traversal", "symlink", "invalid_type"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			workspace := filepath.Join(home, "workspace")
			archive := filepath.Join(workspace, ".orpheus-output", "previous-runs")
			dir := filepath.Join(home, ".orpheus", "hooks", op)
			for _, path := range []string{workspace, dir} {
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			source := []byte("raise RuntimeError('no client launch during preparation')")
			tool, _ := json.Marshal(map[string]any{"directory": ".orpheus-output", "source_b64": base64.StdEncoding.EncodeToString(source), "sha256": fmt.Sprintf("%x", sha256.Sum256(source)), "after_run": true})
			data := []byte("raise RuntimeError('file contents are data')\n")
			m := map[string]any{"session": sid, "run": rid, "name": label, "size": len(data), "sha256": fmt.Sprintf("%x", sha256.Sum256(data)), "data": data}
			switch mode {
			case "different_run":
				m["run"] = op
			case "different_session":
				m["session"] = op
			case "bad_hash":
				m["data"] = append([]byte("X"), data[1:]...)
			case "size":
				m["size"] = len(data) - 1
			case "traversal":
				m["name"] = "../draft.txt"
			case "invalid_type":
				m["name"] = "x.py"
			case "symlink":
				if err := os.MkdirAll(filepath.Dir(archive), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(home, archive); err != nil {
					t.Fatal(err)
				}
			}
			raw, _ := json.Marshal(m)
			packet := filepath.Join(dir, "previous.json")
			if err := os.WriteFile(packet, raw, 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "sh", "-c", DraftBeforeRun(""))
			cmd.Dir = workspace
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "ORPHEUS_WORKSPACE_PATH=" + workspace, "ORPHEUS_SESSION_ID=" + sid, "ORPHEUS_RUN_ID=" + rid, "ORPHEUS_HOOK_OPERATION_ID=" + op, "ORPHEUS_LOCAL_TOOL_OUTPUT=" + base64.StdEncoding.EncodeToString(tool)}
			output, err := cmd.CombinedOutput()
			if (err == nil) != (mode == "ok") {
				t.Fatalf("operation %v %s", err, output)
			}
			if _, err := os.Stat(packet); !os.IsNotExist(err) {
				t.Fatal("packet not consumed")
			}
			path := filepath.Join(archive, "published-"+op, label)
			if mode == "ok" {
				t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0700) })
				got, err := os.ReadFile(path)
				if err != nil || string(got) != string(data) || len(output) != 0 {
					t.Fatal("not data only")
				}
				if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0400 {
					t.Fatal("wrong file permissions")
				}
			} else if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("unverified draft")
			}
			if _, err := os.Stat(filepath.Join(workspace, ".orpheus-output", "files")); !os.IsNotExist(err) {
				t.Fatal("stale outbox")
			}
		})
	}
}
