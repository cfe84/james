package commands

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"james/hem/pkg/protocol"
	"james/hem/pkg/store"
	"james/hem/pkg/transport"
	"james/moneypenny/pkg/artifact"
	"james/moneypenny/pkg/envelope"
	mpstore "james/moneypenny/pkg/store"
)

func TestGadgetCapabilityFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--gadget-memory=false", "prompt", "--gadget-agents=true", "--gadget-traits=true", "--gadget-create-agents=true", "--gadget-moneypenny-logs=true", "--gadget-hem=true", "--gadget-channels=true"},
		{"prompt", "--gadget-memory", "false", "--gadget-agents", "true", "--gadget-traits", "true", "--gadget-create-agents", "true", "--gadget-moneypenny-logs", "true", "--gadget-hem", "true", "--gadget-channels", "true"},
	} {
		var flags gadgetCapabilityFlags
		remaining, err := parseFlagsFromArgs("test", args, flags.register)
		if err != nil || !reflect.DeepEqual(remaining, []string{"prompt"}) {
			t.Fatalf("parse %v: remaining=%v err=%v", args, remaining, err)
		}
		want := envelope.GadgetCapabilities{Memory: false, Subagents: true, Agents: true, Traits: true, Scheduling: true, CreateAgents: true, MoneypennyLogs: true, Hem: true, Channels: true}
		if got := flags.apply(nil); got == nil || *got != want {
			t.Fatalf("capabilities = %#v, want %#v", got, want)
		}
	}
	for _, value := range []string{"yes", "1", "", "FALSE"} {
		var flags gadgetCapabilityFlags
		if _, err := parseFlagsFromArgs("test", []string{"--gadget-agents=" + value}, flags.register); err == nil {
			t.Fatalf("accepted invalid permission %q", value)
		}
	}
	var flags gadgetCapabilityFlags
	if got := flags.apply(nil); got != nil {
		t.Fatalf("absent permission flags should remain nil, got %#v", got)
	}
	// Equals-form flags must not steal following positional arguments.
	rest, err := parseFlagsFromArgs("test", []string{"--name=value", "id", "prompt"}, func(fs *flag.FlagSet) {
		fs.String("name", "", "")
	})
	if err != nil || !reflect.DeepEqual(rest, []string{"id", "prompt"}) {
		t.Fatalf("equals-form parsing: %v, %v", rest, err)
	}
}

func TestGadgetCapabilityDefaultsAndExplicitFalse(t *testing.T) {
	for _, data := range []string{`{}`, `{"gadget_capabilities":null}`} {
		got, err := sessionGadgetCapabilities(json.RawMessage(data))
		if err != nil || got != envelope.DefaultGadgetCapabilities() {
			t.Fatalf("legacy detail %s: %#v, %v", data, got, err)
		}
	}
	allFalse := &envelope.GadgetCapabilities{}
	cmd, err := buildCreateSessionData(&sessionParams{GadgetCapabilities: allFalse}, "new", "hello")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cmd)
	if err != nil {
		t.Fatal(err)
	}
	var decoded envelope.CreateSessionData
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.GadgetCapabilities == nil || *decoded.GadgetCapabilities != *allFalse {
		t.Fatalf("lost explicit false permissions: %s", raw)
	}
	cmd, err = buildCreateSessionData(&sessionParams{}, "new", "hello")
	if err != nil {
		t.Fatal(err)
	}
	if _, present := cmd["gadget_capabilities"]; present {
		t.Fatal("absent create permissions should be left to the daemon defaults")
	}
}

func TestGadgetCapabilityStorePersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "moneypenny.db")
	s, err := mpstore.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	const initial = `{"memory":false,"subagents":true,"agents":true,"traits":true,"scheduling":false}`
	if err := s.CreateSession(&mpstore.Session{SessionID: "session", GadgetCapabilities: initial}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSession("session")
	if err != nil || got.GadgetCapabilities != initial {
		t.Fatalf("create/get lost permissions: %#v, %v", got, err)
	}
	// Existing callers that omit the new argument must preserve permissions.
	name := "renamed"
	if err := s.UpdateSessionFields("session", &name, nil, nil, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	all, err := s.ListSessions()
	if err != nil || len(all) != 1 || all[0].GadgetCapabilities != initial {
		t.Fatalf("list/update lost permissions: %#v, %v", all, err)
	}
	replacement := `{"memory":false,"subagents":false,"agents":false,"scheduling":false}`
	if err := s.UpdateSessionFields("session", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, &replacement); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = mpstore.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	got, err = s.GetSession("session")
	if err != nil || got.GadgetCapabilities != replacement || got.Name != name {
		t.Fatalf("reopen lost settings: %#v, %v", got, err)
	}
	if err := s.CreateSession(&mpstore.Session{SessionID: "legacy"}); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetSession("legacy")
	if err != nil || got.GadgetCapabilities != "" {
		t.Fatalf("absent settings should retain default sentinel: %#v, %v", got, err)
	}
}

func TestGadgetCapabilityStoreMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	s, err := mpstore.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession(&mpstore.Session{SessionID: "legacy", Name: "unchanged"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE sessions DROP COLUMN gadget_capabilities"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = mpstore.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.GetSession("legacy")
	if err != nil || got == nil || got.Name != "unchanged" || got.GadgetCapabilities != "" {
		t.Fatalf("legacy session migration failed: %#v, %v", got, err)
	}
}

func TestGadgetCapabilitiesCommandForwarding(t *testing.T) {
	e := newHierarchyExecutor(t)
	writes := make(chan json.RawMessage, 16)
	creates := make(chan map[string]json.RawMessage, 16)
	const exportedHistory = `[{"id":0,"role":"user","content":"original","created_at":"2026-01-01T00:00:00Z"}]`
	const exportedMemory = `{"nodes":[{"path":"","body":"remember this","revision":1}],"claims":[]}`
	published := artifact.Metadata{ID: "artifact-id", Name: "report.md", Size: 6}
	staged := make(chan artifact.CopyChunk, 1)
	original := envelope.GadgetCapabilities{Memory: false, Subagents: true, Agents: true, Traits: true, Scheduling: false}
	serve := func(host string, in, out *os.File) {
		source := map[string]interface{}{
			"session_id": "source", "name": "source", "agent": "copilot",
			"path": ".", "yolo": true, "gadget_capabilities": original,
		}
		scanner := bufio.NewScanner(in)
		for scanner.Scan() {
			var command struct {
				Method string                     `json:"method"`
				Data   map[string]json.RawMessage `json:"data"`
			}
			if json.Unmarshal(scanner.Bytes(), &command) != nil {
				return
			}
			data := interface{}(map[string]interface{}{})
			switch command.Method {
			case "check_agents":
				data = envelope.CheckAgentsResponse{Agents: []envelope.AgentAvailability{
					{Name: "opencode", Found: host != "empty"},
					{Name: "claude", Found: host == "mp" || host == "claude-host"},
					{Name: "copilot", Found: host == "mp"},
				}}
			case "get_session":
				data = source
			case "update_session":
				if caps, ok := command.Data["gadget_capabilities"]; ok {
					source["gadget_capabilities"] = caps
				}
				writes <- command.Data["gadget_capabilities"]
			case "create_session", "create_session_with_history", "create_session_with_memory", "create_session_with_artifacts":
				if got := command.Data["imported_history"]; (command.Method == "create_session_with_history" && len(got) == 0) && string(command.Data["copy_history_from"]) != `"source"` {
					t.Errorf("local history copy did not name source: %s", command.Data["copy_history_from"])
				}
				creates <- command.Data
				writes <- command.Data["gadget_capabilities"]
				if command.Data["imported_memory"] != nil && command.Method != "create_session_with_memory" && command.Method != "create_session_with_artifacts" {
					t.Errorf("remote memory sent through %s", command.Method)
				}
			case "summarize_session":
				data = map[string]interface{}{"summary": "source summary", "turn_count": 1}
			case "export_conversation":
				data = json.RawMessage(exportedHistory)
			case "export_session_memory":
				data = json.RawMessage(exportedMemory)
			case "list_artifacts":
				data = []artifact.Metadata{published}
			case "read_artifact":
				data = artifact.Chunk{Artifact: published, Content: []byte("report")}
			case "stage_artifact_copy":
				raw, _ := json.Marshal(command.Data)
				var chunk artifact.CopyChunk
				if err := json.Unmarshal(raw, &chunk); err != nil {
					t.Errorf("could not decode staging request: %v", err)
				}
				staged <- chunk
			}
			raw, _ := json.Marshal(data)
			if err := json.NewEncoder(out).Encode(transport.Response{Status: envelope.StatusSuccess, Data: raw}); err != nil {
				return
			}
		}
	}
	addMoneypenny := func(name string) {
		t.Helper()
		dir := t.TempDir()
		openFIFO := func(name string) *os.File {
			path := filepath.Join(dir, name)
			if err := syscall.Mkfifo(path, 0600); err != nil {
				t.Fatal(err)
			}
			file, err := os.OpenFile(path, os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = file.Close() })
			return file
		}
		in, out := openFIFO("in"), openFIFO("out")
		t.Cleanup(func() { _, _ = in.WriteString("\n") })
		go serve(name, in, out)
		if err := e.store.AddMoneypenny(&store.Moneypenny{Name: name, Enabled: true, TransportType: store.TransportFIFO, FIFOIn: in.Name(), FIFOOut: out.Name()}); err != nil {
			t.Fatal(err)
		}
		if err := e.store.SetCachedModels(name, "copilot", []store.CachedModelEntry{{Name: "model", Value: "model"}}); err != nil {
			t.Fatal(err)
		}
	}
	addMoneypenny("mp")
	if err := e.store.TrackSession("source", "mp"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"parent-project", "selected-project"} {
		if err := e.store.CreateProject(&store.Project{ID: id, Name: id, Status: "active", Paths: "[]"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.store.SetSessionProject("source", "parent-project"); err != nil {
		t.Fatal(err)
	}
	check := func(resp *protocol.Response, want envelope.GadgetCapabilities) {
		t.Helper()
		if resp.Status != "ok" {
			t.Fatalf("command failed: %s", resp.Message)
		}
		select {
		case data := <-writes:
			var got envelope.GadgetCapabilities
			if err := json.Unmarshal(data, &got); err != nil || got != want {
				t.Fatalf("forwarded permissions %s, want %#v (err=%v)", data, want, err)
			}
		case <-time.After(time.Second):
			t.Fatal("permissions were not forwarded")
		}
	}
	check(e.CreateSession([]string{"-m", "mp", "--agent", "copilot", "--async", "--gadget-memory=false", "--gadget-traits=true", "hello"}),
		envelope.GadgetCapabilities{Subagents: true, Traits: true, Scheduling: true})
	<-creates
	subResponse := e.CreateSubSession([]string{"source", "--async", "--gadget-scheduling=false",
		"--nick", "child", "--env", "SETTING=value", "--compaction", "custom",
		"--compaction-threshold-tokens", "123456", "--yolo=false", "--project", "selected-project", "hello"})
	check(subResponse,
		envelope.GadgetCapabilities{Memory: true, Subagents: true})
	created := <-creates
	var child envelope.CreateSessionData
	raw, err := json.Marshal(created)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &child); err != nil {
		t.Fatal(err)
	}
	if child.Agent != "copilot" || child.Yolo || child.CompactionMode != "custom" || child.CompactionThresholdTokens == nil || *child.CompactionThresholdTokens != 123456 ||
		child.Environment["SETTING"] != "value" || !strings.Contains(child.SystemPrompt, "Your name is Child") {
		t.Fatalf("shared wizard options were not forwarded: %s", raw)
	}
	tracked, err := e.store.GetSessionByNick("child")
	if err != nil || tracked == nil || tracked.ParentSessionID != "source" || tracked.ProjectID != "selected-project" {
		t.Fatalf("subagent nickname/parent not retained: %+v, %v", tracked, err)
	}
	check(e.CreateSubSession([]string{"source", "--async", "--gadget-scheduling=false", "inherit"}),
		envelope.GadgetCapabilities{Memory: true, Subagents: true})
	inherited := <-creates
	if string(inherited["yolo"]) != "true" {
		t.Fatalf("omitted yolo flag did not inherit parent bypass: %s", inherited["yolo"])
	}
	var inheritedID string
	if err := json.Unmarshal(inherited["session_id"], &inheritedID); err != nil {
		t.Fatal(err)
	}
	inheritedSession, err := e.store.GetSession(inheritedID)
	if err != nil || inheritedSession == nil || inheritedSession.ProjectID != "parent-project" {
		t.Fatalf("omitted project did not inherit: %+v, %v", inheritedSession, err)
	}
	updated := original
	updated.Subagents = false
	check(e.UpdateSession([]string{"source", "--gadget-subagents=false"}), updated)
	shown := e.ShowSession([]string{"source"})
	if shown.Status != "ok" {
		t.Fatalf("show failed: %s", shown.Message)
	}
	var detail SessionShowResult
	if err := json.Unmarshal(shown.Data, &detail); err != nil || detail.GadgetCapabilities != updated {
		t.Fatalf("show lost permissions: %s, %v", shown.Data, err)
	}
	check(e.CopySession([]string{"source", "--async"}), updated)
	if humanCopy := <-creates; humanCopy["source_session_id"] != nil || humanCopy["source_name"] != nil {
		t.Fatalf("operator copy received agent attribution: %v", humanCopy)
	}
	copied := updated
	copied.Agents = false
	check(e.CopySession([]string{"source", "--async", "--gadget-agents=false", "--no-folder"}), copied)
	if scratch := <-creates; string(scratch["no_folder"]) != "true" || string(scratch["path"]) != `""` {
		t.Fatalf("scratch copy forwarded the wrong workspace: %v", scratch)
	}
	copied = updated
	copied.Traits = false
	check(e.CopySession([]string{"source", "--async", "--gadget-traits=false", "--copy-history", "--path", "/repo", "--worktree-folder", "jamy", "--worktree-branch", "features/jamy"}), copied)
	worktree := <-creates
	var workspace envelope.WorktreeData
	if err := json.Unmarshal(worktree["worktree"], &workspace); err != nil ||
		workspace != (envelope.WorktreeData{Repository: "/repo", Folder: "jamy", Branch: "features/jamy"}) ||
		string(worktree["path"]) != `""` || string(worktree["copy_history_from"]) != `"source"` {
		t.Fatalf("worktree and history copy forwarded the wrong data: %v, %v", worktree, err)
	}
	updated.Traits = false
	check(e.UpdateSession([]string{"source", "--gadget-traits=false"}), updated)
	updated.PeerConversations = true
	check(e.UpdateSession([]string{"source", "--gadget-peer-conversations=true"}), updated)
	revoked := e.UpdateSession([]string{"source", "--gadget-peer-conversations=false"})
	if revoked.Status != "ok" || !strings.Contains(string(<-writes), `"peer_conversations":false`) {
		t.Fatalf("peer conversation revocation was not sent explicitly: %+v", revoked)
	}
	updated.PeerConversations = false
	if resp := e.UpdateSession([]string{"source", "--gadget-agents=maybe"}); resp.Status != "error" || !strings.Contains(resp.Message, "true or false") {
		t.Fatalf("invalid boolean was accepted: %#v", resp)
	}

	addMoneypenny("other")
	t.Run("automatic agent selection uses the destination", func(t *testing.T) {
		addMoneypenny("claude-host")
		addMoneypenny("empty")
		for _, tc := range []struct {
			host, agent string
		}{{"claude-host", "claude"}, {"other", "opencode"}, {"empty", ""}} {
			resp := e.CreateSession([]string{"-m", tc.host, "--async", "hello"})
			if tc.agent == "" {
				if resp.Status != protocol.StatusError || !strings.Contains(resp.Message, "no supported agent installed") {
					t.Fatalf("%s: expected missing-agent error, got %+v", tc.host, resp)
				}
				continue
			}
			if resp.Status != protocol.StatusOK {
				t.Fatalf("%s: create failed: %s", tc.host, resp.Message)
			}
			<-writes
			if got := string((<-creates)["agent"]); got != strconv.Quote(tc.agent) {
				t.Fatalf("%s: selected agent %s, want %s", tc.host, got, tc.agent)
			}
		}
	})
	check(e.CopySession([]string{"source", "--async", "-m", "other", "--copy-history"}), updated)
	remote := <-creates
	if string(remote["imported_history"]) != exportedHistory || string(remote["imported_memory"]) != exportedMemory ||
		remote["copy_history_from"] != nil || remote["copy_memory_from"] != nil {
		t.Fatalf("wrong remote transfer payload: %v", remote)
	}
	var remoteID string
	if err := json.Unmarshal(remote["session_id"], &remoteID); err != nil {
		t.Fatal(err)
	}
	trackedRemote, err := e.store.GetSession(remoteID)
	if err != nil || trackedRemote == nil || trackedRemote.MoneypennyName != "other" {
		t.Fatalf("duplicate not tracked on destination: %+v, %v", trackedRemote, err)
	}
	updated.Hem = true
	check(e.UpdateSession([]string{"source", "--gadget-hem=true"}), updated)
	if err := e.store.TrackSession("caller", "mp"); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetSessionNick("caller", "ian"); err != nil {
		t.Fatal(err)
	}
	check(gadgetRouteRequest(t, e, "caller", "hem.command", map[string]any{
		"args": []string{"copy", "session", "source", "--async", "-m", "other", "--copy-artifacts"},
	}), updated)
	remote = <-creates
	if string(remote["source_session_id"]) != `"caller"` || string(remote["source_name"]) != `"ian"` {
		t.Fatalf("gadget copy was not attributed to the caller: %v", remote)
	}
	if string(remote["imported_memory"]) != exportedMemory || remote["imported_history"] != nil || string(remote["copied_artifacts"]) != `["artifact-id"]` {
		t.Fatalf("remote artifact and memory copy should not depend on history: %v", remote)
	}
	select {
	case chunk := <-staged:
		if chunk.Artifact != published || string(chunk.Content) != "report" || string(remote["session_id"]) != `"`+chunk.SessionID+`"` {
			t.Fatalf("copy forwarded wrong artifact or destination: %+v", chunk)
		}
	default:
		t.Fatal("artifact was not staged before create")
	}
}
