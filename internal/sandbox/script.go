// Package sandbox supplies file hooks without modifying AgentBox templates.
package sandbox

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"fmt"
	"sync"
)

//go:embed files.py
var source []byte

// These hashes identify the reviewed predecessor, including the exact commands
// (not just the Python source). Core independently approves the transition.
const (
	PreviousDigest          = "cebe56e3e67ff82974cb7089446bf46924c33a11da02891339e2f1fc50d4d581"
	PreviousBeforeRunSHA256 = "6ba92c205d2fc289016b84d87ea0cfb4bbf552393cfe66f2c116d928c6a87a1d"
	PreviousAfterRunSHA256  = "d5b0bf66476d262a1a7a56de62da9232849c513341cb98dae04a9020b18765f9"
)

// The other side of the reviewed unmarked transition. Never use these
// fingerprints as an access decision or as a skill bundle binding.
const (
	PairedDigest          = "b10f85ea0e40a2aa70ebadc2cb5178a85e42dca7270902b82ba56cb7e302d85d"
	PairedBeforeRunSHA256 = "949e1cc6f9f779c6c586407fc94ef91bc68d18a5e0d5ce5932e2c56a0dbb23f8"
	PairedAfterRunSHA256  = "be540c0a46cd731e97a2339cdf94dabf438cd2c56c55a83431efd1bfe08caf4a"
)

// Digest pins sandbox code in the workflow's effective revision.
func Digest() string { return fmt.Sprintf("%x", sha256.Sum256(source)) }

func Path() string { return ".orpheus/mattermost/code/" + Digest() + ".py" }

// Bootstrap runs with -c, leaving stdin available for binary clarification data.
// Code is installed atomically under its content hash and never replaces another version.
var Bootstrap = sync.OnceValue(func() string {
	var packed bytes.Buffer
	writer := zlib.NewWriter(&packed)
	_, _ = writer.Write(source)
	_ = writer.Close()
	return fmt.Sprintf(`import base64,hashlib,os,sys,zlib
source=zlib.decompress(base64.b64decode(%q))
assert hashlib.sha256(source).hexdigest()==%q
ns={"__name__":"mattermost_files"}
exec(compile(source,%q,"exec"),ns)
try:
    with ns["step"]("script_installation"):
        store=ns["Store"](os.environ["ORPHEUS_WORKSPACE_PATH"])
        try:
            store.write(%q,source)
        finally:
            store.close()
    ns["main"](sys.argv[1])
except Exception as error:
    ns["report_failure"](error)
    sys.exit(1)
`, base64.StdEncoding.EncodeToString(packed.Bytes()), Digest(), Path(), Path())
})

func BeforeRun() string {
	return "#!/bin/sh\nset -eu\nexec python3 -I -c '" + Bootstrap() + "' prepare-input\n"
}

// AfterRun verifies the installed bytes before executing the session's pinned code.
func AfterRun() string {
	code := fmt.Sprintf(`import errno,hashlib,os,sys
try:
    name=os.path.join(os.environ["ORPHEUS_WORKSPACE_PATH"],%q)
    with open(name,"rb") as stream:
        source=stream.read(65537)
except OSError as error:
    kind=type(error).__name__
    code=error.errno
    label=errno.errorcode.get(code,"UNKNOWN")
    print("Mattermost file hook failed: stage=script_loading; %%s: errno=%%s (%%s)" %% (kind,code,label),file=sys.stderr)
    sys.exit(1)
except KeyError:
    sys.exit("Mattermost file hook failed: stage=script_loading; ORPHEUS_WORKSPACE_PATH is missing")
if hashlib.sha256(source).hexdigest()!=%q:
    sys.exit("Mattermost file hook failed: stage=script_integrity; script checksum mismatch")
exec(compile(source,name,"exec"))
`, Path(), Digest())
	return "#!/bin/sh\nset -eu\nexec python3 -I -c '" + code + "' export-output\n"
}

//go:embed report.py
var reportSource []byte

// ReportBeforeRun installs no transport credential and runs the reviewed job
// before any model tool can mutate its workspace or output.
func ReportBeforeRun() string {
	var packed bytes.Buffer
	w := zlib.NewWriter(&packed)
	_, _ = w.Write(source)
	_, _ = w.Write([]byte("\n"))
	_, _ = w.Write(reportSource)
	_ = w.Close()
	command := fmt.Sprintf("import base64,zlib\nns={\"__name__\":\"report_hook\"}\nexec(zlib.decompress(base64.b64decode(%q)),ns)\ntry:\n ns[\"report_step\"](ns)\nexcept Exception as e:\n ns[\"report_failure\"](e)\n raise SystemExit(1)", base64.StdEncoding.EncodeToString(packed.Bytes()))
	return "#!/bin/sh\nset -eu\nexec python3 -I -c '" + command + "'\n"
}
