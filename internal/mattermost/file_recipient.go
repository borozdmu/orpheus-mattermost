package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
)

var recipientRoleName = regexp.MustCompile("^[a-z0-9_]{1,64}$")
var errRecipient = errors.New("recipient file permission unconfirmed")

// RecipientCanReadFile proves a positive read_channel_content role for a human
// on the exact native file. Requests use the connector's own identity.
func (c *Client) RecipientCanReadFile(ctx context.Context, team, channel, root, post, file, user, sender string) error {
	for _, v := range []string{team, channel, root, post, file, user, sender} {
		if !config.ValidID(v) {
			return errRecipient
		}
	}
	if user == sender {
		return errRecipient
	}
	// These API fields are present on 10.10.1. Missing active-state indicators
	// must not look like a positive decision.
	var u struct {
		ID      string `json:"id"`
		Deleted *int64 `json:"delete_at"`
		Bot     bool   `json:"is_bot"`
	}
	var ch struct {
		ID      string          `json:"id"`
		Team    string          `json:"team_id"`
		Kind    string          `json:"type"`
		Deleted *int64          `json:"delete_at"`
		Shared  json.RawMessage `json:"shared"`
		Scheme  json.RawMessage `json:"scheme_id"`
	}
	var t struct {
		Scheme  json.RawMessage `json:"scheme_id"`
		ID      string          `json:"id"`
		Deleted *int64          `json:"delete_at"`
	}
	var tm struct {
		Team    string `json:"team_id"`
		User    string `json:"user_id"`
		Deleted *int64 `json:"delete_at"`
	}
	var f struct {
		ID      string `json:"id"`
		Post    string `json:"post_id"`
		Channel string `json:"channel_id"`
		Creator string `json:"user_id"`
		Deleted *int64 `json:"delete_at"`
	}
	var cm struct {
		User      string  `json:"user_id"`
		Channel   string  `json:"channel_id"`
		Roles     *string `json:"roles"`
		Explicit  *string `json:"explicit_roles"`
		UserRole  *bool   `json:"scheme_user"`
		AdminRole *bool   `json:"scheme_admin"`
		GuestRole *bool   `json:"scheme_guest"`
	}
	if err := c.json(ctx, "GET", "/users/"+user, nil, &u); err != nil {
		return err
	}
	if u.ID != user || u.Bot || u.Deleted == nil || *u.Deleted != 0 {
		return errRecipient
	}
	if err := c.json(ctx, "GET", "/teams/"+team, nil, &t); err != nil {
		return err
	}
	if t.ID != team || t.Deleted == nil || *t.Deleted != 0 {
		return errRecipient
	}
	if err := c.json(ctx, "GET", "/teams/"+team+"/members/"+user, nil, &tm); err != nil {
		return err
	}
	if tm.Team != team || tm.User != user || tm.Deleted == nil || *tm.Deleted != 0 {
		return errRecipient
	}
	if err := c.json(ctx, "GET", "/channels/"+channel, nil, &ch); err != nil {
		return err
	}
	if ch.ID != channel || ch.Team != team || ch.Kind != "P" || ch.Deleted == nil || *ch.Deleted != 0 || (string(ch.Shared) != "false" && string(ch.Shared) != "null") {
		return errRecipient
	}
	p, err := c.Post(ctx, post)
	if err != nil {
		return err
	}
	if p.ID != post || p.RootID != root || p.ChannelID != channel || p.UserID != sender || p.CreateAt <= 0 || p.DeleteAt != 0 || p.EditAt != 0 || p.Type != "" || !slices.Equal(p.FileIDs, []string{file}) {
		return errRecipient
	}
	if err = c.json(ctx, "GET", "/files/"+file+"/info", nil, &f); err != nil {
		return err
	}
	if f.ID != file || f.Post != post || f.Channel != channel || f.Creator != sender || f.Deleted == nil || *f.Deleted != 0 {
		return errRecipient
	}
	if err = c.json(ctx, "GET", "/channels/"+channel+"/members/"+user, nil, &cm); err != nil {
		return err
	}
	if cm.User != user || cm.Channel != channel || cm.Roles == nil || cm.Explicit == nil || cm.UserRole == nil || cm.AdminRole == nil || cm.GuestRole == nil {
		return errRecipient
	}
	// Under default team and channel schemes both native membership paths
	// agree on built-in roles, including for legacy rows. An omitted field
	// does not confirm that the server uses the default scheme.
	noScheme := func(raw json.RawMessage) bool { return string(raw) == "null" || string(raw) == `""` }
	defaultSchemes := noScheme(ch.Scheme) && noScheme(t.Scheme)
	for name := range strings.FieldsSeq(*cm.Roles) {
		explicit := slices.Contains(strings.Fields(*cm.Explicit), name)
		ordinary := name == "channel_user" && *cm.UserRole && !*cm.AdminRole && !*cm.GuestRole
		standard := defaultSchemes && (name == "channel_user" && *cm.UserRole ||
			name == "channel_guest" && *cm.GuestRole || name == "channel_admin" && *cm.AdminRole)
		if !recipientRoleName.MatchString(name) || !explicit && !ordinary && !standard {
			continue
		}
		var role struct {
			ID          string   `json:"id"`
			Name        string   `json:"name"`
			Deleted     *int64   `json:"delete_at"`
			Permissions []string `json:"permissions"`
		}
		if err = c.json(ctx, "GET", "/roles/name/"+name, nil, &role); err != nil {
			return err
		}
		if config.ValidID(role.ID) && role.Name == name && role.Deleted != nil && *role.Deleted == 0 && slices.Contains(role.Permissions, "read_channel_content") {
			return nil
		}
	}
	return errRecipient
}
