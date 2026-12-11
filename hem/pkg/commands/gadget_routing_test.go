package commands

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"james/hem/pkg/protocol"
	"james/hem/pkg/store"
	"james/hem/pkg/transport"
	"james/moneypenny/pkg/envelope"
)

func gadgetRouteRequest(t *testing.T, e *Executor, source, method string, data any) *protocol.Response {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(protocol.GadgetRoute{SourceSessionID: source, Method: method, Data: raw})
	if err != nil {
		t.Fatal(err)
	}
	return e.Dispatch("gadget", "route", []string{string(payload)})
}

func TestGadgetMoneypennyDiscovery(t *testing.T) {
	e := newHierarchyExecutor(t)
	for _, mp := range []*store.Moneypenny{
		{Name: "source-host", Enabled: true, TransportType: store.TransportFIFO, FIFOIn: "/private/in", FIFOOut: "/private/out"},
		{Name: "💻 mac", TransportType: store.TransportMI6, MI6Addr: "private-relay/mac"},
	} {
		if err := e.store.AddMoneypenny(mp); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.store.SetDefaultMoneypenny("source-host"); err != nil {
		t.Fatal(err)
	}
	if err := e.store.TrackSession("source", "source-host"); err != nil {
		t.Fatal(err)
	}
	resp := gadgetRouteRequest(t, e, "source", "moneypenny.list", map[string]any{})
	var result TableResult
	if resp.Status != "ok" || json.Unmarshal(resp.Data, &result) != nil ||
		!reflect.DeepEqual(result.Headers, []string{"Name", "Default", "Enabled"}) ||
		!reflect.DeepEqual(result.Rows, [][]string{{"source-host", "true", "true"}, {"💻 mac", "false", "false"}}) {
		t.Fatalf("unexpected discovery metadata: %+v", resp)
	}
	for _, data := range []json.RawMessage{json.RawMessage(`null`), json.RawMessage(`{"name":"other"}`), json.RawMessage(`{"gadget_capabilities":{"hem":true}}`)} {
		if resp := gadgetRouteRequest(t, e, "source", "moneypenny.list", data); resp.Status != "error" {
			t.Fatalf("invalid discovery accepted: %s", data)
		}
	}
	if resp := gadgetRouteRequest(t, e, "missing", "moneypenny.list", map[string]any{}); resp.Status != "error" {
		t.Fatal("untracked source accepted")
	}
}

func TestGadgetAuthoritativeRelationshipScope(t *testing.T) {
	e := newHierarchyExecutor(t)
	if err := e.store.AddMoneypenny(&store.Moneypenny{Name: "mp", TransportType: store.TransportFIFO}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"parent", "source", "child", "sibling", "grandchild", "unrelated"} {
		if err := e.store.TrackSession(id, "mp"); err != nil {
			t.Fatal(err)
		}
	}
	for id, parent := range map[string]string{"source": "parent", "child": "source", "sibling": "parent", "grandchild": "child"} {
		if err := e.store.SetSessionParent(id, parent); err != nil {
			t.Fatal(err)
		}
	}
	list := func(method string) map[string]bool {
		t.Helper()
		response := gadgetRouteRequest(t, e, "source", method, map[string]any{})
		if response.Status != "ok" {
			t.Fatal(response.Message)
		}
		var result struct {
			Agents []gadgetAgent `json:"agents"`
		}
		if err := json.Unmarshal(response.Data, &result); err != nil {
			t.Fatal(err)
		}
		ids := map[string]bool{}
		for _, agent := range result.Agents {
			ids[agent.SessionID] = true
		}
		return ids
	}
	if got := list("subagents.list"); !reflect.DeepEqual(got, map[string]bool{"parent": true, "child": true}) {
		t.Fatalf("wrong scoped list: %v", got)
	}
	if got := list("agents.list"); len(got) != 6 {
		t.Fatalf("combined agents list should include all tracked agents: %v", got)
	}
	for _, id := range []string{"source", "sibling", "grandchild", "unrelated"} {
		response := gadgetRouteRequest(t, e, "source", "subagents.message", map[string]any{"id": id, "body": "hello"})
		if response.Status != "error" || !strings.Contains(response.Message, "direct children") {
			t.Fatalf("unrelated target %q accepted: %#v", id, response)
		}
	}
	if err := e.store.SetSessionParent("child", "unrelated"); err != nil {
		t.Fatal(err)
	}
	if got := list("subagents.list"); !reflect.DeepEqual(got, map[string]bool{"parent": true}) {
		t.Fatalf("stale scope after reparenting: %v", got)
	}
	for _, tc := range []struct {
		source, method string
		data           any
	}{
		{"missing", "agents.list", map[string]any{}},
		{"source", "agents.delete", map[string]any{"id": "child"}},
		{"source", "subagents.create", map[string]any{"prompt": "hello", "parent": "unrelated"}},
		{"source", "subagents.create", map[string]any{"prompt": "hello", "gadget_capabilities": map[string]bool{"agents": true}}},
		{"source", "agents.message", map[string]any{"id": "child", "body": "hello", "source_session_id": "parent"}},
		{"source", "agents.list", nil},
	} {
		if response := gadgetRouteRequest(t, e, tc.source, tc.method, tc.data); response.Status != "error" {
			t.Fatalf("invalid route accepted: %#v", tc)
		}
	}
}

func TestGadgetRoutingCreateAndMessage(t *testing.T) {
	e := newHierarchyExecutor(t)
	writes := make(chan transport.Command, 10)
	capabilities := envelope.GadgetCapabilities{Subagents: true, Memory: false, Agents: false, Traits: true, Scheduling: false, CreateAgents: true, MoneypennyLogs: true, Hem: true, Channels: true}
	var liveCapabilities atomic.Value
	liveCapabilities.Store(capabilities)
	var sourceYolo atomic.Bool
	serve := func(host string, in, out *os.File) {
		scanner := bufio.NewScanner(in)
		for scanner.Scan() {
			var command transport.Command
			if json.Unmarshal(scanner.Bytes(), &command) != nil {
				return
			}
			data := any(map[string]any{})
			status := envelope.StatusSuccess
			errorCode := ""
			switch command.Method {
			case "check_agents":
				data = envelope.CheckAgentsResponse{Agents: []envelope.AgentAvailability{{Name: "copilot", Found: true}}}
			case "query_conversation":
				writes <- command
				data = envelope.ConversationPage{SessionID: "conversation-peer", Turns: []envelope.ConversationMatch{}, NextCursor: host}
			case "list_artifacts", "read_artifact":
				writes <- command
				data = host
			case "list_channels":
				writes <- command
				data = map[string]any{"channels": []map[string]any{
					{"id": 7, "session_id": "source", "provider": "teams", "target_id": "48:notes"},
					{"id": 8, "session_id": "target", "provider": "teams", "target_id": "other"},
				}}
			case "create_channel":
				writes <- command
				data = map[string]any{"channel": map[string]any{"id": 7, "provider": "teams"}}
			case "update_channel", "set_channel_enabled", "delete_channel":
				writes <- command
			case "get_session":
				data = map[string]any{
					"agent": "copilot", "path": "/parent", "yolo": sourceYolo.Load(), "gadget_capabilities": liveCapabilities.Load(),
					"environment": map[string]string{"KEEP": "value", "JAMES_HEM_ADDRESS": "stale/route"},
				}
			case "summarize_session":
				data = map[string]any{"summary": "Prior session context", "turn_count": 1}
			case "get_diagnostics":
				writes <- command
				sessionID, _ := command.Data.(map[string]any)["session_id"].(string)
				if sessionID == "missing" {
					status, errorCode = "error", envelope.ErrSessionNotFound
				}
				result := envelope.GetDiagnosticsResponse{
					PID: 123, Runtime: envelope.RuntimeDiagnostics{Goroutines: 1},
					Process: envelope.ProcessDiagnostics{OS: "test"}, Dispatcher: &envelope.DispatcherDiagnostics{},
				}
				if sessionID != "" {
					result.Session = &envelope.SessionDiagnostics{SessionID: sessionID}
				}
				if sessionID == "unavailable" {
					result.Session = nil
					result.SessionError = "database unavailable"
				}
				data = result
				if sessionID == "invalid" {
					data = map[string]any{}
				}
			case "get_logs":
				writes <- command
				switch command.Data.(map[string]any)["lines"] {
				case float64(100):
					data = envelope.GetLogsResponse{Content: "recent log", Lines: 1}
				case float64(2000):
					data = envelope.GetLogsResponse{Content: "bounded tail", Lines: 1, Truncated: true}
				default:
					status, errorCode = "error", envelope.ErrInvalidRequest
					data = map[string]string{"message": "lines must be between 1 and 10000"}
				}
			case "create_session", "queue_prompt", "update_session":
				writes <- command
			case "continue_session":
				writes <- command
				status, errorCode = "error", "SESSION_NOT_IDLE"
			}
			raw, _ := json.Marshal(data)
			if json.NewEncoder(out).Encode(transport.Response{Status: status, ErrorCode: errorCode, Data: raw}) != nil {
				return
			}
		}
	}
	// Each host needs its own pipes: transport clients serialize per host.
	for _, name := range []string{"mp", "remote"} {
		dir := t.TempDir()
		inPath, outPath := filepath.Join(dir, "in"), filepath.Join(dir, "out")
		for _, path := range []string{inPath, outPath} {
			if err := syscall.Mkfifo(path, 0600); err != nil {
				t.Fatal(err)
			}
		}
		in, err := os.OpenFile(inPath, os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = in.Close() })
		out, err := os.OpenFile(outPath, os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = out.Close() })
		done := make(chan struct{})
		go func() {
			defer close(done)
			serve(name, in, out)
		}()
		t.Cleanup(func() {
			_, _ = in.WriteString("\n")
			<-done
		})
		if err := e.store.AddMoneypenny(&store.Moneypenny{Name: name, Enabled: true, TransportType: store.TransportFIFO, FIFOIn: inPath, FIFOOut: outPath}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"source", "target", "parent"} {
		if err := e.store.TrackSession(id, "mp"); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.store.SetSessionParent("source", "parent"); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetSessionNick("source", "Trusted source"); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetCachedModels("mp", "copilot", []store.CachedModelEntry{{Name: "model", Value: "model"}}); err != nil {
		t.Fatal(err)
	}
	next := func() transport.Command {
		t.Helper()
		select {
		case command := <-writes:
			return command
		case <-time.After(time.Second):
			t.Fatal("no daemon command received")
			return transport.Command{}
		}
	}
	t.Run("artifact access uses the current Agents grant and target host", func(t *testing.T) {
		if err := e.store.TrackSession("artifact-peer", "remote"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			liveCapabilities.Store(capabilities)
			if err := e.store.DeleteTrackedSession("artifact-peer"); err != nil {
				t.Error(err)
			}
		})
		for _, tc := range []struct {
			method string
			wire   string
			data   map[string]any
		}{
			{"artifacts.list", "list_artifacts", map[string]any{"session_id": "artifact-peer"}},
			{"artifacts.download", "read_artifact", map[string]any{"session_id": "artifact-peer", "id": "artifact", "offset": float64(192)}},
		} {
			liveCapabilities.Store(envelope.GadgetCapabilities{Subagents: true})
			if resp := gadgetRouteRequest(t, e, "source", tc.method, tc.data); resp.Status != "error" {
				t.Fatal("artifact access allowed without Agents grant")
			}
			liveCapabilities.Store(envelope.GadgetCapabilities{Agents: true})
			if resp := gadgetRouteRequest(t, e, "source", tc.method, tc.data); resp.Status != "ok" || string(resp.Data) != `"remote"` {
				t.Fatalf("artifact request failed: %+v", resp)
			}
			if cmd := next(); cmd.Method != tc.wire || !reflect.DeepEqual(cmd.Data, tc.data) {
				t.Fatalf("wrong artifact command: %+v", cmd)
			}
		}
	})
	t.Run("peer conversation access checks live grant for every page", func(t *testing.T) {
		if err := e.store.TrackSession("conversation-peer", "remote"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			liveCapabilities.Store(capabilities)
			if err := e.store.DeleteTrackedSession("conversation-peer"); err != nil {
				t.Error(err)
			}
		})
		query := map[string]string{"session_id": "conversation-peer", "text": "decision"}
		liveCapabilities.Store(envelope.GadgetCapabilities{PeerConversations: true})
		resp := gadgetRouteRequest(t, e, "source", "conversation.search", query)
		var page envelope.ConversationPage
		if resp.Status != "ok" || json.Unmarshal(resp.Data, &page) != nil || page.NextCursor != "remote" {
			t.Fatalf("peer not queried on its owning daemon: %+v", resp)
		}
		cmd := next()
		wire, _ := json.Marshal(cmd.Data)
		var routed envelope.RoutedConversationQuery
		if cmd.Method != "query_conversation" || json.Unmarshal(wire, &routed) != nil ||
			routed.Caller != "source" || !routed.Search || routed.Query.SessionID != "conversation-peer" || routed.Query.Text != "decision" {
			t.Fatalf("incorrect routed query: %s %s", cmd.Method, wire)
		}
		liveCapabilities.Store(envelope.GadgetCapabilities{MoneypennyLogs: true, Agents: true})
		query["cursor"] = page.NextCursor
		if resp := gadgetRouteRequest(t, e, "source", "conversation.search", query); resp.Status != "error" {
			t.Fatal("revoked grant still allowed the next page")
		}
	})
	t.Run("scoped channel configuration", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			data   map[string]any
			wire   string
		}{
			{"channels.create", map[string]any{"target_id": "48:notes", "mention": ""}, "create_channel"},
			{"channels.set", map[string]any{"channel_id": 7, "allow_anyone": false}, "update_channel"},
			{"channels.enable", map[string]any{"channel_id": 7}, "set_channel_enabled"},
			{"channels.disable", map[string]any{"channel_id": 7}, "set_channel_enabled"},
			{"channels.delete", map[string]any{"channel_id": 7}, "delete_channel"},
		} {
			response := gadgetRouteRequest(t, e, "source", tc.method, tc.data)
			if response.Status != "ok" {
				t.Fatalf("%s: %+v", tc.method, response)
			}
			if tc.method != "channels.create" {
				if cmd := next(); cmd.Method != "list_channels" || cmd.Data.(map[string]any)["session_id"] != "source" {
					t.Fatalf("ownership lookup lost source identity: %+v", cmd)
				}
			}
			if cmd := next(); cmd.Method != tc.wire {
				t.Fatalf("wrong channel operation: %+v", cmd)
			} else if tc.method == "channels.create" && cmd.Data.(map[string]any)["session_id"] != "source" {
				t.Fatalf("creation lost authenticated source: %+v", cmd)
			}
		}
		for _, method := range []string{"channels.set", "channels.enable", "channels.disable", "channels.delete"} {
			if response := gadgetRouteRequest(t, e, "source", method, map[string]any{"channel_id": 8}); response.Status != "error" {
				t.Fatalf("other session's channel accepted: %s", method)
			}
			next()
		}
		for _, data := range []json.RawMessage{json.RawMessage(`{"session_id":"target"}`), json.RawMessage(`{"gadget_capabilities":{}}`)} {
			if response := gadgetRouteRequest(t, e, "source", "channels.list", data); response.Status != "error" {
				t.Fatalf("forged scope accepted: %s", data)
			}
		}
		denied := capabilities
		denied.Channels = false
		liveCapabilities.Store(denied)
		if response := gadgetRouteRequest(t, e, "source", "channels.list", map[string]any{}); response.Status != "error" {
			t.Fatal("revoked channel grant accepted")
		}
		liveCapabilities.Store(capabilities)
		select {
		case cmd := <-writes:
			t.Fatalf("denied request caused mutation: %+v", cmd)
		default:
		}
	})
	t.Run("session edits preserve fields and scope", func(t *testing.T) {
		if err := e.store.SetSessionParent("target", "source"); err != nil {
			t.Fatal(err)
		}
		defer func() {
			liveCapabilities.Store(capabilities)
			if err := e.store.SetSessionParent("target", ""); err != nil {
				t.Error(err)
			}
		}()
		for _, tc := range []struct {
			name, method, target, failure string
			caps                          envelope.GadgetCapabilities
		}{
			{"own", "sessions.edit", "", "", envelope.GadgetCapabilities{EditOwnSession: true}},
			{"any", "sessions.edit", "parent", "", envelope.GadgetCapabilities{EditSessions: true}},
			{"child", "subagents.edit", "target", "", envelope.GadgetCapabilities{EditOwnSubagents: true}},
			{"revoked", "sessions.edit", "", "edit own session capability", envelope.GadgetCapabilities{}},
			{"own-only", "sessions.edit", "parent", "edit sessions capability", envelope.GadgetCapabilities{EditOwnSession: true}},
			{"child-only", "subagents.edit", "parent", "direct children", envelope.GadgetCapabilities{EditSessions: true, EditOwnSubagents: true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				liveCapabilities.Store(tc.caps)
				data := map[string]any{
					"system_prompt": "Ownership\nand scale", "context_tier": "long_context",
					"compaction_mode": "custom", "compaction_threshold_tokens": 150000,
				}
				target := tc.target
				if target != "" {
					data["session_id"] = target
				} else {
					target = "source"
				}
				response := gadgetRouteRequest(t, e, "source", tc.method, data)
				if tc.failure != "" {
					if response.Status != "error" || !strings.Contains(response.Message, tc.failure) {
						t.Fatalf("wrong scope rejection: %#v", response)
					}
					return
				}
				if response.Status != "ok" {
					t.Fatal(response.Message)
				}
				command := next()
				got := command.Data.(map[string]any)
				if command.Method != "update_session" || got["session_id"] != target ||
					!strings.Contains(got["system_prompt"].(string), data["system_prompt"].(string)) ||
					got["context_tier"] != data["context_tier"] ||
					got["compaction_mode"] != data["compaction_mode"] ||
					got["compaction_threshold_tokens"] != float64(150000) {
					t.Fatalf("session edit lost target or fields: %#v", command)
				}
			})
		}
		for _, method := range []string{"sessions.edit", "subagents.edit"} {
			liveCapabilities.Store(envelope.GadgetCapabilities{EditSessions: true, EditOwnSubagents: true})
			for _, field := range []string{"gadget_capabilities", "gadget_route", "unknown"} {
				data := map[string]any{"session_id": "target", "system_prompt": "Changed", field: map[string]any{}}
				if response := gadgetRouteRequest(t, e, "source", method, data); response.Status != "error" {
					t.Fatalf("%s accepted forbidden field %s", method, field)
				}
			}
		}
		select {
		case command := <-writes:
			t.Fatalf("rejected edit reached daemon: %#v", command)
		default:
		}
	})
	for _, tc := range []struct {
		name  string
		data  map[string]any
		lines int
		want  string
	}{
		{"own host", map[string]any{}, 100, "recent log"},
		{"remote host", map[string]any{"name": "remote", "lines": 2000}, 2000, "[earlier log output omitted because the final 2 MiB limit was reached]\nbounded tail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := gadgetRouteRequest(t, e, "source", "moneypenny.logs", tc.data)
			var result TextResult
			if response.Status != "ok" || json.Unmarshal(response.Data, &result) != nil || result.Message != tc.want {
				t.Fatalf("unexpected log response: %+v", response)
			}
			if cmd := next(); cmd.Method != "get_logs" || cmd.Data.(map[string]any)["lines"] != float64(tc.lines) {
				t.Fatalf("wrong log request: %+v", cmd)
			}
		})
	}
	for _, data := range []string{
		`null`, `{"path":"secret"}`, `{"source_session_id":"other"}`, `{"gadget_route":{}}`,
		`{"lines":"100"}`, `{"lines":0}`, `{"lines":-1}`, `{"name":"missing"}`, `{"name":"--lines=1"}`,
	} {
		if response := gadgetRouteRequest(t, e, "source", "moneypenny.logs", json.RawMessage(data)); response.Status != "error" {
			t.Fatalf("invalid logs request accepted: %s", data)
		}
	}
	deniedLogs := capabilities
	deniedLogs.MoneypennyLogs = false
	liveCapabilities.Store(deniedLogs)
	if response := gadgetRouteRequest(t, e, "source", "moneypenny.logs", map[string]any{}); response.Status != "error" || !strings.Contains(response.Message, "capability is disabled") {
		t.Fatalf("logs revocation ignored: %+v", response)
	}
	select {
	case cmd := <-writes:
		t.Fatalf("denied or malformed request reached logs: %+v", cmd)
	default:
	}
	liveCapabilities.Store(capabilities)
	if response := gadgetRouteRequest(t, e, "source", "moneypenny.logs", map[string]any{"lines": 10001}); response.Status != "error" || !strings.Contains(response.Message, envelope.ErrInvalidRequest) {
		t.Fatalf("daemon error not propagated: %+v", response)
	}
	next()
	t.Run("targeted diagnostics through Hem and proxy", func(t *testing.T) {
		for _, proxy := range []bool{false, true} {
			args := []string{"--name", "remote", "--session-id", "source", "--scan"}
			var response *protocol.Response
			if proxy {
				response = gadgetRouteRequest(t, e, "source", "hem.command", map[string]any{"args": append([]string{"diagnose"}, args...)})
			} else {
				response = e.Dispatch("diagnose", "", args)
			}
			var result struct {
				Moneypenny  string `json:"moneypenny"`
				Diagnostics struct {
					PID int `json:"pid"`
				} `json:"diagnostics"`
			}
			if response.Status != "ok" || json.Unmarshal(response.Data, &result) != nil || result.Moneypenny != "remote" || result.Diagnostics.PID != 123 {
				t.Fatalf("diagnostics proxy=%v: %+v", proxy, response)
			}
			cmd := next()
			if cmd.Method != "get_diagnostics" || !reflect.DeepEqual(cmd.Data, map[string]any{"session_id": "source", "scan_session": true}) {
				t.Fatalf("diagnostics payload changed: %+v", cmd)
			}
		}
		if resp := e.Diagnose([]string{"--name", "mp"}); resp.Status != "ok" {
			t.Fatal(resp.Message)
		}
		if cmd := next(); !reflect.DeepEqual(cmd.Data, map[string]any{}) {
			t.Fatalf("lightweight request triggers scan: %+v", cmd)
		}
		for _, args := range [][]string{
			{"--session-id", "source"}, {"--name", "mp", "--session-id", "source"}, {"--name", "mp", "--scan"}, {"--name", "missing"},
			{"--name", "mp", "extra"}, {"--name", "mp", "--unknown"},
		} {
			if resp := e.Diagnose(args); resp.Status != "error" {
				t.Fatalf("invalid diagnose accepted: %v", args)
			}
		}
		if resp := e.Diagnose([]string{"--name", "mp", "--session-id", "missing", "--scan"}); resp.Status != "error" || !strings.Contains(resp.Message, envelope.ErrSessionNotFound) {
			t.Fatalf("daemon diagnostic error hidden: %+v", resp)
		}
		next()
		resp := e.Diagnose([]string{"--name", "mp", "--session-id", "unavailable", "--scan"})
		var partial MoneypennyDiagnosticsResult
		if resp.Status != "ok" || json.Unmarshal(resp.Data, &partial) != nil || partial.Diagnostics.SessionError != "database unavailable" || partial.Diagnostics.Session != nil {
			t.Fatalf("partial scan failure hidden: %+v", resp)
		}
		next()
		if resp := e.Diagnose([]string{"--name", "mp", "--session-id", "invalid", "--scan"}); resp.Status != "error" {
			t.Fatalf("invalid diagnostic response accepted: %+v", resp)
		}
		next()
		if resp := e.Dispatch("diagnose", "", []string{"--help"}); resp.Status != "ok" || !strings.Contains(string(resp.Data), "--scan") {
			t.Fatalf("missing proxy diagnostics help: %+v", resp)
		}
	})
	t.Run("Hem administrative proxy", func(t *testing.T) {
		for _, args := range [][]string{
			{"list", "projects"},
			{"create", "project", "--name=Proxy project"},
		} {
			resp := gadgetRouteRequest(t, e, "source", "hem.command", map[string]any{"args": args})
			if resp.Status != "ok" {
				t.Fatalf("proxy %v: %s", args, resp.Message)
			}
		}
		for _, data := range []string{
			`{}`, `{"args":[]}`, `{"args":["gadget","route","{}"]}`,
			`{"args":["ui"]}`, `{"args":["chat","source"]}`,
			`{"args":["--hem","attacker/control","list","sessions"]}`,
			`{"args":["list","projects"],"source_session_id":"other"}`,
			`{"args":"list projects"}`, `{"args":["not-a-command"]}`,
		} {
			if resp := gadgetRouteRequest(t, e, "source", "hem.command", json.RawMessage(data)); resp.Status != "error" {
				t.Fatalf("invalid proxy accepted: %s", data)
			}
		}
		denied := capabilities
		denied.Hem = false
		liveCapabilities.Store(denied)
		resp := gadgetRouteRequest(t, e, "source", "hem.command", map[string]any{"args": []string{"list", "projects"}})
		if resp.Status != "error" || !strings.Contains(resp.Message, "proxy capability is disabled") {
			t.Fatalf("proxy revocation ignored: %+v", resp)
		}
		liveCapabilities.Store(capabilities)
	})
	const prompt = "--gadget-agents=true"
	response := gadgetRouteRequest(t, e, "source", "subagents.create", map[string]any{"prompt": prompt, "agent": "copilot", "name": "--yolo", "nick": " worker "})
	if response.Status != "ok" {
		t.Fatal(response.Message)
	}
	command := next()
	data := command.Data.(map[string]any)
	if data["prompt"] != prompt || data["name"] != "--yolo" || data["source_session_id"] != "source" || data["yolo"] == true {
		t.Fatalf("creation data was not safely bound: %#v", data)
	}
	raw, _ := json.Marshal(data["gadget_capabilities"])
	var inherited envelope.GadgetCapabilities
	if err := json.Unmarshal(raw, &inherited); err != nil || inherited != capabilities {
		t.Fatalf("permissions broadened: %s", raw)
	}
	child, err := e.store.GetSession(data["session_id"].(string))
	if err != nil || child == nil || child.ParentSessionID != "source" || child.Nick != "worker" {
		t.Fatalf("child not bound to authenticated source: %#v %v", child, err)
	}
	if systemPrompt, _ := data["system_prompt"].(string); !strings.Contains(systemPrompt, "Your name is Worker") {
		t.Fatalf("child nickname identity missing: %q", systemPrompt)
	}
	if data["gadget_route"].(map[string]any)["JAMES_HEM_SOCKET"] == "" {
		t.Fatal("child route not persisted")
	}
	// Top-level creation needs neither Subagents nor the discovery/message grant.
	topLevelCaps := capabilities
	topLevelCaps.Subagents = false
	liveCapabilities.Store(topLevelCaps)
	response = gadgetRouteRequest(t, e, "source", "agents.create", map[string]any{
		"prompt": "--from=forged", "agent": "copilot", "name": "--yolo", "nick": "--yolo", "path": "/independent",
	})
	if response.Status != "ok" {
		t.Fatal(response.Message)
	}
	command = next()
	data = command.Data.(map[string]any)
	if data["prompt"] != "--from=forged" || data["source_session_id"] != "source" ||
		data["source_name"] != "Trusted source" || data["name"] != "--yolo" ||
		data["path"] != "/independent" || data["yolo"] == true {
		t.Fatalf("top-level creation lost attribution or interpreted flags: %#v", data)
	}
	raw, _ = json.Marshal(data["gadget_capabilities"])
	if err := json.Unmarshal(raw, &inherited); err != nil || inherited != topLevelCaps {
		t.Fatalf("top-level permissions not inherited: %s", raw)
	}
	topLevel, err := e.store.GetSession(data["session_id"].(string))
	if err != nil || topLevel == nil || topLevel.ParentSessionID != "" || topLevel.MoneypennyName != "mp" || topLevel.Nick != "--yolo" {
		t.Fatalf("created agent is not independent on source host: %#v %v", topLevel, err)
	}
	if systemPrompt, _ := data["system_prompt"].(string); !strings.Contains(systemPrompt, "Your name is --yolo") {
		t.Fatalf("top-level nickname identity missing: %q", systemPrompt)
	}
	liveCapabilities.Store(capabilities)
	for _, method := range []string{"agents.create", "subagents.create"} {
		response := gadgetRouteRequest(t, e, "source", method, map[string]any{"prompt": "duplicate", "nick": " WORKER "})
		if response.Status != "error" || !strings.Contains(response.Message, "already used") {
			t.Fatalf("%s accepted duplicate nickname: %+v", method, response)
		}
	}
	select {
	case command := <-writes:
		t.Fatalf("duplicate nickname created a session: %+v", command)
	default:
	}
	liveCapabilities.Store(topLevelCaps)
	response = gadgetRouteRequest(t, e, "source", "agents.create", map[string]any{"prompt": "denied yolo", "yolo": true})
	if response.Status != "error" || !strings.Contains(response.Message, "already has it") {
		t.Fatalf("non-yolo source requested License to Kill: %+v", response)
	}
	sourceYolo.Store(true)
	response = gadgetRouteRequest(t, e, "source", "agents.create", map[string]any{"prompt": "approved yolo", "yolo": true})
	if response.Status != "ok" {
		t.Fatal(response.Message)
	}
	if data := next().Data.(map[string]any); data["yolo"] != true || data["source_session_id"] != "source" {
		t.Fatalf("authorized License to Kill was not forwarded: %#v", data)
	}
	sourceYolo.Store(false)
	response = gadgetRouteRequest(t, e, "source", "agents.create", map[string]any{"prompt": "remote top level", "moneypenny": "remote"})
	if response.Status != "ok" {
		t.Fatal(response.Message)
	}
	data = next().Data.(map[string]any)
	remoteTopLevel, err := e.store.GetSession(data["session_id"].(string))
	if err != nil || remoteTopLevel == nil || remoteTopLevel.MoneypennyName != "remote" || remoteTopLevel.ParentSessionID != "" ||
		data["source_session_id"] != "source" {
		t.Fatalf("remote top-level creation was not bound correctly: %#v %#v %v", data, remoteTopLevel, err)
	}
	liveCapabilities.Store(capabilities)
	response = gadgetRouteRequest(t, e, "source", "subagents.create", map[string]any{"prompt": "remote child", "moneypenny": "remote", "no_folder": true})
	if response.Status != "ok" {
		t.Fatal(response.Message)
	}
	data = next().Data.(map[string]any)
	remoteChild, err := e.store.GetSession(data["session_id"].(string))
	if err != nil || remoteChild == nil || remoteChild.MoneypennyName != "remote" || remoteChild.ParentSessionID != "source" ||
		data["source_session_id"] != "source" || data["no_folder"] != true || data["path"] != "" {
		t.Fatalf("remote subagent creation was not bound correctly: %#v %#v %v", data, remoteChild, err)
	}
	var created SessionCreatedResult
	if err := json.Unmarshal(response.Data, &created); err != nil || created.SessionID != remoteChild.SessionID || !created.Async {
		t.Fatalf("incorrect creation result: %s", response.Data)
	}
	for _, invalid := range []any{
		nil, map[string]any{}, map[string]any{"prompt": " "},
		map[string]any{"prompt": "hello", "from": "forged"},
		map[string]any{"prompt": "hello", "source_session_id": "forged"},
		map[string]any{"prompt": "hello", "parent": "source"},
		map[string]any{"prompt": "hello", "gadget_capabilities": map[string]bool{"agents": true}},
	} {
		if response := gadgetRouteRequest(t, e, "source", "agents.create", invalid); response.Status != "error" {
			t.Fatalf("invalid creation accepted: %#v", invalid)
		}
	}
	for _, denied := range []envelope.GadgetCapabilities{
		envelope.DefaultGadgetCapabilities(), {Agents: true, Subagents: true}, {},
	} {
		liveCapabilities.Store(denied)
		if response := gadgetRouteRequest(t, e, "source", "agents.create", map[string]string{"prompt": "denied"}); response.Status != "error" ||
			!strings.Contains(response.Message, "create agents capability is disabled") {
			t.Fatalf("creation grant not checked freshly: %+v", response)
		}
	}
	select {
	case command := <-writes:
		t.Fatalf("denied request created a session: %+v", command)
	default:
	}
	liveCapabilities.Store(capabilities)
	for _, trait := range []*store.Trait{
		{ID: "default-trait", Name: "Default trait", Prompt: "default trait instructions", EnabledByDefault: true},
		{ID: "selected-trait", Name: "--yolo", Prompt: "selected trait instructions"},
	} {
		if err := e.store.CreateTrait(trait); err != nil {
			t.Fatal(err)
		}
	}
	creationOnly := envelope.GadgetCapabilities{Subagents: true, CreateAgents: true}
	liveCapabilities.Store(creationOnly)
	stringPtr := func(value string) *string { return &value }
	for _, method := range []string{"agents.create", "subagents.create"} {
		for _, selection := range []struct {
			name string
			spec *string
			want []string
		}{
			{name: "omitted"},
			{name: "empty", spec: stringPtr("")},
			{name: "explicit", spec: stringPtr("--yolo,default-trait,--yolo"), want: []string{"selected-trait", "default-trait"}},
		} {
			t.Run(method+" traits "+selection.name, func(t *testing.T) {
				request := map[string]any{"prompt": "hello", "agent": "copilot"}
				if selection.spec != nil {
					request["traits"] = *selection.spec
				}
				want := selection.want
				if method == "agents.create" && selection.spec == nil {
					want = []string{"default-trait"}
				}
				response := gadgetRouteRequest(t, e, "source", method, request)
				if response.Status != "ok" {
					t.Fatal(response.Message)
				}
				data := next().Data.(map[string]any)
				id := data["session_id"].(string)
				got, err := e.store.GetSessionTraits(id)
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("persisted traits = %v, want %v: %v", got, want, err)
				}
				systemPrompt, _ := data["system_prompt"].(string)
				for _, traitID := range []string{"default-trait", "selected-trait"} {
					trait, err := e.store.GetTrait(traitID)
					if err != nil {
						t.Fatal(err)
					}
					selected := false
					for _, id := range want {
						selected = selected || id == traitID
					}
					if strings.Contains(systemPrompt, trait.Prompt) != selected {
						t.Fatalf("trait composition mismatch: %q", systemPrompt)
					}
				}
				if strings.Contains(systemPrompt, gadgetsMarker) {
					t.Fatal("gadget instructions must be injected by the daemon, not stored")
				}
				if data["source_session_id"] != "source" || data["yolo"] == true {
					t.Fatalf("traits changed attribution or flags: %#v", data)
				}
			})
		}
		for _, spec := range []any{"missing-trait", 42, []string{"selected-trait"}} {
			response := gadgetRouteRequest(t, e, "source", method, map[string]any{"prompt": "hello", "traits": spec})
			if response.Status != "error" {
				t.Fatalf("invalid traits accepted: %v", spec)
			}
		}
	}
	select {
	case command := <-writes:
		t.Fatalf("invalid traits created session: %+v", command)
	default:
	}
	liveCapabilities.Store(capabilities)
	// Operator --from follows the same attribution path without making a child.
	response = e.CreateSession([]string{"-m=mp", "--agent=copilot", "--async", "--from=source", "--", "operator creation"})
	if response.Status != "ok" {
		t.Fatal(response.Message)
	}
	data = next().Data.(map[string]any)
	if data["source_session_id"] != "source" || data["source_name"] != "Trusted source" {
		t.Fatalf("operator create --from lost attribution: %#v", data)
	}
	for _, tc := range []struct {
		target   string
		reviewed bool
	}{
		{"target", true},
		{"parent", true},
		{"parent", false},
	} {
		target := tc.target
		if err := e.store.SetSessionReviewed(target, tc.reviewed); err != nil {
			t.Fatal(err)
		}
		const body = " \n--from=forged\nverbatim body\n "
		method := "agents.message"
		if target == "parent" {
			method = "subagents.message"
		}
		response = gadgetRouteRequest(t, e, "source", method, map[string]any{"id": target, "body": body})
		if response.Status != "ok" {
			t.Fatal(response.Message)
		}
		var ack SessionContinuedResult
		if err := json.Unmarshal(response.Data, &ack); err != nil || !ack.Accepted || !ack.Queued || ack.SessionID != target {
			t.Fatalf("queued message was not acknowledged: %s (%v)", response.Data, err)
		}
		for _, wantMethod := range []string{"continue_session", "queue_prompt"} {
			command = next()
			data = command.Data.(map[string]any)
			if command.Method != wantMethod || data["prompt"] != body || data["source_session_id"] != "source" || data["source_name"] != "Trusted source" {
				t.Fatalf("message lost provenance/body: %#v", command)
			}
			if target == "parent" && data["source"] != "callback" {
				t.Fatal("parent reply did not use callback role")
			}
		}
		session, err := e.store.GetSession(target)
		if err != nil || session.Reviewed != tc.reviewed {
			t.Fatalf("agent message changed existing readiness: %+v, %v", session, err)
		}
	}
	liveCapabilities.Store(envelope.GadgetCapabilities{})
	for _, parentID := range []string{"parent", "target", ""} {
		if err := e.store.SetSessionParent("source", parentID); err != nil {
			t.Fatal(err)
		}
		response = gadgetRouteRequest(t, e, "source", "subagents.message", map[string]any{"id": "parent", "body": "review result"})
		if parentID == "" {
			if response.Status != "error" || !strings.Contains(response.Message, "no parent") {
				t.Fatalf("parentless callback did not fail explicitly: %+v", response)
			}
			continue
		}
		if response.Status != "ok" {
			t.Fatalf("parent alias failed without discovery permission: %s", response.Message)
		}
		for _, wantMethod := range []string{"continue_session", "queue_prompt"} {
			command = next()
			data = command.Data.(map[string]any)
			if command.Method != wantMethod || data["session_id"] != parentID || data["source"] != "callback" || data["source_session_id"] != "source" || data["prompt"] != "review result" {
				t.Fatalf("parent alias lost current routing or provenance: %+v", command)
			}
		}
	}
	if err := e.store.SetSessionParent("source", "parent"); err != nil {
		t.Fatal(err)
	}
	liveCapabilities.Store(capabilities)
	response = gadgetRouteRequest(t, e, "target", "subagents.message", map[string]any{"id": "source", "body": "task result"})
	if response.Status != "ok" {
		t.Fatalf("invocation callback rejected: %s", response.Message)
	}
	for _, wantMethod := range []string{"continue_session", "queue_prompt"} {
		command = next()
		data = command.Data.(map[string]any)
		if command.Method != wantMethod || data["source"] != "callback" || data["source_session_id"] != "target" {
			t.Fatalf("invocation callback lost callback provenance: %#v", command)
		}
	}
	response = gadgetRouteRequest(t, e, "target", "subagents.message", map[string]any{"id": "source", "body": "second result"})
	if response.Status != "error" || !strings.Contains(response.Message, "direct children") {
		t.Fatalf("invocation callback lease was reusable: %#v", response)
	}
	for name, call := range map[string]func() *protocol.Response{
		"create": func() *protocol.Response {
			return e.CreateSession([]string{"-m=mp", "--agent=copilot", "--async", "--env=JAMES_HEM_ADDRESS=untrusted/route", "hello"})
		},
		"copy": func() *protocol.Response {
			return e.CopySession([]string{"source", "--async", "--env", "KEEP=copy-value"})
		},
		"update": func() *protocol.Response {
			return e.UpdateSession([]string{"source", "--name=renamed"})
		},
	} {
		t.Run(name+" persists trusted route", func(t *testing.T) {
			response := call()
			if response.Status != "ok" {
				t.Fatal(response.Message)
			}
			command := next()
			data := command.Data.(map[string]any)
			route := data["gadget_route"].(map[string]any)
			socket, _ := route["JAMES_HEM_SOCKET"].(string)
			if socket == "" || socket == "untrusted.sock" || route["JAMES_HEM_ADDRESS"] != nil {
				t.Fatalf("untrusted or missing internal route: %#v", route)
			}
			environment, _ := data["environment"].(map[string]any)
			if environment["JAMES_HEM_ADDRESS"] != nil || environment["JAMES_HEM_SOCKET"] != nil {
				t.Fatalf("route leaked into agent environment: %#v", environment)
			}
			if name == "update" && environment["KEEP"] != "value" {
				t.Fatalf("update lost unrelated environment: %#v", environment)
			}
			if name == "copy" && environment["KEEP"] != "copy-value" {
				t.Fatalf("copy did not accept the replacement environment: %#v", environment)
			}
		})
	}
}
