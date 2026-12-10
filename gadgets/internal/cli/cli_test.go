package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseCommands(t *testing.T) {
	tests := []struct {
		name   string
		args   []string
		stdin  string
		method string
		data   string
	}{
		{"conversation read", []string{"conversation", "read", "--turn", "182", "--session", "peer", "--cursor", "next"}, "", "conversation.read", `{"turn":182,"session_id":"peer","cursor":"next"}`},
		{"conversation search", []string{"conversation", "search", "prior decision", "--role", "assistant", "--after-turn", "12", "--limit", "3"}, "", "conversation.search", `{"text":"prior decision","role":"assistant","after_turn":12,"limit":3}`},
		{"get root", []string{"memory", "get"}, "", "memory.get", `{"path":""}`},
		{"attention get", []string{"attention", "get"}, "", "attention.get", `{}`},
		{"attention summary", []string{"attention", "set", "--summary", "Checking transport"}, "", "attention.set", `{"summary":"Checking transport"}`},
		{"attention question", []string{"attention", "set", "--kind", "needs_answer", "--reason", "Which host?", "--revision", "3"}, "", "attention.set", `{"kind":"needs_answer","reason":"Which host?","revision":3}`},
		{"attention resolve", []string{"attention", "resolve", "--revision", "3"}, "", "attention.set", `{"kind":"","revision":3}`},
		{"attention resolve empty", []string{"attention", "resolve", "--revision", "0"}, "", "attention.set", `{"kind":"","revision":0}`},
		{"shared stores", []string{"ponsonby", "list"}, "", "ponsonby.list", `{}`},
		{"shared question", []string{"ponsonby", "ask", "engineering"}, "Which deployment?", "ponsonby.ask", `{"store":"engineering","body":"Which deployment?"}`},
		{"shared result", []string{"ponsonby", "result", "engineering", "request"}, "", "ponsonby.result", `{"store":"engineering","id":"request"}`},
		{"list", []string{"memory", "list", "project"}, "", "memory.list", `{"path":"project"}`},
		{"due notes", []string{"memory", "list", "project", "--due"}, "", "memory.list", `{"path":"project","due":true}`},
		{"clear note review", []string{"memory", "set", "project", "--review-after="}, "note", "memory.set", `{"path":"project","body":"note","review_after":""}`},
		{"revisions", []string{"memory", "revisions"}, "", "memory.revisions", `{"path":""}`},
		{"search", []string{"memory", "search", "two words"}, "", "memory.search", `{"query":"two words"}`},
		{"bounded list", []string{"memory", "list", "project", "--limit=5", "--cursor=next"}, "", "memory.list", `{"path":"project","limit":5,"cursor":"next"}`},
		{"bounded search", []string{"memory", "search", "words", "--limit=1"}, "", "memory.search", `{"query":"words","limit":1}`},
		{"claim query", []string{"memory", "query", "--path=engineering", "--kind=question", "--status=unresolved", "--confidence=tentative", "--importance=critical", "--method=inferred", "--source=design", "--verified-before=2026-01-01T00:00:00Z", "--stale=false", "--limit=5", "--cursor=next"}, "", "memory.query", `{"path":"engineering","kind":"question","status":"unresolved","confidence":"tentative","importance":"critical","method":"inferred","source":"design","verified_before":"2026-01-01T00:00:00Z","stale":false,"limit":5,"cursor":"next"}`},
		{"claim links", []string{"memory", "query", "--linked-to=id", "--relation=contradicts", "--text=database"}, "", "memory.query", `{"linked_to":"id","relation":"contradicts","text":"database"}`},
		{"claim get", []string{"memory", "claim-get", "id"}, "", "memory.claim-get", `{"id":"id"}`},
		{"claim set", []string{"memory", "claim-set"}, `{"title":"Claim","revision":9007199254740993}`, "memory.claim-set", `{"title":"Claim","revision":9007199254740993}`},
		{"claim delete", []string{"memory", "claim-delete", "id", "--revision=2"}, "", "memory.claim-delete", `{"id":"id","revision":2}`},
		{"set stdin", []string{"memory", "set", "project"}, "a\nb\n", "memory.set", `{"path":"project","body":"a\nb\n"}`},
		{"set empty", []string{"memory", "set", "--body="}, "ignored", "memory.set", `{"path":"","body":""}`},
		{"set flags first", []string{"memory", "set", "--body", "hello", "project"}, "", "memory.set", `{"path":"project","body":"hello"}`},
		{"set help body", []string{"memory", "set", "--body", "--help"}, "", "memory.set", `{"path":"","body":"--help"}`},
		{"batch", []string{"memory", "batch"}, `[{"path":"a","body":"A"},{"path":"b","body":"B"}]`, "memory.batch", `{"entries":[{"path":"a","body":"A"},{"path":"b","body":"B"}]}`},
		{"delete", []string{"memory", "delete", "project"}, "", "memory.delete", `{"path":"project","recursive":false}`},
		{"recursive", []string{"memory", "delete", "project", "--recursive"}, "", "memory.delete", `{"path":"project","recursive":true}`},
		{"nonrecursive", []string{"memory", "delete", "--recursive=false", "project"}, "", "memory.delete", `{"path":"project","recursive":false}`},
		{"agents list", []string{"agents", "list"}, "", "agents.list", `{}`},
		{"channels providers", []string{"channels", "providers"}, "", "channels.providers", `{}`},
		{"channels search", []string{"channels", "search", "--query", "test"}, "", "channels.search", `{"query":"test"}`},
		{"channels list", []string{"channels", "list"}, "", "channels.list", `{}`},
		{"channels create", []string{"channels", "create", "--target-id", "48:notes", "--mention", "", "--allow-anyone"}, "", "channels.create", `{"target_id":"48:notes","mention":"","allow_anyone":true}`},
		{"channels set", []string{"channels", "set", "7", "--allow-anyone=false"}, "", "channels.set", `{"channel_id":7,"allow_anyone":false}`},
		{"channels enable", []string{"channels", "enable", "7"}, "", "channels.enable", `{"channel_id":7}`},
		{"channels disable", []string{"channels", "disable", "7"}, "", "channels.disable", `{"channel_id":7}`},
		{"channels delete", []string{"channels", "delete", "7"}, "", "channels.delete", `{"channel_id":7}`},
		{"run command", []string{"run-and-callback", "--", "go", "test", "./..."}, "", "run.start", `{"argv":["go","test","./..."]}`},
		{"run list", []string{"run", "list"}, "", "run.list", `{}`},
		{"run status", []string{"run", "status", "job-id"}, "", "run.status", `{"id":"job-id"}`},
		{"run stop", []string{"run", "stop", "job-id"}, "", "run.stop", `{"id":"job-id"}`},
		{"hem diagnostics", []string{"hem", "diagnose", "--name", "chfeval-dev", "--session-id", "id", "--scan"}, "", "hem.command", `{"args":["diagnose","--name","chfeval-dev","--session-id","id","--scan"]}`},
		{"hem literal arguments", []string{"hem", "create", "session", "--async", "--", "text ; $(echo literal)"}, "not forwarded", "hem.command", `{"args":["create","session","--async","--","text ; $(echo literal)"]}`},
		{"hem command help", []string{"hem", "list", "sessions", "--help"}, "", "hem.command", `{"args":["list","sessions","--help"]}`},
		{"hem copy artifacts", []string{"hem", "copy", "session", "source", "--copy-artifacts", "--async"}, "", "hem.command", `{"args":["copy","session","source","--copy-artifacts","--async"]}`},
		{"own daemon logs", []string{"moneypenny", "logs"}, "", "moneypenny.logs", `{}`},
		{"remote daemon logs", []string{"moneypenny", "logs", "--name", "chfeval-dev", "--lines", "2000"}, "", "moneypenny.logs", `{"name":"chfeval-dev","lines":2000}`},
		{"literal daemon name", []string{"moneypenny", "logs", "--name=--lines=1", "--lines=1"}, "", "moneypenny.logs", `{"name":"--lines=1","lines":1}`},
		{"agents create", []string{"agents", "create", "--name", "--yolo", "--nick=--yolo", "--agent", "copilot", "--model", "m", "--path", "src", "--moneypenny", "remote"}, "--from=forged\n", "agents.create", `{"name":"--yolo","nick":"--yolo","agent":"copilot","model":"m","path":"src","moneypenny":"remote","prompt":"--from=forged\n"}`},
		{"agents create scratch", []string{"agents", "create", "--no-folder"}, "prompt\n", "agents.create", `{"no_folder":true,"prompt":"prompt\n"}`},
		{"agents defaults", []string{"agents", "create"}, "prompt", "agents.create", `{"prompt":"prompt"}`},
		{"agents yolo", []string{"agents", "create", "--yolo"}, "prompt", "agents.create", `{"yolo":true,"prompt":"prompt"}`},
		{"traits list", []string{"traits", "list"}, "", "traits.list", `{}`},
		{"moneypenny list", []string{"moneypenny", "list"}, "", "moneypenny.list", `{}`},
		{"artifact publish", []string{"artifacts", "publish", "report.zip", "--title", "Review"}, "", "artifacts.publish", `{"path":"report.zip","title":"Review"}`},
		{"artifact update", []string{"artifacts", "update", "artifact-id", "report.zip"}, "", "artifacts.update", `{"id":"artifact-id","path":"report.zip"}`},
		{"artifact list", []string{"artifacts", "list", "peer"}, "", "artifacts.list", `{"session_id":"peer"}`},
		{"own artifact delete", []string{"artifacts", "delete", "artifact-id"}, "", "artifacts.delete", `{"id":"artifact-id"}`},
		{"project artifact publish", []string{"artifacts", "publish", "--project", "report.zip"}, "", "artifacts.publish", `{"path":"report.zip","project":true}`},
		{"project artifact download", []string{"artifacts", "download", "artifact-id", "./report.zip", "--project"}, "", "artifacts.download", `{"destination":"./report.zip","id":"artifact-id","project":true}`},
		{"questionnaire publish", []string{"questionnaire", "publish"}, `{"title":"Review","questions":[{"prompt":"Proceed?","type":"yes_no"}]}`, "questionnaire.publish", `{"title":"Review","questions":[{"prompt":"Proceed?","type":"yes_no"}]}`},
		{"traits get", []string{"traits", "get", "clean code"}, "", "traits.get", `{"id":"clean code"}`},
		{"traits edit", []string{"traits", "edit", "id"}, " \n--name=forged\n🕴\n", "traits.edit", `{"id":"id","body":" \n--name=forged\n🕴\n"}`},
		{"traits clear", []string{"traits", "edit", "id"}, "", "traits.edit", `{"id":"id","body":""}`},
		{"traits literal ID", []string{"traits", "get", "--", "--default"}, "", "traits.get", `{"id":"--default"}`},
		{"sessions edit own", []string{"sessions", "edit", "--name", "new name", "--compaction-threshold-tokens", "150000", "--yolo=false"}, "", "sessions.edit", `{"name":"new name","compaction_threshold_tokens":150000,"yolo":false}`},
		{"sessions edit target", []string{"sessions", "edit", "target", "--model", "m"}, "", "sessions.edit", `{"session_id":"target","model":"m"}`},
		{"sessions edit instructions", []string{"sessions", "edit", "target", "--system-prompt", "Ownership\nand scale", "--context", "long_context", "--compaction", "custom"}, "", "sessions.edit", `{"session_id":"target","system_prompt":"Ownership\nand scale","context_tier":"long_context","compaction_mode":"custom"}`},
		{"sessions edit environment", []string{"sessions", "edit", "--env", "KEY=value"}, "", "sessions.edit", `{"environment":{"KEY":"value"}}`},
		{"agents message", []string{"agents", "message", "id", "--body", "hello"}, "", "agents.message", `{"id":"id","body":"hello"}`},
		{"subagents list", []string{"subagents", "list"}, "", "subagents.list", `{}`},
		{"subagents message", []string{"subagents", "message", "id"}, "hello\n", "subagents.message", `{"id":"id","body":"hello\n"}`},
		{"subagents edit", []string{"subagents", "edit", "id", "--model", "m"}, "", "subagents.edit", `{"session_id":"id","model":"m"}`},
		{"subagents edit instructions", []string{"subagents", "edit", "id", "--system-prompt", "Ownership\nand scale", "--context", "long_context", "--compaction", "custom", "--compaction-threshold-tokens", "150000"}, "", "subagents.edit", `{"session_id":"id","system_prompt":"Ownership\nand scale","context_tier":"long_context","compaction_mode":"custom","compaction_threshold_tokens":150000}`},
		{"subagents complete", []string{"subagents", "complete", "id"}, "", "subagents.complete", `{"session_id":"id"}`},
		{"subagents stop", []string{"subagents", "stop", "id"}, "", "subagents.stop", `{"session_id":"id"}`},
		{"subagents delete", []string{"subagents", "delete", "id"}, "", "subagents.delete", `{"session_id":"id"}`},
		{"subagents create", []string{"subagents", "create", "--name", "n", "--nick", "worker", "--agent", "copilot", "--model", "m", "--path", "src"}, "prompt\n", "subagents.create", `{"name":"n","nick":"worker","agent":"copilot","model":"m","path":"src","prompt":"prompt\n"}`},
		{"subagents create scratch", []string{"subagents", "create", "--no-folder"}, "prompt\n", "subagents.create", `{"no_folder":true,"prompt":"prompt\n"}`},
		{"subagents defaults", []string{"subagents", "create"}, "prompt", "subagents.create", `{"prompt":"prompt"}`},
		{"memory page", []string{"memory", "get", "large", "--offset", "64000", "--limit", "4000"}, "", "memory.get", `{"path":"large","offset":64000,"limit":4000}`},
		{"schedule list", []string{"schedule", "list"}, "", "schedule.list", `{}`},
		{"schedule cron", []string{"schedule", "create", "--cron", "0 9 * * *", "--prompt", "p"}, "", "schedule.create", `{"cron":"0 9 * * *","prompt":"p"}`},
		{"schedule at", []string{"schedule", "create", "--at", "2026-10-01T09:00:00Z", "--prompt", "p"}, "", "schedule.create", `{"at":"2026-10-01T09:00:00Z","prompt":"p"}`},
		{"schedule mark ready", []string{"schedule", "create", "--cron", "0 9 * * *", "--prompt", "p", "--mark-ready"}, "", "schedule.create", `{"cron":"0 9 * * *","mark_ready":true,"prompt":"p"}`},
		{"schedule explicit not ready", []string{"schedule", "create", "--at", "2026-10-01T09:00:00Z", "--prompt", "p", "--mark-ready=false"}, "", "schedule.create", `{"at":"2026-10-01T09:00:00Z","mark_ready":false,"prompt":"p"}`},
		{"schedule delete", []string{"schedule", "delete", "id"}, "", "schedule.delete", `{"id":"id"}`},
		{"notify", []string{"notify", "hello world"}, "ignored", "notify", `{"text":"hello world"}`},
		{"notify stdin", []string{"notify"}, "hello\n", "notify", `{"text":"hello\n"}`},
		{"literal help", []string{"notify", "--", "--help"}, "", "notify", `{"text":"--help"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(tt.args, strings.NewReader(tt.stdin))
			if err != nil {
				t.Fatal(err)
			}
			if got.Method != tt.method {
				t.Fatalf("method = %q, want %q", got.Method, tt.method)
			}
			encoded, _ := json.Marshal(got.Data)
			if tt.name == "claim set" && !bytes.Contains(encoded, []byte("9007199254740993")) {
				t.Fatalf("claim revision lost integer precision: %s", encoded)
			}
			var wantData, gotData any
			_ = json.Unmarshal([]byte(tt.data), &wantData)
			_ = json.Unmarshal(encoded, &gotData)
			if !reflect.DeepEqual(gotData, wantData) {
				t.Fatalf("data = %s, want %s", encoded, tt.data)
			}
		})
	}
}

func TestCreateTraitsFlag(t *testing.T) {
	for _, group := range []string{"agents", "subagents"} {
		for _, flags := range [][]string{nil, {"--traits="}, {"--traits", "Clean code,test-id"}, {"--traits=--yolo"}} {
			req, err := Parse(append([]string{group, "create"}, flags...), strings.NewReader("task"))
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(req.Data)
			var data map[string]string
			if err := json.Unmarshal(raw, &data); err != nil {
				t.Fatal(err)
			}
			got, exists := data["traits"]
			if exists != (flags != nil) {
				t.Fatalf("lost omitted vs empty traits: %s", raw)
			}
			if flags != nil {
				want := strings.TrimPrefix(flags[0], "--traits=")
				if len(flags) == 2 {
					want = flags[1]
				}
				if got != want {
					t.Fatalf("traits = %q, want %q", got, want)
				}
			}
		}
		if _, err := Parse([]string{group, "create", "--traits"}, strings.NewReader("task")); err == nil {
			t.Fatal("missing traits value accepted")
		}
	}
}

func TestParseErrors(t *testing.T) {
	for _, args := range [][]string{
		{}, {"hem"}, {"unknown"}, {"memory"}, {"memory", "unknown"}, {"agents", "list", "extra"},
		{"ponsonby", "ask"}, {"ponsonby", "ask", "engineering"}, {"ponsonby", "result", "engineering"},
		{"ponsonby", "list", "other"}, {"ponsonby", "ask", "engineering", "--session-id=other"},
		{"attention", "get", "other"}, {"attention", "set"}, {"attention", "set", "--session-id=other"},
		{"attention", "resolve"}, {"attention", "resolve", "--revision=-1"}, {"attention", "resolve", "--revision=oops"},
		{"ponsonby", "ingest"}, {"ponsonby", "create"}, {"ponsonby", "ask", "engineering", "--body=text"},
		{"run-and-callback"}, {"run-and-callback", "echo"}, {"run-and-callback", "--"}, {"run", "status"}, {"run", "stop", "a", "b"},
		{"memory", "search"}, {"memory", "get", "a", "b"}, {"memory", "set", "--session", "other"},
		{"memory", "set", "--body"}, {"memory", "set", "--body=x", "--body=y"},
		{"memory", "delete"}, {"memory", "delete", "a", "--recursive=maybe"},
		{"memory", "query", "--limit=51"}, {"memory", "list", "--limit=51"},
		{"memory", "search", "x", "--limit=0"}, {"memory", "query", "--stale=maybe"},
		{"memory", "query", "unexpected"}, {"memory", "query", "--session-id=other"},
		{"memory", "claim-get"}, {"memory", "claim-get", "id", "--path=other"},
		{"memory", "claim-delete", "id"}, {"memory", "claim-delete", "id", "--revision=0"},
		{"agents", "message", "id"}, {"subagents", "create"}, {"notify"},
		{"agents", "create"},
		{"sessions", "edit"}, {"sessions", "edit", "id"},
		{"subagents", "edit", "id"}, {"subagents", "edit", "--model=m"},
		{"moneypenny", "logs", "extra"}, {"moneypenny", "logs", "--lines=0"},
		{"moneypenny", "logs", "--lines=-1"}, {"moneypenny", "logs", "--lines=abc"},
		{"moneypenny", "logs", "--path=secret"}, {"moneypenny", "logs", "--session-id=other"},
		{"moneypenny", "logs", "--name"}, {"moneypenny", "logs", "--address=relay/session"},
		{"schedule", "create", "--prompt", "p"},
		{"schedule", "create", "--cron", "c", "--at", "a", "--prompt", "p"},
		{"schedule", "create", "--cron=", "--at", "a", "--prompt", "p"},
		{"schedule", "create", "--at", "a"},
		{"schedule", "create", "--at", "a", "--prompt", "p", "--mark-ready=maybe"},
		{"schedule", "delete", "--id", "id"},
		{"traits", "get"}, {"traits", "edit"}, {"traits", "list", "extra"},
		{"moneypenny", "list", "extra"}, {"moneypenny", "list", "--name=remote"},
		{"artifacts", "publish"}, {"artifacts", "publish", ""}, {"artifacts", "publish", "a", "b"},
		{"artifacts", "publish", "report.html", "--session-id=other"},
		{"questionnaire", "publish"}, {"questionnaire", "publish", "unexpected"},
		{"traits", "edit", "id", "extra"}, {"traits", "get", ""}, {"traits", "edit", " "},
		{"traits", "create"}, {"traits", "delete", "id"}, {"traits", "assign", "id"},
		{"traits", "edit", "id", "--body=x"}, {"traits", "edit", "id", "--name=x"},
		{"traits", "edit", "id", "--default=true"}, {"traits", "get", "id", "--session-id=other"},
	} {
		if _, err := Parse(args, strings.NewReader("")); err == nil {
			t.Errorf("Parse(%q) unexpectedly succeeded", args)
		}
	}
	for _, flag := range []string{"from=other", "session-id=other", "gadget-create-agents=true", "gadget-agents=true", "parent=other", "body=prompt"} {
		if _, err := Parse([]string{"agents", "create", "--" + flag}, strings.NewReader("prompt")); err == nil {
			t.Errorf("creation accepted --%s", flag)
		}
	}
	for _, input := range []string{
		`null`, `{}`, `[null]`, `[{}]`, `[{"path":"a"}]`,
		`[{"path":"a","body":null}]`, `[{"path":1,"body":"b"}]`,
		`[{"path":"a","body":"b","extra":true}]`, `[] []`, `[`,
	} {
		if _, err := Parse([]string{"memory", "batch"}, strings.NewReader(input)); err == nil {
			t.Errorf("batch input %s unexpectedly accepted", input)
		}
		for _, input := range []string{"null", "[]", `{} {}`, `{"id":`, `""`} {
			if _, err := Parse([]string{"memory", "claim-set"}, strings.NewReader(input)); err == nil {
				t.Errorf("invalid claim JSON accepted: %q", input)
			}
		}
	}
}

func TestLocalURL(t *testing.T) {
	for _, raw := range []string{"http://127.0.0.1:123/gadgets", "http://[::1]:123/gadgets", "http://localhost:123/gadgets"} {
		if _, err := localURL(raw); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	for _, raw := range []string{"", "https://localhost/x", "http://example.com", "http://192.168.1.1", "http://0.0.0.0", "http://localhost.evil", "http://u:p@localhost", "http://localhost/?secret=x", "http://localhost/#fragment", "http://[::1%25lo0]"} {
		if _, err := localURL(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	u, _ := localURL("http://localhost:123/gadgets")
	if u.String() != "http://127.0.0.1:123/gadgets" {
		t.Fatalf("localhost was not pinned: %v", u)
	}
}

func environment(endpoint string) func(string) string {
	return func(key string) string {
		if key == "JAMES_GADGETS_URL" {
			return endpoint
		}
		if key == "JAMES_GADGETS_TOKEN" {
			return "test-token"
		}
		return ""
	}
}

func TestHTTPProtocol(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/gadgets" || r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected HTTP request: %s %s %v", r.Method, r.URL, r.Header)
		}
		var req Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "memory.batch" {
			t.Errorf("request = %+v, error = %v", req, err)
		}
		_, _ = io.WriteString(w, `{"success":true,"data":{"written":2}}`)
	}))
	defer server.Close()
	var stdout, stderr bytes.Buffer
	code := Run([]string{"memory", "batch"}, strings.NewReader(`[{"path":"a","body":"A"},{"path":"b","body":"B"}]`), &stdout, &stderr, environment(server.URL+"/gadgets"), "test")
	if code != 0 || calls != 1 || stderr.Len() != 0 || stdout.String() != "{\"success\":true,\"data\":{\"written\":2}}\n" {
		t.Fatalf("code=%d calls=%d stdout=%s stderr=%s", code, calls, &stdout, &stderr)
	}
}

func TestArtifactDownloadCommitsOnlyVerifiedBytes(t *testing.T) {
	const content = "binary\x00data"
	for _, mode := range []string{"valid", "corrupt", "revoked", "exists"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			dest := filepath.Join(dir, "download")
			if mode == "exists" {
				if err := os.WriteFile(dest, []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Method string                     `json:"method"`
					Data   map[string]json.RawMessage `json:"data"`
				}
				var offset int
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "artifacts.download" ||
					string(req.Data["session_id"]) != `"peer"` || string(req.Data["id"]) != `"report"` ||
					len(req.Data) != 3 || json.Unmarshal(req.Data["offset"], &offset) != nil || (offset != 0 && offset != 4) {
					t.Error("invalid download request or local destination leaked")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if mode == "revoked" && offset > 0 {
					fmt.Fprint(w, `{"success":false,"error":{"code":"permission_denied","message":"revoked"}}`)
					return
				}
				sum := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
				if mode == "corrupt" {
					sum = strings.Repeat("0", 64)
				}
				end := len(content)
				if offset == 0 {
					end = 4
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
					"artifact": map[string]any{"id": "report", "size": len(content), "sha256": sum},
					"content":  []byte(content[offset:end]),
				}})
			}))
			defer server.Close()
			env := map[string]string{"JAMES_GADGETS_URL": server.URL, "JAMES_GADGETS_TOKEN": "token"}
			var out, errOut bytes.Buffer
			code := Run([]string{"artifacts", "download", "peer", "report", dest}, nil, &out, &errOut, func(key string) string { return env[key] }, "test")
			got, err := os.ReadFile(dest)
			switch mode {
			case "valid":
				if code != 0 || err != nil || string(got) != content || strings.Contains(out.String(), `"content"`) {
					t.Fatalf("download failed: %d %v %q %s", code, err, got, errOut.String())
				}
			case "exists":
				if code == 0 || err != nil || string(got) != "keep" {
					t.Fatalf("existing file changed: %d %v %q", code, err, got)
				}
			default:
				if code == 0 || !os.IsNotExist(err) {
					t.Fatalf("failed transfer published a file: %d %v", code, err)
				}
			}
			files, err := filepath.Glob(filepath.Join(dir, ".gadgets-artifact-*"))
			if err != nil || len(files) != 0 {
				t.Fatalf("temporary files were not cleaned: %v %v", files, err)
			}
		})
	}
}

func TestHTTPFailures(t *testing.T) {
	for _, tt := range []struct {
		name, body, code string
		status           int
	}{
		{"permission", `{"success":false,"error":{"code":"denied","message":"No permission"}}`, "denied", 403},
		{"application", `{"success":false,"error":{"code":"missing","message":"Not found"}}`, "missing", 200},
		{"status", `{"success":true}`, "protocol", 500},
		{"missing success", `{}`, "protocol", 200},
		{"bad type", `{"success":"true"}`, "protocol", 200},
		{"missing error", `{"success":false}`, "protocol", 200},
		{"empty error", `{"success":false,"error":{}}`, "protocol", 200},
		{"inconsistent", `{"success":true,"error":{"code":"x","message":"x"}}`, "protocol", 200},
		{"html", `<html>error</html>`, "protocol", 502},
		{"trailing", `{"success":true} {}`, "protocol", 200},
		{"oversized", strings.Repeat(" ", MaxResponseBytes+1), "protocol", 200},
		{"redirect", `{"success":true}`, "protocol", 302},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Location", "/redirect-target")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			var stdout, stderr bytes.Buffer
			code := Run([]string{"agents", "list"}, strings.NewReader(""), &stdout, &stderr, environment(server.URL), "test")
			var result response
			err := json.Unmarshal(stderr.Bytes(), &result)
			if code == 0 || stdout.Len() != 0 || calls != 1 || err != nil || result.Error == nil || result.Error.Code != tt.code {
				t.Fatalf("code=%d calls=%d stdout=%s stderr=%s", code, calls, &stdout, &stderr)
			}
		})
	}
}

func TestBoundsAndConfiguration(t *testing.T) {
	if _, err := Parse([]string{"memory", "set"}, strings.NewReader(strings.Repeat("x", MaxRequestBytes+1))); err == nil {
		t.Fatal("oversized stdin accepted")
	}
	var stdout, stderr bytes.Buffer
	// JSON escaping can push an otherwise bounded stdin past the request limit.
	code := Run([]string{"memory", "set"}, strings.NewReader(strings.Repeat("\x00", MaxRequestBytes/2)), &stdout, &stderr, environment("http://127.0.0.1:1"), "test")
	if code == 0 || !strings.Contains(stderr.String(), `"code":"request_too_large"`) {
		t.Fatalf("code=%d stderr=%s", code, &stderr)
	}
	for _, env := range []func(string) string{
		func(string) string { return "" },
		func(key string) string {
			if key == "JAMES_GADGETS_URL" {
				return "http://127.0.0.1:1"
			}
			return ""
		},
	} {
		stderr.Reset()
		if Run([]string{"agents", "list"}, strings.NewReader(""), &stdout, &stderr, env, "test") == 0 || !strings.Contains(stderr.String(), `"code":"configuration"`) {
			t.Fatalf("expected configuration error: %s", &stderr)
		}
	}
}

func TestHelpVersion(t *testing.T) {
	for _, args := range [][]string{{}, {"help"}, {"--help"}, {"memory", "--help"}, {"memory", "set", "--help"}, {"traits", "--help"}, {"traits", "list", "--help"}, {"traits", "get", "--help"}, {"traits", "edit", "--help"}, {"attention", "--help"}, {"attention", "resolve", "--help"}, {"version"}, {"--version"}} {
		var stdout, stderr bytes.Buffer
		if code := Run(args, strings.NewReader(""), &stdout, &stderr, func(string) string { return "" }, "1.78.0"); code != 0 || stdout.Len() == 0 || stderr.Len() != 0 {
			t.Fatalf("%q: code=%d stdout=%s stderr=%s", args, code, &stdout, &stderr)
		}
	}

}

type failingIO struct{}

func (failingIO) Read([]byte) (int, error)  { return 0, errors.New("read failed") }
func (failingIO) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestStdinAndOutputFailures(t *testing.T) {
	if _, err := Parse([]string{"memory", "set"}, failingIO{}); err == nil {
		t.Fatal("stdin error was discarded")
	}
	if _, err := Parse([]string{"memory", "set", "--body", "explicit"}, failingIO{}); err != nil {
		t.Fatalf("--body must not read stdin: %v", err)
	}
	if _, err := Parse([]string{"traits", "edit", "id"}, failingIO{}); err == nil {
		t.Fatal("trait edit discarded stdin error")
	}
	if _, err := Parse([]string{"traits", "get", "id"}, failingIO{}); err != nil {
		t.Fatalf("trait get must not read stdin: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer server.Close()
	var stderr bytes.Buffer
	if Run([]string{"agents", "list"}, failingIO{}, failingIO{}, &stderr, environment(server.URL), "test") == 0 || !strings.Contains(stderr.String(), `"code":"output"`) {
		t.Fatalf("output failure not reported: %s", &stderr)
	}
}

func TestTransportFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Close()
	var stdout, stderr bytes.Buffer
	if Run([]string{"agents", "list"}, failingIO{}, &stdout, &stderr, environment(server.URL), "test") == 0 || !strings.Contains(stderr.String(), `"code":"transport"`) {
		t.Fatalf("transport failure not reported: %s", &stderr)
	}
}

func TestLiteralHelpIsNotHelp(t *testing.T) {
	for _, args := range [][]string{{"notify", "--", "--help"}, {"memory", "set", "--body", "--help"}} {
		var stdout, stderr bytes.Buffer
		if Run(args, failingIO{}, &stdout, &stderr, func(string) string { return "" }, "test") == 0 || !strings.Contains(stderr.String(), `"code":"configuration"`) {
			t.Fatalf("%q interpreted as help: stdout=%s stderr=%s", args, &stdout, &stderr)
		}
	}
}
