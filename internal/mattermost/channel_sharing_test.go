package mattermost

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestChannelSharingOnBothEndpoints(t *testing.T) {
	for _, tc := range []struct {
		body    string
		want    ChannelSharing
		invalid bool
	}{
		{`{"shared":null}`, LocalChannel, false},
		{`{"shared":false}`, LocalChannel, false},
		{`{"shared":true}`, SharedChannel, false},
		{`{}`, "", false},
		{`{"shared":"false"}`, "", true},
		{`{"shared":0}`, "", true},
		{`{"shared":true,"shared":null}`, "", true},
		{`{"shared":null,"shared":false}`, "", true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("unexpected write")
				}
				switch r.URL.Path {
				case "/api/v4/channels/test":
					_, _ = fmt.Fprint(w, tc.body)
				case "/api/v4/users/me/channels":
					_, _ = fmt.Fprintf(w, "[%s]", tc.body)
				default:
					t.Error(r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			c := New(server.URL, "test", time.Second)
			ch, err := c.Channel(t.Context(), "test")
			if (err != nil) != tc.invalid || err == nil && ch.Shared != tc.want {
				t.Fatal(ch.Shared, err)
			}
			list, err := c.Channels(t.Context())
			if (err != nil) != tc.invalid || err == nil && (len(list) != 1 || list[0].Shared != tc.want) {
				t.Fatal(list, err)
			}
		})
	}
}
