package service

import (
	"encoding/json"
	"strings"
	"testing"
)

// Use the same two fictional references as #86. Only test binaries have this hook.
func fixtureOrigins(t *testing.T) {
	old := reviewedOrigins
	t.Cleanup(func() { reviewedOrigins = old })
	q := startup86Fixture().req
	q.Nonce = strings.Repeat("a", 64)
	rows, ok := aliases(q)
	pair, _ := json.Marshal(rows)
	if !ok || sum(pair) != testPin() {
		t.Fatal("unbound fixture")
	}
	for i, row := range rows {
		raw, _ := json.Marshal(row)
		reviewedOrigins[i] = sum(raw)
	}
}
