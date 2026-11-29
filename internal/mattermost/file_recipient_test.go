package mattermost

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Match the v10.10.1 API representations for a reply with a single attachment.
// A positive case must establish the human's exact channel role with only the
// connector credential and metadata GETs.
func TestRecipientCanReadFileWithEffectiveChannelRole(t *testing.T) {
	team, channel := strings.Repeat("t", 26), strings.Repeat("c", 26)
	root, post, file := strings.Repeat("r", 26), strings.Repeat("p", 26), strings.Repeat("f", 26)
	user, bot, roleID := strings.Repeat("u", 26), strings.Repeat("b", 26), strings.Repeat("a", 26)
	for _, tc := range []struct {
		name, roles, explicit, granting string
		schemeUser, admin, guest        bool
		want                            bool
	}{
		{"default_admin", "channel_user channel_admin", "", "channel_admin", true, true, false, true},
		{"default_guest", "channel_guest", "", "channel_guest", false, false, true, true},
		{"custom_scheme_admin", "channel_user channel_admin", "", "channel_admin", true, true, false, false},
		{"shared_channel", "channel_user", "", "channel_user", true, false, false, false},
		{"ordinary", "channel_user", "", "channel_user", true, false, false, true},
		{"explicit", "customer_reports", "customer_reports", "customer_reports", false, false, false, true},
		{"explicit_after_unrelated", "unrelated customer_reports", "unrelated customer_reports", "customer_reports", false, false, false, true},
		{"explicit_admin", "channel_admin customer_reports", "customer_reports", "customer_reports", true, true, false, true},
		{"explicit_guest", "channel_guest customer_reports", "customer_reports", "customer_reports", false, false, true, true},
		{"permission_removed", "channel_user", "", "", true, false, false, false},
		{"not_effective", "channel_user", "customer_reports", "customer_reports", true, false, false, false},
		{"inherited_custom_role_unconfirmed", "customer_reports", "", "customer_reports", true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type doc = map[string]any
			objects := map[string]doc{
				"/users/" + user:                      {"id": user, "delete_at": 0, "is_bot": false},
				"/teams/" + team:                      {"id": team, "delete_at": 0},
				"/teams/" + team + "/members/" + user: {"team_id": team, "user_id": user, "delete_at": 0},
				"/channels/" + channel:                {"id": channel, "team_id": team, "type": "P", "shared": false, "delete_at": 0},
				"/posts/" + post:                      {"id": post, "root_id": root, "user_id": bot, "channel_id": channel, "create_at": 1234, "file_ids": []string{file}},
				"/files/" + file + "/info":            {"id": file, "post_id": post, "channel_id": channel, "user_id": bot, "delete_at": 0},
				"/channels/" + channel + "/members/" + user: {"user_id": user, "channel_id": channel, "roles": tc.roles, "explicit_roles": tc.explicit,
					"scheme_user": tc.schemeUser, "scheme_admin": tc.admin, "scheme_guest": tc.guest},
			}
			if strings.HasPrefix(tc.name, "default_") || tc.name == "custom_scheme_admin" {
				objects["/teams/"+team]["scheme_id"] = nil
				objects["/channels/"+channel]["scheme_id"] = nil
				objects["/channels/"+channel]["shared"] = nil
			}
			if tc.name == "custom_scheme_admin" {
				objects["/teams/"+team]["scheme_id"] = strings.Repeat("s", 26)
			}
			if tc.name == "shared_channel" {
				objects["/channels/"+channel]["shared"] = true
			}
			for name := range strings.FieldsSeq(tc.roles) {
				permissions := []string{"read_channel"}
				if name == tc.granting {
					permissions = append(permissions, "read_channel_content")
				}
				objects["/roles/name/"+name] = doc{"id": roleID, "name": name, "delete_at": 0, "permissions": permissions}
			}
			seen := map[string]bool{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path, ok := strings.CutPrefix(r.URL.Path, "/api/v4")
				value, found := objects[path]
				if !ok || !found || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer connector-test" {
					t.Errorf("unexpected metadata request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				seen[path] = true
				_ = json.NewEncoder(w).Encode(value)
			}))
			client := New(server.URL, "connector-test", time.Second)
			err := client.RecipientCanReadFile(t.Context(), team, channel, root, post, file, user, bot)
			server.Close()
			if (err == nil) != tc.want {
				t.Fatalf("permission outcome %v, want granted=%v", err, tc.want)
			}
			if tc.want {
				for path := range objects {
					if !strings.HasPrefix(path, "/roles/") && !seen[path] {
						t.Errorf("missing metadata verification %s", path)
					}
				}
				if !seen["/roles/name/"+tc.granting] {
					t.Error("permission granted without reading the effective role")
				}
			}
		})
	}
}
