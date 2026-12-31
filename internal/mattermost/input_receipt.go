package mattermost

import (
	"context"
	"errors"
	"net/http"
)

// Same private bot preferences as refusal receipts, in a disjoint category.
// Content-addressed names never overwrite a conflicting observation. A
// conflict or a partial read must not be interpreted as an empty category.
func inputCategory(slot string) string { return "in1_" + receiptKey(slot)[:28] }

func (c *Client) InputReceipt(ctx context.Context, bot, slot string) (string, error) {
	category := inputCategory(slot)
	var prefs []modelPreference
	err := c.json(ctx, http.MethodGet, "/users/"+bot+"/preferences/"+category, nil, &prefs)
	if Status(err) == http.StatusNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if prefs != nil && len(prefs) == 0 {
		return "", nil
	}
	if len(prefs) != 1 || prefs[0].UserID != bot || prefs[0].Category != category || prefs[0].Value == "" || prefs[0].Name != receiptKey(prefs[0].Value) {
		return "", errors.New("invalid input receipt")
	}
	return prefs[0].Value, nil
}

func (c *Client) SaveInputReceipt(ctx context.Context, bot, slot, value string) error {
	row := modelPreference{UserID: bot, Category: inputCategory(slot), Name: receiptKey(value), Value: value}
	return c.json(ctx, http.MethodPut, "/users/"+bot+"/preferences", []modelPreference{row}, nil)
}
