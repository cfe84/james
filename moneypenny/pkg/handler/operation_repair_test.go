package handler

import (
	"context"
	"encoding/json"
	"testing"

	"james/moneypenny/pkg/agent"
	"james/moneypenny/pkg/envelope"
	"james/moneypenny/pkg/store"
)

func newOperationRepairHandler(t *testing.T) (*Handler, *store.Store, string) {
	t.Helper()
	s, err := store.New(t.TempDir() + "/operations.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	sessionID := "11111111-1111-4111-8111-111111111111"
	if err := s.CreateSession(&store.Session{SessionID: sessionID, Name: "repair", Agent: "agent", Status: store.StateWorking}); err != nil {
		t.Fatal(err)
	}
	h := New(s, agent.New(nil), "test", t.TempDir())
	t.Cleanup(h.Close)
	return h, s, sessionID
}

func TestQueuedCompletionPreservesResultReadinessPolicy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sources   []string
		markReady bool
		wantReady bool
		origins   []string
	}{
		{"quiet schedules", []string{"scheduled", "scheduled"}, false, false, nil},
		{"scheduled and user group", []string{"scheduled", ""}, false, true, nil},
		{"opt-in schedule", []string{"scheduled"}, true, true, nil},
		{"callback", []string{"callback"}, false, false, nil},
		{"agent message", []string{""}, false, false, []string{"agent"}},
		{"agent and user group", []string{"", ""}, false, true, []string{"agent", ""}},
		{"callback and user group", []string{"callback", ""}, false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, s, sessionID := newOperationRepairHandler(t)
			for i, source := range tc.sources {
				origin := ""
				if tc.origins != nil {
					origin = tc.origins[i]
				}
				if err := s.QueuePromptChannelFromOperation(sessionID, "check", "", "", "", source, origin, "", 0, tc.markReady, ""); err != nil {
					t.Fatal(err)
				}
			}
			h.runAgentFunc = func(context.Context, agent.RunParams) (*agent.Result, error) {
				return &agent.Result{Text: "Checked."}, nil
			}
			h.continueQueuedPrompts(sessionID)
			h.runsWG.Wait()
			session, err := s.GetSession(sessionID)
			if err != nil || session.Status != store.StateIdle || (session.ResultRevision > 0) != tc.wantReady {
				t.Fatalf("queued completion readiness: %+v, %v", session, err)
			}
		})
	}
}

func TestContinueAgentMessagesDoNotPublishUnreadResults(t *testing.T) {
	for _, tc := range []struct {
		name, source, origin, result string
		wantReady, wantAttention     bool
		priorResult                  bool
	}{
		{"human", "", "", "Done.", true, false, false},
		{"agent", "", "sender", "Done.", false, false, false},
		{"callback", "callback", "", "Done.", false, false, false},
		{"agent with unread result", "", "sender", "Done.", false, false, true},
		{"agent needs action", "", "sender", "<NOTIFY_USER>Please approve the change.</NOTIFY_USER>", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, s, sessionID := newOperationRepairHandler(t)
			if err := s.UpdateSessionStatus(sessionID, store.StateIdle); err != nil {
				t.Fatal(err)
			}
			if tc.priorResult {
				if err := s.AddConversationTurn(sessionID, "assistant", "Previous human result."); err != nil {
					t.Fatal(err)
				}
				if err := s.MarkSessionResult(sessionID); err != nil {
					t.Fatal(err)
				}
			}
			before, err := s.GetSession(sessionID)
			if err != nil {
				t.Fatal(err)
			}
			h.runAgentFunc = func(_ context.Context, params agent.RunParams) (*agent.Result, error) {
				if params.SuppressResultReady == tc.wantReady {
					t.Errorf("incorrect completion policy: %+v", params)
				}
				return &agent.Result{Text: tc.result}, nil
			}
			data, err := json.Marshal(envelope.ContinueSessionData{
				SessionID: sessionID, Prompt: "Check.", Source: tc.source, SourceSessionID: tc.origin,
			})
			if err != nil {
				t.Fatal(err)
			}
			response := h.Handle(context.Background(), &envelope.Command{Method: "continue_session", Data: data})
			if response.Status != envelope.StatusSuccess {
				t.Fatalf("continue failed: %+v", response)
			}
			h.runsWG.Wait()
			session, err := s.GetSession(sessionID)
			if err != nil || session.Status != store.StateIdle ||
				(session.ResultRevision > before.ResultRevision) != tc.wantReady ||
				session.ResultRevision < before.ResultRevision || session.Attention.Active() != tc.wantAttention {
				t.Fatalf("unexpected completion state: %+v, %v", session, err)
			}
		})
	}
}

func operationCommand(t *testing.T, method, sessionID, prompt, operationID string) *envelope.Command {
	t.Helper()
	data, err := json.Marshal(envelope.ContinueSessionData{
		SessionID: sessionID, Prompt: prompt, OperationID: operationID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &envelope.Command{Method: method, RequestID: method + "-request", Data: data}
}

func responseMap(t *testing.T, response *envelope.Response) map[string]interface{} {
	t.Helper()
	raw, err := json.Marshal(response.Data)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]interface{}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestContinueReplayRepairReturnsReloadedQueuedMetadata(t *testing.T) {
	h, s, sessionID := newOperationRepairHandler(t)
	cmd := operationCommand(t, "continue_session", sessionID, "queued prompt", "repair-continue")
	if response := h.reserveOperation(sessionID, "repair-continue", envelope.ContinueSessionData{
		SessionID: sessionID, Prompt: "queued prompt", OperationID: "repair-continue",
	}, false, "reserve"); response != nil {
		t.Fatalf("reserve returned response: %#v", response)
	}
	if err := s.QueuePromptChannelFromOperation(sessionID, "queued prompt", "", "", "", "", "", "", 0, false, "repair-continue"); err != nil {
		t.Fatal(err)
	}
	response := h.Handle(context.Background(), cmd)
	if response.Status != envelope.StatusSuccess {
		t.Fatalf("status = %s, want success", response.Status)
	}
	result := responseMap(t, response)
	if result["status"] != store.OperationQueued || result["queued"] != true {
		t.Fatalf("replay metadata = %#v, want queued", result)
	}
	op, found, err := s.GetClientOperation(sessionID, "repair-continue")
	if err != nil || !found {
		t.Fatalf("operation lookup: found=%v err=%v", found, err)
	}
	if op.Status != store.OperationQueued || len(op.Response) == 0 {
		t.Fatalf("persisted operation = %#v, want queued response", op)
	}
}

func TestManagePendingMessagesByID(t *testing.T) {
	h, s, sessionID := newOperationRepairHandler(t)
	ctx := context.Background()
	const other = "22222222-2222-4222-8222-222222222222"
	if err := s.CreateSession(&store.Session{SessionID: other, Name: "Other", Agent: "copilot", Path: "."}); err != nil {
		t.Fatal(err)
	}
	call := func(method string, data any, status string) any {
		t.Helper()
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		resp := h.Handle(ctx, &envelope.Command{Method: method, Data: raw})
		if resp.Status != status {
			t.Fatalf("%s: got %+v, want %s", method, resp, status)
		}
		return resp.Data
	}
	for _, id := range []string{"first", "second"} {
		call("queue_prompt", envelope.ContinueSessionData{SessionID: sessionID, Prompt: "same text", OperationID: id, Model: "custom"}, envelope.StatusSuccess)
	}
	if err := s.QueuePrompt(sessionID, "internal callback", "", "", "", "callback"); err != nil {
		t.Fatal(err)
	}
	queue := func() []envelope.QueuedMessage {
		return call("get_session_activity", envelope.SessionActivityData{SessionID: sessionID, Queue: true},
			envelope.StatusSuccess).(envelope.SessionActivityResponse).Queue.Items
	}
	items := queue()
	if len(items) != 2 || items[0].ID == items[1].ID || items[0].Prompt != "same text" || items[1].Prompt != "same text" {
		t.Fatalf("unexpected queue: %+v", items)
	}
	call("edit_queued_prompt", envelope.QueuedMessageMutation{SessionID: sessionID, ID: items[1].ID, Prompt: "edited text"}, envelope.StatusSuccess)
	call("cancel_queued_prompt", envelope.QueuedMessageMutation{SessionID: other, ID: items[0].ID}, envelope.StatusError)
	call("cancel_queued_prompt", envelope.QueuedMessageMutation{SessionID: sessionID, ID: items[0].ID}, envelope.StatusSuccess)
	for _, method := range []string{"continue_session", "queue_prompt"} {
		call(method, envelope.ContinueSessionData{SessionID: sessionID, Prompt: "same text", OperationID: "first", Model: "custom"}, envelope.StatusError)
	}
	if got := queue(); len(got) != 1 || got[0].ID != items[1].ID || got[0].Prompt != "edited text" {
		t.Fatalf("queue after mutations: %+v", got)
	}
	group, err := s.DrainQueueGroup(sessionID)
	if err != nil || len(group) != 1 || group[0].Prompt != "edited text" || group[0].Model != "custom" || group[0].OperationID != "second" {
		t.Fatalf("drained edited message: %+v, %v", group, err)
	}
	call("edit_queued_prompt", envelope.QueuedMessageMutation{SessionID: sessionID, ID: items[1].ID, Prompt: "too late"}, envelope.StatusError)
	if got := queue(); len(got) != 0 {
		t.Fatalf("operator queue after claim: %+v", got)
	}
	group, err = s.DrainQueueGroup(sessionID)
	if err != nil || len(group) != 1 || group[0].Source != "callback" {
		t.Fatalf("internal queue was changed: %+v, %v", group, err)
	}
}

func TestQueuePromptRepairsFailedOperationWithoutDuplicateRow(t *testing.T) {
	h, s, sessionID := newOperationRepairHandler(t)
	data := envelope.ContinueSessionData{SessionID: sessionID, Prompt: "retry me", OperationID: "repair-queue"}
	if response := h.reserveOperation(sessionID, data.OperationID, data, true, "reserve"); response != nil {
		t.Fatalf("reserve returned response: %#v", response)
	}
	if updated, err := s.UpdateClientOperationStatus(sessionID, data.OperationID, store.OperationAccepted, store.OperationFailed, map[string]interface{}{
		"status": store.OperationFailed, "operation_id": data.OperationID,
	}); err != nil || !updated {
		t.Fatalf("mark failed: updated=%v err=%v", updated, err)
	}
	response := h.Handle(context.Background(), operationCommand(t, "queue_prompt", sessionID, data.Prompt, data.OperationID))
	if response.Status != envelope.StatusSuccess {
		t.Fatalf("status = %s, want success", response.Status)
	}
	result := responseMap(t, response)
	if result["status"] != store.OperationQueued || result["queued"] != true {
		t.Fatalf("queue metadata = %#v, want queued", result)
	}
	response = h.Handle(context.Background(), operationCommand(t, "queue_prompt", sessionID, data.Prompt, data.OperationID))
	if response.Status != envelope.StatusSuccess {
		t.Fatalf("retry status = %s, want success", response.Status)
	}
	group, err := s.DrainQueueGroup(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(group) != 1 || group[0].OperationID != data.OperationID {
		t.Fatalf("drained group = %#v, want one operation row", group)
	}
	group, err = s.DrainQueueGroup(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(group) != 0 {
		t.Fatalf("duplicate queue rows remained: %#v", group)
	}
}
