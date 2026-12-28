package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type localUploadMM struct {
	outputSource
	uploads int
	channel string
	data    []byte
}

func (m *localUploadMM) Upload(_ context.Context, channel, _ string, reader io.Reader) (mattermost.FileInfo, error) {
	m.uploads++
	m.channel = channel
	data, err := io.ReadAll(reader)
	m.data = data
	m.file = mattermost.FileInfo{ID: strings.Repeat("f", 26)}
	return m.file, err
}

type localRoundTrip func(*http.Request) (*http.Response, error)

type originalReceiptSource struct{ *fakeSource }

func (s originalReceiptSource) File(_ context.Context, id string) (mattermost.FileInfo, error) {
	info := mattermost.FileInfo{ID: id}
	for _, post := range s.posts {
		for _, f := range post.FileIDs {
			if f == id {
				info.PostID = post.ID
			}
		}
	}
	return info, nil
}

func TestConfirmOriginalsNeedsEveryPublishedFile(t *testing.T) {
	ctx := t.Context()
	mm := originalReceiptSource{&fakeSource{bot: "bot"}}
	key := conversation.Key{Source: "src", Workflow: "flow", Channel: "channel", Root: "root"}
	p := &delivery.Publisher{MM: mm, Key: key, BotID: mm.bot}
	files := []attachments.Artifact{
		{ArtifactID: strings.Repeat("a", 64), SHA256: attachments.Hash([]byte("one")), FileID: strings.Repeat("c", 26)},
		{ArtifactID: strings.Repeat("b", 64), SHA256: attachments.Hash([]byte("two")), FileID: strings.Repeat("d", 26)},
	}
	calls := 0
	client := &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		var data map[string]json.RawMessage
		var ids []string
		if req.Method != "POST" || req.URL.Path != "/delivered" || json.NewDecoder(req.Body).Decode(&data) != nil ||
			len(data) != 3 || string(data["session_id"]) != `"s"` || string(data["run_id"]) != `"r"` ||
			json.Unmarshal(data["artifact_ids"], &ids) != nil || len(ids) != 2 || ids[0] != files[0].ArtifactID || ids[1] != files[1].ArtifactID {
			t.Fatal("wrong receipt or unexpected disclosure")
		}
		if calls == 1 {
			return nil, errors.New("receipt response lost")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"delivered":true}`))}, nil
	})}
	check := func() error { return confirmOriginals(ctx, client, p, "s", "r", "answer", files) }
	if check() == nil || calls != 0 {
		t.Fatal("unpublished uploads acknowledged")
	}
	part := delivery.Parts(key, "s", "r", "answer", "done", conversation.Render{Version: 1, MaxChars: 20}, files)[0]
	if err := p.Publish(ctx, part); err != nil {
		t.Fatal(err)
	}
	ids := p.Posts[0].FileIDs
	p.Posts[0].FileIDs = ids[:1]
	if check() == nil || calls != 0 {
		t.Fatal("partial output acknowledged")
	}
	p.Posts[0].FileIDs = ids
	if confirmOriginals(ctx, client, p, "s", "r", "answer", []attachments.Artifact{files[1], files[0]}) == nil || calls != 0 {
		t.Fatal("reordered output acknowledged")
	}
	if check() == nil || calls != 1 {
		t.Fatal("lost response treated as confirmed")
	}
	p = &delivery.Publisher{MM: mm, Key: key, BotID: mm.bot}
	if err := p.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := check(); err != nil || calls != 2 || mm.calls != 1 {
		t.Fatal("reconciliation did not use only the receipt", err, calls, mm.calls)
	}
	p.SkipAttachments = true
	if err := check(); err != nil || calls != 2 {
		t.Fatal("skipped attachments acknowledged")
	}
}

func (f localRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLocalOutputPublicationAndRestart(t *testing.T) {
	for _, scenario := range []string{"success", "bad-hash", "foreign-run", "foreign-file-id", "audience-revoked", "missing-hook", "running-hook", "failed-hook", "truncated-hook", "unsealed"} {
		t.Run(scenario, func(t *testing.T) {
			data := []byte("Крокус [EMAIL_ADDRESS_synthetic]")
			file := attachments.Artifact{ArtifactID: strings.Repeat("a", 64), Name: "document-01.text-version.txt", SHA256: attachments.Hash(data), Size: int64(len(data))}
			sid, rid := "session", "run"
			manifest := localManifest{Schema: 1, SessionID: sid, RunID: rid, Stage: "sealed", Files: []attachments.Artifact{file}}
			run := conversation.Run{ID: rid, Status: "completed", Hooks: []conversation.Hook{{Name: "after_run", Status: "completed", Completeness: "complete"}}}
			if scenario == "foreign-run" {
				manifest.RunID = "different"
			}
			if scenario == "foreign-file-id" {
				manifest.Files[0].FileID = "foreign"
			}
			if scenario == "unsealed" {
				manifest.Stage = "staging"
			}
			if scenario == "missing-hook" {
				run.Hooks = nil
			}
			switch scenario {
			case "running-hook":
				run.Hooks[0].Status = "running"
			case "failed-hook":
				run.Hooks[0].Status = "failed"
			case "truncated-hook":
				run.Hooks[0].Completeness = "truncated"
			}
			mm := &localUploadMM{fakeSource: &fakeSource{bot: "bot"}}
			e := &Engine{MM: mm}
			p := &delivery.Publisher{MM: mm, BotID: "bot", Key: conversation.Key{Source: "source", Workflow: "legal", Channel: "channel", Root: "root"}}
			gates := 0
			p.BeforeCreate = func(context.Context) error {
				gates++
				if scenario == "audience-revoked" {
					return errors.New("denied")
				}
				return nil
			}
			relayCalls := 0
			client := &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
				relayCalls++
				var b []byte
				switch req.URL.Path {
				case "/manifest":
					b, _ = json.Marshal(manifest)
				case "/read":
					b = data
					if scenario == "bad-hash" {
						b = bytes.Repeat([]byte("x"), len(data))
					}
				default:
					t.Fatal("unexpected relay operation")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header)}, nil
			})}
			env := conversation.Envelope{Channel: "channel", Request: attachments.Request{Limits: config.Files{MaxOutputFiles: 15, MaxOutputBytes: 4 << 20}}}
			session := conversation.Session{ID: sid}
			out, err := e.projectLocalOutput(t.Context(), p, session, run, env, client, false)
			if scenario != "success" {
				if err == nil || mm.uploads != 0 {
					t.Fatal("unsafe output uploaded", err, mm.uploads)
				}
				if strings.HasSuffix(scenario, "-hook") && relayCalls != 0 {
					t.Fatal("incomplete hook reached the relay", relayCalls)
				}
				return
			}
			if err != nil || len(out.Files) != 1 || !bytes.Equal(mm.data, data) || mm.channel != "channel" || gates != 1 {
				t.Fatal("export failed", out, err, gates)
			}
			parts := delivery.Parts(p.Key, sid, rid, "answer", "Ready", conversation.Render{Version: 1, MaxChars: 100}, out.Files)
			for _, part := range parts {
				if err := p.Publish(t.Context(), part); err != nil {
					t.Fatal(err)
				}
			}
			recovered := &delivery.Publisher{MM: mm, BotID: p.BotID, Key: p.Key, BeforeCreate: p.BeforeCreate}
			if err := recovered.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err = e.projectLocalOutput(t.Context(), recovered, session, run, env, client, false); err != nil {
				t.Fatal(err)
			}
			if mm.uploads != 1 || mm.calls != 1 || gates != 2 {
				t.Fatal("duplicate delivery or missing audience check", mm.uploads, mm.calls, gates)
			}
		})
	}
}

func TestOldLocalRunReplayDoesNotAcquireFileExport(t *testing.T) {
	e, _, mm, _, key := fixture(t)
	env := input("initial")
	env.Source, env.Workflow, env.Channel, env.Root = key.Source, key.Workflow, key.Channel, key.Root
	run := conversation.Run{ID: "run", Status: "completed", AgentStatus: "completed", FinalMessageID: "answer"}
	session := conversation.Session{ID: "session", Messages: []conversation.Message{
		{RunID: run.ID, Role: "user", Metadata: testMetadata(env)},
		{ID: "answer", RunID: run.ID, Role: "assistant", Kind: "answer", Text: "Already delivered", Position: 1},
	}}
	p := &delivery.Publisher{MM: mm, BotID: mm.bot, Key: key}
	for _, part := range delivery.Parts(key, session.ID, run.ID, "answer", "Already delivered", env.Render, nil) {
		if err := p.Publish(t.Context(), part); err != nil {
			t.Fatal(err)
		}
	}
	w := e.Config.Workflows[0]
	w.Access = &config.Access{ChannelOnly: true, LocalServices: true, LocalFiles: true}
	// Old metadata deliberately has no current access proof. BeforeCreate would
	// fail immediately; a delivered receipt must not reach that guard or relay.
	for range 2 {
		recovered := &delivery.Publisher{MM: mm, BotID: mm.bot, Key: key}
		if err := recovered.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := e.publish(t.Context(), recovered, session, run, w); err != nil {
			t.Fatal("old receipt acquired a new export or publication", err)
		}
		if recovered.NoticeExists("attachments_failed", run.ID) || e.outputQueue[run.ID] || mm.calls != 1 {
			t.Fatal("replay changed a delivered run", mm.calls, e.outputQueue)
		}
	}
}

func TestFrozenLocalExportCannotBeDisabledByWorkflow(t *testing.T) {
	for _, metadataFlag := range []bool{false, true} {
		for _, currentFlag := range []bool{false, true} {
			e, _, mm, _, key := fixture(t)
			env := input("initial")
			env.LocalFiles = metadataFlag
			run := conversation.Run{ID: "run", Status: "completed", AgentStatus: "completed"}
			// The immutable session hook identifies already-admitted inputs that
			// predate the metadata flag, even if after_run has no result at all.
			session := conversation.Session{ID: "session", LocalFiles: !metadataFlag, Messages: []conversation.Message{{RunID: run.ID, Role: "user", Metadata: testMetadata(env)}}}
			w := e.Config.Workflows[0]
			w.Access = &config.Access{LocalServices: true, LocalFiles: currentFlag}
			p := &delivery.Publisher{MM: mm, BotID: mm.bot, Key: key}
			if err := e.publish(t.Context(), p, session, run, w); err == nil || !e.outputQueue[run.ID] || mm.calls != 0 {
				t.Fatal("incomplete frozen export bypassed the publication guard", metadataFlag, currentFlag, err)
			}
		}
	}
}

func TestLocalOutputOriginalNamesOnlyWhenSelected(t *testing.T) {
	cases := []struct {
		name     string
		original bool
		ok       bool
	}{
		{"MQL_2026.xlsx", true, true},
		{"Отчёт по лидам (ноябрь).xlsx", true, true},
		{"document-01.text-version.xlsx", true, true},
		{"MQL_2026.xlsx", false, false},
		{"document-01.text-version.xlsx", false, true},
		{".hidden.xlsx", true, false},
		{"../escape.xlsx", true, false},
		{"dir/report.xlsx", true, false},
		{"macro.xlsm", true, false},
		{"script.sh", true, false},
		{strings.Repeat("a", 121) + ".csv", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data := []byte("synthetic table")
			sid, rid := "session", "run"
			file := attachments.Artifact{ArtifactID: strings.Repeat("b", 64), Name: c.name, SHA256: attachments.Hash(data), Size: int64(len(data))}
			manifest := localManifest{Schema: 1, SessionID: sid, RunID: rid, Stage: "sealed", Files: []attachments.Artifact{file}}
			run := conversation.Run{ID: rid, Status: "completed", Hooks: []conversation.Hook{{Name: "after_run", Status: "completed", Completeness: "complete"}}}
			mm := &localUploadMM{fakeSource: &fakeSource{bot: "bot"}}
			e := &Engine{MM: mm}
			p := &delivery.Publisher{MM: mm, BotID: "bot", Key: conversation.Key{Source: "source", Workflow: "dev", Channel: "channel", Root: "root"}, BeforeCreate: func(context.Context) error { return nil }}
			client := &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
				b := data
				if req.URL.Path == "/manifest" {
					b, _ = json.Marshal(manifest)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header)}, nil
			})}
			env := conversation.Envelope{Channel: "channel", Request: attachments.Request{Limits: config.Files{MaxOutputFiles: 15, MaxOutputBytes: 30 << 20}}}
			out, err := e.projectLocalOutput(t.Context(), p, conversation.Session{ID: sid}, run, env, client, c.original)
			if (err == nil) != c.ok || c.ok && (len(out.Files) != 1 || out.Files[0].Name != c.name) || !c.ok && mm.uploads != 0 {
				t.Fatal("unexpected name policy", err, out, mm.uploads)
			}
		})
	}
}

func TestLocalOutputOriginalLimitsAndDuplicateNames(t *testing.T) {
	for _, scenario := range []string{"duplicate name", "too large"} {
		t.Run(scenario, func(t *testing.T) {
			sid, rid := "session", "run"
			files := []attachments.Artifact{{ArtifactID: strings.Repeat("c", 64), Name: "a.xlsx", SHA256: strings.Repeat("d", 64), Size: 1}}
			if scenario == "duplicate name" {
				files = append(files, attachments.Artifact{ArtifactID: strings.Repeat("e", 64), Name: "a.xlsx", SHA256: strings.Repeat("d", 64), Size: 1})
			} else {
				files[0].Size = (10 << 20) + 1
			}
			manifest := localManifest{Schema: 1, SessionID: sid, RunID: rid, Stage: "sealed", Files: files}
			run := conversation.Run{ID: rid, Status: "completed", Hooks: []conversation.Hook{{Name: "after_run", Status: "completed", Completeness: "complete"}}}
			mm := &localUploadMM{fakeSource: &fakeSource{bot: "bot"}}
			e := &Engine{MM: mm}
			p := &delivery.Publisher{MM: mm, BotID: "bot", Key: conversation.Key{Source: "source", Workflow: "dev", Channel: "channel", Root: "root"}, BeforeCreate: func(context.Context) error { return nil }}
			client := &http.Client{Transport: localRoundTrip(func(*http.Request) (*http.Response, error) {
				b, _ := json.Marshal(manifest)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header)}, nil
			})}
			env := conversation.Envelope{Channel: "channel", Request: attachments.Request{Limits: config.Files{MaxOutputFiles: 15, MaxOutputBytes: 30 << 20}}}
			if _, err := e.projectLocalOutput(t.Context(), p, conversation.Session{ID: sid}, run, env, client, true); err == nil || mm.uploads != 0 {
				t.Fatal("invalid original output accepted", err, mm.uploads)
			}
		})
	}
}

func TestOutputExportForConnectorInput(t *testing.T) {
	w := config.Workflow{Access: &config.Access{ConnectorInput: true, LocalFiles: true, LocalFilesOriginal: true}}
	cases := []struct {
		env           conversation.Envelope
		export, local bool
	}{
		{conversation.Envelope{ConnectorInput: true, LocalFiles: true, LocalFilesOriginal: true}, true, true},
		{conversation.Envelope{ConnectorInput: true}, false, false},
		{conversation.Envelope{}, true, false},
	}
	for _, c := range cases {
		if export, local := outputExport(w, c.env, conversation.Session{}); export != c.export || local != c.local {
			t.Errorf("%+v: export=%v local=%v", c.env, export, local)
		}
	}
}

// The relay and Mattermost both run in memory. An upload is not a post.
type originalTestMM struct {
	originalReceiptSource
	uploads int
	lookups int
	fault   string
}

func (m *originalTestMM) Upload(_ context.Context, channel, name string, r io.Reader) (mattermost.FileInfo, error) {
	m.uploads++
	data, err := io.ReadAll(r)
	if m.fault == "lost upload" {
		return mattermost.FileInfo{}, errors.New("lost upload response")
	}
	id := strings.Repeat("c", 26)
	if name == "two.txt" && m.fault != "duplicate" {
		id = strings.Repeat("d", 26)
	}
	return mattermost.FileInfo{ID: id, ChannelID: channel, Name: name, Size: int64(len(data))}, err
}

func (m *originalTestMM) File(ctx context.Context, id string) (mattermost.FileInfo, error) {
	info, err := m.originalReceiptSource.File(ctx, id)
	if info.PostID != "" {
		m.lookups++
		switch m.fault {
		case "deleted":
			info.DeleteAt = new(int64(123))
		case "other channel":
			info.ChannelID = strings.Repeat("x", 26)
		case "temporary":
			return info, errors.New("temporary file lookup failure")
		case "temporary on recheck":
			if m.lookups == 2 {
				return info, errors.New("lookup failed during receipt recheck")
			}
		}
	}
	return info, err
}

func TestOriginalReceiptLinks(t *testing.T) {
	for _, fault := range []string{"duplicate", "deleted", "other channel", "repair", "unrelated repair", "unrecorded repair"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			_, api, source, _, key := fixture(t)
			mm := &originalTestMM{originalReceiptSource: originalReceiptSource{source}}
			p := &delivery.Publisher{MM: mm, BotID: mm.bot, Key: key, Journal: api}
			files := []attachments.Artifact{
				{ArtifactID: strings.Repeat("a", 64), SHA256: attachments.Hash([]byte("one")), FileID: strings.Repeat("c", 26)},
				{ArtifactID: strings.Repeat("b", 64), SHA256: attachments.Hash([]byte("two")), FileID: strings.Repeat("d", 26)},
			}
			if fault == "duplicate" {
				files[1].FileID = files[0].FileID
			}
			part := delivery.Parts(key, "s", "r", "answer", "done", input("initial").Render, files)[0]
			if err := p.Publish(ctx, part); err != nil {
				t.Fatal(err)
			}
			if fault == "duplicate" {
				p.Posts[0].FileIDs = p.Posts[0].FileIDs[:1]
			}
			if strings.Contains(fault, "repair") {
				mm.posts[len(mm.posts)-1].FileIDs = mm.posts[len(mm.posts)-1].FileIDs[:1]
				p.Posts[0].FileIDs = p.Posts[0].FileIDs[:1]
				if err := p.Publish(ctx, part); err != nil {
					t.Fatal(err)
				}
				if len(p.Attempts) != 2 || len(p.Posts) != 2 {
					t.Fatal("missing separate repair")
				}
				if fault == "unrecorded repair" {
					p.Attempts = p.Attempts[:1]
				}
				if fault == "unrelated repair" {
					var repaired delivery.Receipt
					if err := json.Unmarshal(p.Posts[1].Props[delivery.Property], &repaired); err != nil {
						t.Fatal(err)
					}
					repaired.MessageID = "unrelated"
					p.Posts[1].Props[delivery.Property], _ = json.Marshal(repaired)
				}
			}
			mm.fault = fault
			calls := 0
			client := &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"delivered":true}`))}, nil
			})}
			err := confirmOriginals(ctx, client, p, "s", "r", "answer", files)
			if fault == "repair" {
				if calls != 1 || err != nil {
					t.Fatal("verified repair lost", calls, err)
				}
			} else if err == nil || calls != 0 {
				t.Fatal("released unresolved originals", calls)
			}
		})
	}
}

func TestOriginalMetadataFailureDoesNotHoldNextAnswer(t *testing.T) {
	ctx := t.Context()
	e, _, source, _, key := fixture(t)
	mm := &originalTestMM{originalReceiptSource: originalReceiptSource{source}}
	e.MM = mm
	w := e.Config.Workflows[0]
	w.Draining = true
	env := input("initial")
	env.Source, env.Workflow, env.Channel, env.Root = key.Source, key.Workflow, key.Channel, key.Root
	env.LocalFiles, env.LocalFilesOriginal = true, true
	makeSession := func(id string) conversation.Session {
		return conversation.Session{ID: id, Messages: []conversation.Message{
			{RunID: id, Role: "user", Metadata: testMetadata(env)},
			{RunID: id, Role: "assistant", Kind: "answer", Text: id, ID: "reply", Position: 1},
		}, Runs: []conversation.Run{{ID: id, Status: "completed", AgentStatus: "completed", FinalMessageID: "reply"}}}
	}
	old := makeSession("old")
	files := []attachments.Artifact{{ArtifactID: strings.Repeat("a", 64), SHA256: attachments.Hash([]byte("one")), FileID: strings.Repeat("c", 26)}}
	p := &delivery.Publisher{MM: mm, Key: key, BotID: mm.bot}
	if err := p.Publish(ctx, delivery.Parts(key, "old", "old", "reply", "old", env.Render, files)[0]); err != nil {
		t.Fatal(err)
	}
	env.LocalFiles, env.LocalFilesOriginal, env.ConnectorInput = false, false, true
	snapshot := conversation.Snapshot{Sessions: []conversation.Session{old, makeSession("next")}}
	for _, fault := range []string{"temporary", "temporary on recheck"} {
		mm.fault, mm.lookups = fault, 0
		if err := e.reconcile(ctx, w, key, mattermost.Channel{ID: key.Channel, Type: "O"}, true, snapshot); err != nil {
			t.Fatal(err)
		}
		if mm.calls != 2 || mm.uploads != 0 || !e.outputQueue["old"] || mm.posts[len(mm.posts)-1].Message != "next" {
			t.Fatal("old lookup blocked or repeated output", mm.calls, mm.uploads)
		}
	}
}

func TestOriginalOutputRetry(t *testing.T) {
	for _, fault := range []string{"busy", "unavailable", "second read", "short read", "gate unavailable", "duplicate", "lost upload"} {
		t.Run(fault, func(t *testing.T) {
			e, _, source, _, key := fixture(t)
			mm := &originalTestMM{originalReceiptSource: originalReceiptSource{source}, fault: fault}
			e.MM = mm
			p := &delivery.Publisher{MM: mm, BotID: mm.bot, Key: key, BeforeCreate: func(context.Context) error {
				if mm.fault == "gate unavailable" {
					return errors.New("temporary access check failure")
				}
				return nil
			}}
			files := []attachments.Artifact{
				{ArtifactID: strings.Repeat("a", 64), Name: "one.txt", SHA256: attachments.Hash([]byte("one")), Size: 3},
				{ArtifactID: strings.Repeat("b", 64), Name: "two.txt", SHA256: attachments.Hash([]byte("two")), Size: 3},
			}
			raw, _ := json.Marshal(localManifest{Schema: 1, SessionID: "s", RunID: "r", Stage: "sealed", Files: files})
			client := &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
				status, data := 200, raw
				switch req.URL.Path {
				case "/manifest":
					if mm.fault == "busy" {
						status = 429
					}
					if mm.fault == "unavailable" {
						return nil, errors.New("temporary manifest read error")
					}
				case "/read":
					var v struct {
						ID string `json:"artifact_id"`
					}
					if err := json.NewDecoder(req.Body).Decode(&v); err != nil {
						t.Fatal(err)
					}
					data = []byte("one")
					if v.ID == files[1].ArtifactID {
						if mm.fault == "second read" {
							return nil, errors.New("temporary read error")
						}
						data = []byte("two")
						if mm.fault == "short read" {
							data = data[:1]
						}
					}
				default:
					t.Fatal("unexpected receipt")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(data))}, nil
			})}
			env := input("initial")
			env.Channel = key.Channel
			env.Request.Limits = config.Files{MaxOutputFiles: 2, MaxOutputBytes: 100}
			run := conversation.Run{ID: "r", Status: "completed", Hooks: []conversation.Hook{{Name: "after_run", Status: "completed", Completeness: "complete"}}}
			project := func() (attachments.Output, error) {
				return e.projectLocalOutput(t.Context(), p, conversation.Session{ID: "s"}, run, env, client, true)
			}
			out, err := project()
			if fault == "duplicate" || fault == "lost upload" {
				if err == nil {
					t.Fatal("ambiguous upload accepted")
				}
				prior := mm.uploads
				mm.fault = ""
				if _, err = project(); !errors.Is(err, delivery.ErrUnconfirmed) || mm.uploads != prior || mm.calls != 0 {
					t.Fatal("unconfirmed upload retried", err, prior, mm.uploads)
				}
				return
			}
			if !errors.Is(err, delivery.ErrUnconfirmed) || len(out.Files) != 0 || mm.calls != 0 || mm.uploads != 0 {
				t.Fatal("temporary read started a delivery", err, mm.calls, mm.uploads)
			}
			mm.fault = ""
			out, err = project()
			if err != nil || len(out.Files) != 2 || mm.uploads != 2 {
				t.Fatal("retry lost files", err, mm.uploads)
			}
		})
	}
}

func TestOriginalReceiptRechecksMissingPost(t *testing.T) {
	_, _, source, _, key := fixture(t)
	mm := originalReceiptSource{source}
	p := &delivery.Publisher{MM: mm, BotID: mm.bot, Key: key}
	files := []attachments.Artifact{{ArtifactID: strings.Repeat("a", 64), SHA256: attachments.Hash([]byte("one")), FileID: strings.Repeat("c", 26)}}
	if err := p.Publish(t.Context(), delivery.Parts(key, "s", "r", "answer", "done", input("initial").Render, files)[0]); err != nil {
		t.Fatal(err)
	}
	// No Core journal, and the post was omitted from the first thread read.
	p.Posts = nil
	got, err := p.ConfirmedLocalFiles(t.Context(), "s", "r", "answer")
	if err != nil || len(got) != 1 || got[0] != files[0] || mm.calls != 1 {
		t.Fatal("missed original receipt", err)
	}
}

func TestCancelledBeforeLocalExport(t *testing.T) {
	for _, c := range []struct {
		name, state, agent, final, after string
		cancelled, empty                 bool
	}{
		{"cancel before agent", "cancelled", "", "", "skipped", true, true},
		{"failed export", "cancelled", "", "", "failed", true, false},
		{"agent ran", "cancelled", "completed", "", "skipped", true, false},
		{"answer present", "cancelled", "", "answer", "skipped", true, false},
		{"not cancelled", "completed", "", "", "skipped", false, false},
		{"missing cancellation", "cancelled", "", "", "skipped", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			mm := &localUploadMM{}
			e := &Engine{MM: mm}
			p := &delivery.Publisher{MM: mm, BeforeCreate: func(context.Context) error { return nil }}
			r := conversation.Run{ID: "run", Status: c.state, CancelRequested: c.cancelled, AgentStatus: c.agent, FinalMessageID: c.final,
				Hooks: []conversation.Hook{{Name: "after_run", Status: c.after}}}
			got, err := e.projectLocalOutput(t.Context(), p, conversation.Session{ID: "session"}, r, conversation.Envelope{}, nil, true)
			if (err == nil) != c.empty || len(got.Files) != 0 || mm.uploads != 0 {
				t.Fatalf("unexpected local output: err=%v files=%d uploads=%d", err, len(got.Files), mm.uploads)
			}
		})
	}
}
