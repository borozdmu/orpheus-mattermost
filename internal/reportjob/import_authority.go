package reportjob

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/google/uuid"
)

type importAdmission struct {
	Grant           string `json:"grant_id"`
	SHA             string `json:"grant_sha256"`
	Job             string `json:"job_id"`
	Chat            int64  `json:"chat_id"`
	User            int64  `json:"user_id"`
	Click           int64  `json:"click_id"`
	FirstInvocation string `json:"first_invocation"`
}

func (a importAdmission) seal(secret string) []byte {
	raw, _ := json.Marshal(a)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("orpheus.mattermost.initial-workbook-permission.v1\n"))
	mac.Write(raw)
	return append(append(raw, '\n'), []byte(hex.EncodeToString(mac.Sum(nil)))...)
}

// ConfirmWorkbookImport stores one positive decision for the original private
// job and native click. The grant digest binds both identities and the final
// source file, including the source method, receipt and semantic profile.
func ConfirmWorkbookImport(ctx context.Context, g WorkbookGrant, r ImportRequest, confirm func() error) error {
	path := os.Getenv("MM_REPORT_IMPORT_STATE_DIR")
	secret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
	denied := errors.New("initial workbook permission unconfirmed")
	if len(secret) < 32 || !filepath.IsAbs(path) || filepath.Clean(path) != path || !GUID(g.ID) || r.Job != g.TargetJob || r.Chat != g.Chat || r.User != g.User || r.Chat != r.User || r.Message <= 0 || !GUID(r.Invocation) || !sha.MatchString(r.GrantSHA) {
		return denied
	}
	lock, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	st, err := lock.Stat()
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0700 || int(st.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return denied
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	pinned, err := root.Stat(".")
	if err != nil || !os.SameFile(st, pinned) {
		return denied
	}
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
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
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	want := importAdmission{g.ID, r.GrantSHA, r.Job, r.Chat, r.User, r.Message, r.Invocation}
	name := g.ID + ".json"
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err == nil {
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return denied
		}
		raw, err := io.ReadAll(io.LimitReader(f, 4097))
		doc, _, ok := bytes.Cut(raw, []byte{'\n'})
		var stored importAdmission
		if err != nil || len(raw) > 4096 || !ok || json.Unmarshal(doc, &stored) != nil || !GUID(stored.FirstInvocation) || !hmac.Equal(raw, stored.seal(secret)) {
			return denied
		}
		want.FirstInvocation = stored.FirstInvocation
		if want != stored {
			return denied
		}
		// A prior fsync failure after the link may leave an already valid file.
		return lock.Sync()
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = confirm(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	tmp := ".new-" + uuid.NewString()
	f, err = root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	_, err = f.Write(want.seal(secret))
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = root.Rename(tmp, name); err != nil {
		return err
	}
	return lock.Sync()
}
