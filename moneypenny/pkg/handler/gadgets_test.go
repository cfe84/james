package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"james/moneypenny/pkg/agent"
	"james/moneypenny/pkg/envelope"
	"james/moneypenny/pkg/memory"
	"james/moneypenny/pkg/store"
)

const gadgetSession = "00000000-0000-0000-0000-000000000071"
const gadgetOtherSession = "00000000-0000-0000-0000-000000000072"

func gadgetTestHandler(t *testing.T) (*Handler, agent.RunParams) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "operational.db"))
	if err != nil {
		t.Fatal(err)
	}
	h := New(st, agent.New(log.New(io.Discard, "", 0)), "test", dir)
	t.Cleanup(func() { _ = h.CloseGadgets(); _ = st.Close() })
	for _, id := range []string{gadgetSession, gadgetOtherSession} {
		if err := st.CreateSession(&store.Session{
			SessionID: id, Name: id, Agent: "copilot", Path: dir,
			Environment: `{"KEEP":"configured","JAMES_HEM_SOCKET":"operator-route","JAMES_GADGETS_TOKEN":"forged","JAMES_GADGETS_URL":"http://attacker"}`,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var params agent.RunParams
	if err := h.prepareRunInstructions(gadgetSession, &params); err != nil {
		t.Fatal(err)
	}
	return h, params
}

func gadgetCall(t *testing.T, params agent.RunParams, method string, data any) gadgetResponse {
	t.Helper()
	body, err := json.Marshal(map[string]any{"method": method, "data": data})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, params.Environment["JAMES_GADGETS_URL"], bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+params.Environment["JAMES_GADGETS_TOKEN"])
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var result gadgetResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

func setGadgetCaps(t *testing.T, h *Handler, caps envelope.GadgetCapabilities) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"session_id": gadgetSession,
		"gadget_capabilities": struct {
			envelope.GadgetCapabilities
			PeerConversations bool `json:"peer_conversations"`
		}{caps, caps.PeerConversations},
	})
	response := h.Handle(context.Background(), &envelope.Command{Method: "update_session", Data: payload})
	if response.Status != envelope.StatusSuccess {
		t.Fatalf("updating capabilities: %+v", response)
	}
}

func TestConversationGadgetOwnTranscriptAndPeerDenial(t *testing.T) {
	h, params := gadgetTestHandler(t)
	setGadgetCaps(t, h, envelope.GadgetCapabilities{MoneypennyLogs: true, Agents: true})
	if err := h.store.AddConversationTurn(gadgetSession, "user", "original conversation"); err != nil {
		t.Fatal(err)
	}
	own := gadgetCall(t, params, "conversation.search", map[string]string{"text": "original"})
	raw, err := json.Marshal(own.Data)
	var page envelope.ConversationPage
	if !own.Success || err != nil || json.Unmarshal(raw, &page) != nil ||
		page.SessionID != gadgetSession || len(page.Turns) != 1 || page.Turns[0].Content != "original conversation" {
		t.Fatalf("own transcript unavailable: %+v", own)
	}
	for _, method := range []string{"conversation.read", "conversation.search"} {
		requireGadgetError(t, gadgetCall(t, params, method, map[string]string{
			"session_id": gadgetOtherSession, "cursor": "previous-page",
		}), "permission_denied")
		requireGadgetError(t, gadgetCall(t, params, method, map[string]string{
			"caller": gadgetOtherSession,
		}), "invalid_request")
	}
}

func requireGadgetError(t *testing.T, response gadgetResponse, code string) {
	t.Helper()
	if response.Success || response.Error == nil || response.Error.Code != code {
		t.Fatalf("expected %s, got %+v", code, response)
	}
}

func TestGadgetCredentialsAndLiveRevocation(t *testing.T) {
	h, params := gadgetTestHandler(t)
	token := params.Environment["JAMES_GADGETS_TOKEN"]
	if len(token) != 64 || token == "forged" || strings.Contains(params.SystemPrompt, token) {
		t.Fatal("credential was not securely bound outside prompt/config")
	}
	if params.Environment["JAMES_HEM_SOCKET"] != "" || params.Environment["KEEP"] != "configured" {
		t.Fatal("runtime leaked operator route or lost custom environment")
	}
	persisted, _ := h.store.GetSession(gadgetSession)
	if strings.Contains(persisted.Environment, token) {
		t.Fatal("runtime credential was persisted")
	}
	if response := gadgetCall(t, params, "memory.set", map[string]string{"body": "my knowledge"}); !response.Success {
		t.Fatalf("default memory denied: %+v", response)
	}
	requireGadgetError(t, gadgetCall(t, params, "agents.list", map[string]any{}), "permission_denied")
	requireGadgetError(t, gadgetCall(t, params, "channels.list", map[string]any{}), "permission_denied")
	requireGadgetError(t, gadgetCall(t, params, "moneypenny.logs", map[string]any{}), "permission_denied")
	requireGadgetError(t, gadgetCall(t, params, "memory.get", map[string]string{"session_id": gadgetOtherSession}), "invalid_request")

	setGadgetCaps(t, h, envelope.GadgetCapabilities{})
	for _, method := range []string{"memory.get", "memory.query", "memory.claim-get", "memory.claim-set", "memory.claim-delete", "subagents.list", "schedule.list", "agents.message", "moneypenny.logs", "hem.command"} {
		requireGadgetError(t, gadgetCall(t, params, method, map[string]any{}), "permission_denied")
	}
	if response := gadgetCall(t, params, "notify", map[string]string{"text": "Please approve access."}); !response.Success {
		t.Fatalf("revoked capabilities blocked notification: %+v", response)
	}
	setGadgetCaps(t, h, envelope.GadgetCapabilities{Agents: true})
	requireGadgetError(t, gadgetCall(t, params, "hem.command", map[string]any{"args": []string{"list", "sessions"}}), "permission_denied")
	requireGadgetError(t, gadgetCall(t, params, "moneypenny.logs", map[string]any{}), "permission_denied")
	requireGadgetError(t, gadgetCall(t, params, "delete_session", map[string]string{"session_id": gadgetOtherSession}), "unknown_method")
	requireGadgetError(t, gadgetCall(t, params, "subagents.create", map[string]string{"prompt": "no"}), "permission_denied")
	requireGadgetError(t, gadgetCall(t, params, "schedule.list", map[string]any{}), "permission_denied")
	setGadgetCaps(t, h, envelope.DefaultGadgetCapabilities())
	if response := gadgetCall(t, params, "memory.get", map[string]any{}); !response.Success {
		t.Fatalf("regrant not reflected by existing credential: %+v", response)
	}
	h.revokeGadgetToken(gadgetSession)
	requireGadgetError(t, gadgetCall(t, params, "notify", map[string]string{"text": "stale"}), "unauthorized")
}

func TestGadgetHTTPValidationAndSessionBinding(t *testing.T) {
	h, params := gadgetTestHandler(t)
	other := agent.RunParams{}
	if err := h.prepareRunInstructions(gadgetOtherSession, &other); err != nil {
		t.Fatal(err)
	}
	if other.Environment["JAMES_GADGETS_TOKEN"] == params.Environment["JAMES_GADGETS_TOKEN"] {
		t.Fatal("sessions share credential")
	}
	gadgetCall(t, params, "memory.set", map[string]string{"path": "private", "body": "only first"})
	requireGadgetError(t, gadgetCall(t, other, "memory.get", map[string]string{"path": "private"}), "not_found")
	for _, tc := range []struct{ name, body, auth, origin, method string }{
		{"missing auth", `{}`, "", "", "POST"},
		{"forged auth", `{}`, "Bearer forged", "", "POST"},
		{"browser", `{}`, "Bearer " + params.Environment["JAMES_GADGETS_TOKEN"], "https://example.com", "POST"},
		{"bad verb", `{}`, "Bearer " + params.Environment["JAMES_GADGETS_TOKEN"], "", "GET"},
		{"malformed", `{`, "Bearer " + params.Environment["JAMES_GADGETS_TOKEN"], "", "POST"},
		{"multiple", `{"method":"notify","data":{"text":"one"}} {}`, "Bearer " + params.Environment["JAMES_GADGETS_TOKEN"], "", "POST"},
		{"oversized", `{"method":"notify","data":{"text":"` + strings.Repeat("x", 1<<20) + `"}}`, "Bearer " + params.Environment["JAMES_GADGETS_TOKEN"], "", "POST"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, params.Environment["JAMES_GADGETS_URL"], strings.NewReader(tc.body))
			req.Header.Set("Authorization", tc.auth)
			req.Header.Set("Origin", tc.origin)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var result gadgetResponse
			if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || result.Success || result.Error == nil || resp.StatusCode < 400 {
				t.Fatalf("request not rejected: %+v, %v", result, err)
			}
		})
	}
	if err := h.store.DeleteSession(gadgetSession); err != nil {
		t.Fatal(err)
	}
	requireGadgetError(t, gadgetCall(t, params, "notify", map[string]string{"text": "deleted"}), "unauthorized")
}

func TestGadgetMemoryAtomicAndOperatorSurfaces(t *testing.T) {
	h, params := gadgetTestHandler(t)
	root := h.memoryDir(gadgetSession)
	for _, count := range []int{4000, 4001} {
		resp := gadgetCall(t, params, "memory.set", map[string]string{"path": "unicode", "body": strings.Repeat("🕴", count)})
		if resp.Success != (count == 4000) {
			t.Fatalf("wrong Unicode limit at %d: %+v", count, resp)
		}
	}
	batch := map[string]any{"entries": []map[string]string{
		{"path": "", "body": "changed root"},
		{"path": "split/child", "body": strings.Repeat("x", 4001)},
	}}
	if resp := gadgetCall(t, params, "memory.batch", batch); resp.Success {
		t.Fatal("invalid batch succeeded")
	}
	node, _ := memory.Get(root, "")
	if node.Body != rootReadmeTemplate {
		t.Fatal("failed batch changed root")
	}
	batch["entries"] = []map[string]string{
		{"path": "", "body": "# Root\nRead split/child for knowledge."},
		{"path": "split/child", "body": "durable"},
	}
	if resp := gadgetCall(t, params, "memory.batch", batch); !resp.Success {
		t.Fatalf("valid split failed: %+v", resp)
	}
	body, _ := json.Marshal(envelope.ShowMemoryData{SessionID: gadgetSession, Path: "split/child"})
	response := h.Handle(context.Background(), &envelope.Command{Method: "show_memory", Data: body})
	shown := response.Data.(envelope.ShowMemoryResponse)
	if shown.Node == nil || shown.Node.Body != "durable" {
		t.Fatal("Hem/Qew viewer did not use gadget storage")
	}
	path := "split/child"
	update, _ := json.Marshal(envelope.UpdateMemoryData{SessionID: gadgetSession, Path: &path, Body: "operator edit"})
	if resp := h.Handle(context.Background(), &envelope.Command{Method: "update_memory", Data: update}); resp.Status != envelope.StatusSuccess {
		t.Fatalf("operator memory update failed: %+v", resp)
	}
	result := gadgetCall(t, params, "memory.get", map[string]string{"path": "split/child"})
	encoded, _ := json.Marshal(result.Data)
	if !strings.Contains(string(encoded), "operator edit") {
		t.Fatal("gadget did not see operator edit")
	}
	if n, _ := memory.Get(root, "split/child"); n.Revision != 2 {
		t.Fatalf("revision not incremented: %+v", n)
	}
	if _, err := os.Stat(filepath.Join(root, "split", "child", "README.md")); !os.IsNotExist(err) {
		t.Fatal("operation wrote retired memory files")
	}
	claim := memory.Claim{Path: "split/child", Title: "Operator edit observed", Body: "The topic note reflects the operator edit.", Kind: "observation", Status: "active", Confidence: "supported", Importance: "useful", Provenance: []memory.Provenance{{Method: "observed", Source: "Current topic note"}}, Links: []memory.Link{}}
	created := gadgetCall(t, params, "memory.claim-set", claim)
	if !created.Success {
		t.Fatalf("claim create failed: %+v", created)
	}
	raw, _ := json.Marshal(created.Data)
	var stored memory.Claim
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.ID == "" || stored.Revision != 1 {
		t.Fatalf("claim identity missing: %s", raw)
	}
	found := gadgetCall(t, params, "memory.query", map[string]any{"path": "split", "kind": "observation", "limit": 1})
	if !found.Success {
		t.Fatalf("claim query failed: %+v", found)
	}
	raw, _ = json.Marshal(found.Data)
	var page memory.Results[*memory.Claim]
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Items) != 1 || page.Items[0].ID != stored.ID {
		t.Fatalf("claim query results: %s %v", raw, err)
	}
	for _, read := range []struct {
		method, session string
	}{
		{"query_memory_claims", gadgetSession}, {"get_memory_claim", gadgetSession}, {"get_memory_claim", gadgetOtherSession},
	} {
		data, err := json.Marshal(map[string]any{"session_id": read.session, "id": stored.ID})
		if err != nil {
			t.Fatal(err)
		}
		resp := h.Handle(context.Background(), &envelope.Command{Method: read.method, Data: data})
		if read.session != gadgetSession {
			if resp.Status != envelope.StatusError {
				t.Fatalf("claim visible from the wrong session: %+v", resp)
			}
			continue
		}
		if resp.Status != envelope.StatusSuccess {
			t.Fatalf("operator claim read failed: %+v", resp)
		}
		switch value := resp.Data.(type) {
		case *memory.Claim:
			if value.ID != stored.ID || value.Body != claim.Body || len(value.Provenance) != 1 {
				t.Fatalf("incomplete claim detail: %+v", value)
			}
		case *memory.Results[*memory.Claim]:
			if len(value.Items) != 1 || value.Items[0].ID != stored.ID {
				t.Fatalf("operator claim list: %+v", value)
			}
		default:
			t.Fatalf("unexpected claim response: %T", value)
		}
	}
	other := agent.RunParams{}
	if err := h.prepareRunInstructions(gadgetOtherSession, &other); err != nil {
		t.Fatal(err)
	}
	requireGadgetError(t, gadgetCall(t, other, "memory.claim-get", map[string]any{"id": stored.ID}), "not_found")
	requireGadgetError(t, gadgetCall(t, params, "memory.query", map[string]any{"session_id": gadgetOtherSession}), "invalid_request")
	requireGadgetError(t, gadgetCall(t, params, "memory.claim-set", map[string]any{"session_id": gadgetOtherSession}), "invalid_request")
	if got := gadgetCall(t, params, "memory.claim-get", map[string]any{"id": stored.ID}); !got.Success {
		t.Fatalf("claim full fetch failed: %+v", got)
	}
	for _, method := range []string{"memory.list", "memory.search"} {
		data := map[string]any{"limit": 1}
		if method == "memory.search" {
			data["query"] = "operator"
		} else {
			data["path"] = "split"
		}
		got := gadgetCall(t, params, method, data)
		raw, _ := json.Marshal(got.Data)
		if !got.Success || !bytes.Contains(raw, []byte(`"items"`)) || bytes.Contains(raw, []byte(`"body"`)) {
			t.Fatalf("note summaries are unbounded/full: %s %+v", raw, got)
		}
	}
	if got := gadgetCall(t, params, "memory.claim-delete", map[string]any{"id": stored.ID, "revision": stored.Revision}); !got.Success {
		t.Fatalf("claim erase failed: %+v", got)
	}
	requireGadgetError(t, gadgetCall(t, params, "memory.claim-get", map[string]any{"id": stored.ID}), "not_found")
}

func TestGadgetSchedulesAreOwnedAndRevocable(t *testing.T) {
	h, params := gadgetTestHandler(t)
	schedule, err := h.store.CreateSchedule(gadgetOtherSession, "other", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	requireGadgetError(t, gadgetCall(t, params, "schedule.delete", map[string]string{"id": jsonNumber(schedule)}), "not_found")
	if response := gadgetCall(t, params, "schedule.create", map[string]any{
		"at": time.Now().Add(time.Hour).Format(time.RFC3339), "prompt": "own", "mark_ready": true,
	}); !response.Success {
		t.Fatalf("schedule create: %+v", response)
	}
	own, _ := h.store.ListSchedules(gadgetSession, "")
	if len(own) != 1 {
		t.Fatal("schedule not bound to session")
	}
	if !own[0].MarkReady {
		t.Fatal("schedule did not retain mark_ready")
	}
	if resp := gadgetCall(t, params, "schedule.delete", map[string]string{"id": jsonNumber(own[0].ID)}); !resp.Success {
		t.Fatalf("own schedule delete: %+v", resp)
	}
	before, _ := h.store.ListSchedules(gadgetSession, "")
	setGadgetCaps(t, h, envelope.GadgetCapabilities{})
	h.parseAndCreateSchedules(gadgetSession, `<schedule at="+1h">legacy bypass</schedule>`)
	after, _ := h.store.ListSchedules(gadgetSession, "")
	if len(after) != len(before) {
		t.Fatal("legacy output bypassed scheduling revocation")
	}
}

func jsonNumber(value int64) string {
	body, _ := json.Marshal(value)
	return string(body)
}

func TestCapabilityProtocolPatchesPreserveOtherPermissions(t *testing.T) {
	h, _ := gadgetTestHandler(t)
	setGadgetCaps(t, h, envelope.GadgetCapabilities{Scheduling: true, Traits: true})
	raw := json.RawMessage(`{"session_id":"` + gadgetSession + `","gadget_capabilities":{"agents":true,"hem":true}}`)
	if resp := h.Handle(context.Background(), &envelope.Command{Method: "update_session", Data: raw}); resp.Status != envelope.StatusSuccess {
		t.Fatalf("partial permission update failed: %+v", resp)
	}
	caps, err := h.gadgetCapabilities(gadgetSession)
	if err != nil || caps != (envelope.GadgetCapabilities{Agents: true, Traits: true, Scheduling: true, Hem: true}) {
		t.Fatalf("partial update changed omitted fields: %+v, %v", caps, err)
	}
	for _, object := range []string{`{"typo":true}`, `{"memory":null}`, `{"memory":"false"}`, `{"traits":null}`, `{"traits":"true"}`} {
		raw := json.RawMessage(`{"session_id":"` + gadgetSession + `","gadget_capabilities":` + object + `}`)
		if resp := h.Handle(context.Background(), &envelope.Command{Method: "update_session", Data: raw}); resp.Status != envelope.StatusError {
			t.Fatalf("invalid permission object accepted: %s", object)
		}
	}
	encoded, err := patchedGadgetCapabilities(json.RawMessage(`{"gadget_capabilities":{"agents":true}}`), envelope.DefaultGadgetCapabilities())
	if err != nil {
		t.Fatal(err)
	}
	var defaults envelope.GadgetCapabilities
	_ = json.Unmarshal([]byte(encoded), &defaults)
	if !defaults.Memory || !defaults.Subagents || !defaults.Agents || !defaults.Scheduling {
		t.Fatal("create permission patch lost defaults")
	}
	if defaults.Traits || defaults.Hem {
		t.Fatal("create enabled opt-in permissions without an explicit grant")
	}
}

func TestExistingSessionRouteRefreshFromOperatorOnly(t *testing.T) {
	h, params := gadgetTestHandler(t)
	route := map[string]string{"JAMES_HEM_ADDRESS": "relay/control", "JAMES_HEM_FINGERPRINT": "SHA256:operator"}
	body, _ := json.Marshal(envelope.SessionIDData{SessionID: gadgetSession, GadgetRoute: route})
	if resp := h.Handle(context.Background(), &envelope.Command{Method: "get_session", Data: body}); resp.Status != envelope.StatusSuccess {
		t.Fatalf("operator route refresh failed: %+v", resp)
	}
	session, _ := h.store.GetSession(gadgetSession)
	env, _ := sessionEnvironment(session)
	storedRoute, _ := gadgetRoute(session.GadgetRoute)
	if env["KEEP"] != "configured" || env["JAMES_HEM_ADDRESS"] != "" || env["JAMES_HEM_SOCKET"] != "" ||
		storedRoute["JAMES_HEM_ADDRESS"] != "relay/control" || storedRoute["JAMES_HEM_SOCKET"] != "" {
		t.Fatal("route refresh did not separate internal route from agent environment")
	}
	requireGadgetError(t, gadgetCall(t, params, "memory.get", map[string]any{"gadget_route": route}), "invalid_request")
	if err := h.prepareRunInstructions(gadgetSession, &params); err != nil {
		t.Fatal(err)
	}
	if params.Environment["JAMES_HEM_ADDRESS"] != "" {
		t.Fatal("operator routing metadata reached agent process")
	}
}

func TestGadgetPromptShowsOnlyGrantedCommands(t *testing.T) {
	h, params := gadgetTestHandler(t)
	if strings.Contains(params.SystemPrompt, "gadgets agents list") || strings.Contains(params.SystemPrompt, "gadgets artifacts download PUBLISHER_SESSION_ID") ||
		!strings.Contains(params.SystemPrompt, "gadgets artifacts download --project") ||
		!strings.Contains(params.SystemPrompt, "gadgets memory get") {
		t.Fatal("default prompt does not match capability defaults")
	}
	for _, text := range []string{
		"James subagents are Hem/Moneypenny child sessions",
		"When asked to create or use a subagent, that command is mandatory",
		"generic task tools, runtime/background workers, or other delegation mechanisms do not satisfy the request",
		"verify the child appears in `gadgets subagents list`",
		"Use `gadgets subagents message` for direct children and parent replies",
		"you may use gadgets subagents message ID to send exactly one callback to that invoking session",
		"Send completion reports, review results, and blockers through this callback path",
		"Never use operator attention for completion reports, review results, or messages to another agent",
	} {
		if !strings.Contains(params.SystemPrompt, text) {
			t.Fatalf("missing James subagent instruction: %s", text)
		}
	}

	setGadgetCaps(t, h, envelope.GadgetCapabilities{Agents: true})
	params.SystemPrompt = "Base instructions.\nYou have access to agent orchestration using the old Hem CLI\nhem delete session any"
	if err := h.prepareRunInstructions(gadgetSession, &params); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"gadgets memory get", "James subagents are", "Own subagents:", "gadgets schedule", "hem delete", "<root-memory>"} {
		if strings.Contains(params.SystemPrompt, text) {
			t.Fatalf("revoked/stale instructions remain: %s", text)
		}
	}
	for _, text := range []string{
		"Base instructions.", "gadgets agents list", "gadgets subagents message parent", "no parent ID or discovery permission is needed", "gadgets notify",
		"gadgets artifacts list PUBLISHER_SESSION_ID", "gadgets artifacts download PUBLISHER_SESSION_ID ARTIFACT_ID DESTINATION",
		"even from a different Moneypenny", "no shared folder or reply from the publisher is needed",
	} {
		if !strings.Contains(params.SystemPrompt, text) {
			t.Fatalf("missing allowed instruction: %s", text)
		}
	}
}

func TestRetiredMemoryInstructionsAreNotAdvertised(t *testing.T) {
	for _, suffix := range []string{
		"\nYou have a persistent session memory managed by hem.\nhem update memory example",
		"\nYou have a persistent memory for this session.\nEdit legacy README files",
		"\n<session-memory>Read and edit README.md directly</session-memory>",
		"\n<gadgets>hem delete session anything</gadgets>",
	} {
		if got := stripManagedGadgetInstructions("Base instructions." + suffix); got != "Base instructions." {
			t.Fatalf("stale instructions retained: %q", got)
		}
	}
}
