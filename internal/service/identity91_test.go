package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	api "github.com/orpheus-agents/orpheus/client"
)

type identityMM91 struct {
	*waitMM89
	me   mattermost.User
	deny *bool
}

func (m identityMM91) Post(ctx context.Context, id string) (mattermost.Post, error) {
	if *m.deny {
		return mattermost.Post{}, errPairUnproved
	}
	return m.waitMM89.Post(ctx, id)
}
func (m identityMM91) Me(context.Context) (mattermost.User, error) { return m.me, nil }
func (m identityMM91) Thread(_ context.Context, root string) ([]mattermost.Post, error) {
	var posts []mattermost.Post
	for _, p := range m.posts {
		if p.Root() == root {
			posts = append(posts, p)
		}
	}
	return posts, nil
}

func TestIdentity91(t *testing.T) {
	fixtureOrigins(t)
	oldPin := startupPin
	startupPin = testPin()
	t.Cleanup(func() { startupPin = oldPin })
	for _, mode := range []string{"same", "text", "edit", "author", "created", "files", "props", "late", "new", "new_after_change", "root", "restored", "lost", "late_read", "late_files", "later", "later_root", "root_changed_new", "duplicate", "deleted", "unchanged_root", "unrelated_root", "independent_after_late", "restored_late", "missing", "profile", "profile_changed", "update"} {
		t.Run(mode, func(t *testing.T) {
			i := 0
			if mode == "root" || mode == "unchanged_root" || mode == "later_root" || mode == "root_changed_new" {
				i = 1
			}
			e, core, r, k, _, src := recoveryFixture(t, i, 48+5*i)
			cfg, err := counselLoad(t, counselRole(counselBase(r.bot), 99))
			if err != nil {
				t.Fatal(err)
			}
			w, err := cfg.Workflows[0].ForChat(k.Channel)
			if err != nil {
				t.Fatal(err)
			}
			e.Bot.IsBot = true
			e.SourceID = w.Mattermost.Source(e.Bot.ID)
			k.Source = e.SourceID
			sample := startup86Fixture()
			for j := range sample.req.Posts {
				sample.req.Posts[j].Bot = e.Bot.ID
				sample.posts[j+1].Message = src.Message
			}
			sample.req.Nonce = strings.Repeat("a", 64)
			r.posts = sample.posts
			r.users = map[string]mattermost.User{peer86: {ID: peer86, IsBot: true}, registeredBotOne: {ID: registeredBotOne, IsBot: true, Username: "orpheus"}}
			r.audience = append(r.audience, peer86, registeredBotOne)
			deny := false
			m := identityMM91{&waitMM89{readerMM: r, fault: "download", meta: mattermost.FileInfo{ID: strings.Repeat("f", 26), PostID: src.ID, ChannelID: k.Channel, Name: "test.txt", MIME: "text/plain", Size: 3}}, e.Bot, &deny}
			r.posts[i+1].FileIDs = []string{m.meta.ID}
			src = r.posts[i+1]
			prior, transport := accountDirectoryHTTP, localInputTransport
			defer func() { accountDirectoryHTTP = prior; localInputTransport = transport }()
			roster := &currentRoster{t: t, ids: []string{author86, reader86}}
			accountDirectoryHTTP = &http.Client{Transport: &counselBotDirectory{humans: roster, owner: 99}}
			localInputTransport = func() *http.Transport {
				x := &http.Transport{}
				x.RegisterProtocol("http", localRoundTrip(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host != "local" || req.URL.Path != "/project" {
						t.Fatal("unexpected processor request")
					}
					b, _ := io.ReadAll(req.Body)
					if string(b) == "abc" {
						switch mode {
						case "late", "independent_after_late":
							r.posts[i+1].Message += " changed during projection"
						case "late_read", "restored_late":
							deny = true
						case "late_files":
							r.posts[i+1].FileIDs = nil
						}
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header)}, nil
				}))
				return x
			}
			e.API, e.Config, e.MM = recovery38Core{core}, cfg, m
			if mode == "profile" || mode == "profile_changed" {
				e.Config, err = counselLoad(t, counselBase(r.bot))
				if err != nil {
					t.Fatal(err)
				}
			}
			if stage := (&Manager{}).checkPair(t.Context(), e, sample.req); stage != "" {
				t.Fatal("closed check", stage)
			}
			e.Config = cfg
			poll := func() error { return e.Thread(t.Context(), w, k, r.channel, true) }
			err = poll()
			if errorClass(err) != "input_file_download" || len(core.attempts) != 0 {
				t.Fatal("initial file not held", err)
			}
			m.fault = ""
			p := &r.posts[i+1]
			switch mode {
			case "update":
				p.UpdateAt++
			case "missing":
				r.posts = slices.Delete(r.posts, i+1, i+2)
			case "deleted":
				p.DeleteAt = src.CreateAt + 111
			case "duplicate":
				r.posts = append(r.posts, *p)
			case "unrelated_root":
				r.posts[0].UpdateAt++
			case "text", "profile_changed", "root", "restored", "new_after_change", "root_changed_new":
				p.Message += " replaced"
			case "edit":
				p.EditAt = p.CreateAt + 10
			case "author":
				p.UserID = reader86
			case "created":
				p.CreateAt++
			case "files":
				p.FileIDs = nil
			case "props":
				p.Props = map[string]json.RawMessage{"key": json.RawMessage("true")}
			case "lost":
				core.lost = true
			}
			next := strings.Repeat("j", 26)
			if mode == "new" || mode == "new_after_change" || mode == "root_changed_new" || mode == "later" || mode == "later_root" {
				appendAccessPost(r.accessSource, k, next, reader86, "@orpheus independent", src.CreateAt+65000)
				if mode == "new" || mode == "later" || mode == "later_root" {
					m.fault = "download"
				}
			}
			err = poll()
			t.Logf("attempts=%d accepted=%d", len(core.attempts), len(core.submitted))
			switch mode {
			case "new", "new_after_change", "root_changed_new", "later", "later_root":
				if len(core.attempts) != 1 || core.attempts[0].Envelope.Anchor != next || len(core.attempts[0].Messages) != 1 || core.attempts[0].Messages[0].Text != "@orpheus independent" {
					t.Fatal("independent input blocked or mixed", err)
				}
				if !slices.Equal(core.attempts[0].Envelope.WaitingMentions, []string{waitingVersion(k, src)}) {
					t.Fatal("wrong held version")
				}
				finishOrdinary(core, k)
				core.snapshot.Sessions[0].Runs[0].Deliveries = []api.DeliveryAttempt{{Status: "failed", Reason: "audience_revoked"}}
				if mode == "later" || mode == "later_root" {
					m.fault = ""
					r.posts[i+1].Message += " new version"
					_ = poll()
					if len(core.attempts) != 1 {
						t.Fatal("changed original revived from history")
					}
				}
				r.posts[i+1] = src
				m.fault = ""
				err = poll()
				if len(core.attempts) != 2 || core.attempts[1].Envelope.Anchor != src.ID || len(core.attempts[1].Messages) != 1 || !strings.Contains(core.attempts[1].Messages[0].Text, projectionBoundary+"abc") || r.calls != 0 {
					t.Fatal("original not recovered independently", err, len(core.attempts), r.calls)
				}
			case "same", "profile", "lost", "unchanged_root", "unrelated_root":
				if len(core.attempts) != 1 || core.attempts[0].Envelope.Anchor != src.ID {
					t.Fatal("original lost", err)
				}
				core.snapshot.Sessions[0].ExternalKey = k.External()
				_ = poll()
				if len(core.attempts) != 1 {
					t.Fatal("duplicate")
				}
			default:
				if n, _, u := e.queues(); n != 1 || u != 0 {
					t.Errorf("original not held separately inputs=%d uncertain=%v", n, u > 0)
				}
				if _, held := e.get(k); held {
					t.Fatal("pending submission left after mismatch")
				}
				if len(core.attempts) != 0 || r.calls != 0 {
					t.Fatal("changed input submitted or published")
				}
				if mode == "independent_after_late" {
					appendAccessPost(r.accessSource, k, next, reader86, "@orpheus independent", src.CreateAt+65000)
					err = poll()
					if len(core.attempts) != 1 || core.attempts[0].Envelope.Anchor != next {
						t.Fatal("frozen input blocked new question", err)
					}
				}
				if mode == "restored" || mode == "restored_late" {
					deny = false
					if mode == "restored_late" {
						mode = "same"
					}
					r.posts[i+1] = src
					err = poll()
					if len(core.attempts) != 1 || core.attempts[0].Envelope.Anchor != src.ID {
						t.Fatal("restored original blocked", err)
					}
				}
			}
		})
	}
}
