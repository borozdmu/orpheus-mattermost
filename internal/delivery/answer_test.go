package delivery

import (
	"encoding/json"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

func TestFirstAnswerIgnoresProgress(t *testing.T) {
	key := conversation.Key{Source: "chat", Workflow: "assistant", Channel: "channel", Root: "root"}
	post := func(id, messageID, kind string, at int64) mattermost.Post {
		t.Helper()
		raw, err := json.Marshal(Receipt{Schema: 1, Source: key.Source, Workflow: key.Workflow, SessionID: "session", RunID: "run", MessageID: messageID})
		if err != nil {
			t.Fatal(err)
		}
		return mattermost.Post{ID: id, UserID: "bot", ChannelID: key.Channel, RootID: key.Root, CreateAt: at, Message: kind, Props: map[string]json.RawMessage{Property: raw}}
	}
	publisher := &Publisher{Key: key, BotID: "bot", Posts: []mattermost.Post{post("p", "progress", "progress", 1000), post("a", "answer", "answer", 2000)}}
	snapshot := conversation.Snapshot{Sessions: []conversation.Session{{
		ID: "session",
		Messages: []conversation.Message{
			{ID: "progress", RunID: "run", Role: "assistant", Kind: "progress", Position: 0},
			{ID: "answer", RunID: "run", Role: "assistant", Kind: "answer", Position: 1},
		},
	}}}
	at, err := publisher.FirstAnswerAt(t.Context(), snapshot)
	if err != nil || at.UnixMilli() != 2000 {
		t.Fatal(at, err)
	}
}
