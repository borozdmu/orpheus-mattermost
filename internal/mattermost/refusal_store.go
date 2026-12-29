package mattermost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
)

// A preference belongs to the authenticated bot. Use a separate category
// per thread and an idempotent name per batch. Neither contains a raw ID.
func receiptKey(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:16])
}

func refusalCategory(thread string) string { return "deny_" + receiptKey(thread)[:27] }

func RefusalID(versions []string) string {
	value, _ := json.Marshal(versions)
	return receiptKey(string(value))
}

func (c *Client) AccessRefusals(ctx context.Context, bot, thread string) (map[string]bool, error) {
	category := refusalCategory(thread)
	var prefs []modelPreference
	err := c.json(ctx, http.MethodGet, "/users/"+bot+"/preferences/"+category, nil, &prefs)
	if Status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if prefs == nil {
		return nil, errors.New("missing refusal preferences")
	}
	result := map[string]bool{}
	for _, p := range prefs {
		var versions []string
		if p.UserID != bot || p.Category != category || json.Unmarshal([]byte(p.Value), &versions) != nil || len(versions) == 0 || p.Name != RefusalID(versions) {
			return nil, errors.New("invalid refusal receipt")
		}
		for _, hash := range versions {
			if b, err := hex.DecodeString(hash); err != nil || len(b) != sha256.Size {
				return nil, errors.New("invalid refusal digest")
			}
			result[hash] = true
		}
	}
	return result, nil
}

func (c *Client) SaveAccessRefusal(ctx context.Context, bot, thread string, versions []string) error {
	value, _ := json.Marshal(versions)
	pref := modelPreference{UserID: bot, Category: refusalCategory(thread), Name: RefusalID(versions), Value: string(value)}
	return c.json(ctx, http.MethodPut, "/users/"+bot+"/preferences", []modelPreference{pref}, nil)
}
