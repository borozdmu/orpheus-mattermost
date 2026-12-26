package orpheus

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

// Decision sends exactly one signed list request or reply. Never give a
// decision an HTTP retry key: the server may already have consumed the reply.
func (c *Client) Decision(ctx context.Context, req agentcontract.DecisionRequest) ([]agentcontract.PendingDecision, error) {
	send := c.api.ListAssignmentRequestsWithBody
	if req.QuestionID != uuid.Nil {
		send = c.api.ReplyAssignmentRequestWithBody
	}
	if err := req.Sign(os.Getenv("ORPHEUS_AUDIENCE_SECRET")); err != nil {
		return nil, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	res, err := send(ctx, "application/json", bytes.NewReader(body)) //nolint:bodyclose // decode owns and closes the response body.
	if err != nil {
		return nil, err
	}
	status := res.StatusCode
	raw, err := decode[json.RawMessage](res, nil)
	if err != nil {
		return nil, err
	}
	var answer agentcontract.DecisionResponse
	invalid := errors.New("unconfirmed decision response")
	if status != http.StatusOK || jsonv2.Unmarshal(raw, &answer, jsonv2.RejectUnknownMembers(true)) != nil ||
		answer.RequestID != req.RequestID || answer.InvocationID != req.InvocationID ||
		answer.Requests == nil || req.QuestionID != uuid.Nil && len(answer.Requests) != 0 {
		return nil, invalid
	}
	seen := map[uuid.UUID]bool{}
	for _, item := range answer.Requests {
		if item.ID == uuid.Nil || seen[item.ID] || strings.TrimSpace(item.Action) == "" {
			return nil, invalid
		}
		seen[item.ID] = true
	}
	return answer.Requests, nil
}
