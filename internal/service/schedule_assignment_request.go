package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"net/http"
	"os"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

// The Space registrar freezes the approved launch, but only the receiving
// connector can bind the final session body to its own assignment.
func scheduleFingerprint(raw []byte) string { d := sha256.Sum256(raw); return hex.EncodeToString(d[:]) }

func scheduleBindingID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id.String() == value && id.Version() == 4 && id.Variant() == uuid.RFC4122
}

func (p registeredOccurrence) validLaunch() bool {
	pin := p.CoreLaunch
	if pin == nil || pin.Profile == "" || pin.Template == "" || pin.Model != nil && *pin.Model == "" {
		return false
	}
	operator := pin.Operator
	_, contextOK := addressKey(pin.ContextSHA)
	_, metadataOK := addressKey(pin.MetadataSHA)
	return contextOK && metadataOK && operator.PolicyAgent == p.Agent && agentcontract.ValidPolicyAgent(p.Agent) &&
		occurrenceID.MatchString(operator.KeyID) && operator.InstanceID != operator.GenerationID &&
		scheduleBindingID(operator.InstanceID) && scheduleBindingID(operator.GenerationID) &&
		scheduleBindingID(operator.OperatorBindingID) && scheduleBindingID(operator.DeploymentID)
}

// Box retains the assignment digest, not its receipt. Bind the existing
// launch revision to the same issuer key so a replacement issuer cannot
// confirm that digest after a restart. No key or receipt leaves this path.
func (p registeredOccurrence) launchSuffix() string {
	raw, _ := json.Marshal([]any{p.DispatchKey, p.Slot.UTC(), p.CoreLaunch})
	tag := scheduleMAC([]byte(os.Getenv("ORPHEUS_AUDIENCE_SECRET")), "orpheus.mattermost.schedule.launch.v1\x00", raw)
	return ":launch:" + tag + ":thread:" + p.RootID
}

func (p registeredOccurrence) coreSession(ctx context.Context, e *Engine, raw []byte) bool {
	if !p.participants() || !p.current(time.Now()) || !p.validLaunch() || !jsontext.Value(raw).IsValid() {
		return false
	}
	var candidate api.CreateSession
	if json.Unmarshal(raw, &candidate) != nil || candidate.AccessContext == nil || candidate.AccessContext.Assignment == nil ||
		len(candidate.Messages) != 1 || candidate.Messages[0].Metadata == nil || candidate.Env == nil {
		return false
	}
	a, err := agentcontract.DecodeScheduleAssignment(*candidate.AccessContext.Assignment)
	if err != nil || !p.matches(a, time.Now()) || a.Verify(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), time.Now()) != nil ||
		e.confirmForThread(ctx, a, &p) != nil {
		return false
	}
	pin := p.CoreLaunch
	operator := pin.Operator
	operator.InvocationID = a.InvocationID.String()
	operator.WorkspaceID = p.WorkspaceID.String()
	operator.AssignmentDigest = a.Confirmation.Digest
	operator.Schema = "schedule-agent-binding.v2"
	const field = "ORPHEUS_SPACE_CONTEXT"
	contextText := (*candidate.Env)[field]
	var metadata map[string]jsontext.Value
	if jsonv2.Unmarshal(*candidate.Messages[0].Metadata, &metadata) != nil {
		return false
	}
	if !p.validContext(contextText, metadata) {
		return false
	}
	access := map[string]any{"subject": api.AccessSubject{Namespace: a.Author.Namespace, ID: a.Author.ID}, "context_observed_at": a.Confirmation.ObservedAt, "invocation_id": a.InvocationID, "scope_context": a.ProviderContext, "allowed_input_subjects": []api.AccessSubject{}, "assignment": a}
	expected, err := json.Marshal(map[string]any{
		"namespace": "schedule", "external_key": a.Delivery.Thread, "allow_multiple_runs": false,
		"messages": []any{map[string]any{"text": a.Text, "metadata": metadata, "external_key": p.DispatchKey}},
		"env":      map[string]string{field: contextText}, "configuration": map[string]any{
			"agent":   api.AgentInput{Profile: pin.Profile, Model: pin.Model},
			"sandbox": map[string]any{"template": pin.Template, "services": []string{"kord"}},
		},
		"access_context": access, "schedule_agent_binding": operator,
	})
	if err != nil {
		return false
	}
	decode := func(b []byte, v *any) error {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		return dec.Decode(v)
	}
	var want, got any
	return decode(expected, &want) == nil && decode(raw, &got) == nil && reflect.DeepEqual(want, got)
}

// A digest alone does not establish that the registered payload belongs to
// this occurrence, generation, owner and workspace.
func (p registeredOccurrence) validContext(text string, metadata map[string]jsontext.Value) bool {
	var ref struct {
		Version    string    `json:"version"`
		Schedule   string    `json:"schedule_id"`
		Occurrence string    `json:"occurrence_id"`
		Owner      string    `json:"owner_email"`
		Slot       time.Time `json:"scheduled_at"`
		Workspace  string    `json:"workspace"`
		Generation string    `json:"agent"`
		Binding    string    `json:"binding_id"`
		Revision   string    `json:"schedule_revision"`
	}
	pin := p.CoreLaunch
	if pin == nil || scheduleFingerprint([]byte(text)) != pin.ContextSHA || jsonv2.Unmarshal([]byte(text), &ref, jsonv2.RejectUnknownMembers(true)) != nil ||
		ref.Version != "private-v1" || ref.Schedule != p.Schedule.String() || ref.Occurrence != p.Occurrence.String() || !ref.Slot.Equal(p.Slot) ||
		ref.Workspace != p.WorkspaceID.String() || ref.Generation != pin.Operator.GenerationID || ref.Owner != "provider:"+ref.Workspace+":"+p.Principal || ref.Revision == "" {
		return false
	}
	if !scheduleBindingID(ref.Binding) {
		return false
	}
	var meta struct {
		Source      string    `json:"source"`
		Schedule    string    `json:"schedule_id"`
		Occurrence  string    `json:"occurrence_id"`
		Slot        time.Time `json:"scheduled_at"`
		Timezone    string    `json:"timezone"`
		LastSuccess *struct {
			Slot     time.Time  `json:"scheduled_at"`
			Started  *time.Time `json:"execution_started_at"`
			Finished time.Time  `json:"finished_at"`
		} `json:"last_successful_run"`
	}
	raw, err := jsonv2.Marshal(metadata, jsonv2.Deterministic(true))
	return err == nil && scheduleFingerprint(raw) == pin.MetadataSHA && jsonv2.Unmarshal(raw, &meta, jsonv2.RejectUnknownMembers(true)) == nil &&
		meta.Source == "orpheus_space" && meta.Schedule == ref.Schedule && meta.Occurrence == ref.Occurrence && meta.Slot.Equal(p.Slot) && meta.Timezone != ""
}

func (v occurrenceRegistry) proof(r *http.Request, lookup func(string) *Engine) (map[string]string, error) {
	if r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Content-Type")) != 1 || len(r.Header.Values("Idempotency-Key")) != 0 {
		return nil, errScheduleUnconfirmed
	}
	p, err := v.lookup(r, true)
	if err != nil || !p.participants() || !p.current(time.Now()) {
		return nil, errScheduleUnconfirmed
	}
	e := lookup(p.Source)
	raw, ok := bounded(r.Body, r.ContentLength)
	if e == nil || !ok || int64(len(raw)) != r.ContentLength || !p.coreSession(r.Context(), e, raw) {
		return nil, errScheduleUnconfirmed
	}
	if !p.stillPublished(v.path) || !v.callerCurrent() || r.Context().Err() != nil {
		return nil, errScheduleUnconfirmed
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/api/v1/sessions", bytes.NewReader(raw))
	if err != nil {
		return nil, errScheduleUnconfirmed
	}
	req.Header.Set("Idempotency-Key", p.DispatchKey.String())
	if agentcontract.SignAssignmentRequest(req, os.Getenv("ORPHEUS_AUDIENCE_SECRET")) != nil {
		return nil, errScheduleUnconfirmed
	}
	return map[string]string{"signature": req.Header.Get(agentcontract.AssignmentRequestHeader), "dispatch_key": p.DispatchKey.String(), "body_sha256": scheduleFingerprint(raw)}, nil
}
