package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeCopilotCmd returns an *exec.Cmd that emits the given JSONL fixture on
// stdout (via `cat`), mimicking a copilot --stream process.
func fakeCopilotCmd(t *testing.T, jsonl string) *exec.Cmd {
	t.Helper()
	dir := t.TempDir()
	fixture := filepath.Join(dir, "events.jsonl")
	if err := os.WriteFile(fixture, []byte(jsonl), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return exec.Command("cat", fixture)
}

func fakeCopilotExitCmd(t *testing.T, jsonl string, exitCode int) *exec.Cmd {
	t.Helper()
	dir := t.TempDir()
	fixture := filepath.Join(dir, "events.jsonl")
	if err := os.WriteFile(fixture, []byte(jsonl), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return exec.Command("sh", "-c", `cat "$1"; exit "$2"`, "sh", fixture, fmt.Sprint(exitCode))
}

func newTestRunner(persist PersistentActivityFunc) *Runner {
	r := New(log.New(io.Discard, "", 0))
	r.onPersistentActivity = persist
	return r
}

func TestBoundedBufferRetainsOnlyDiagnosticTail(t *testing.T) {
	b := newBoundedBuffer(8)
	if _, err := b.Write([]byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "23456789" {
		t.Fatalf("bounded buffer = %q, want diagnostic tail", got)
	}
	if got := b.Len(); got != 8 {
		t.Fatalf("bounded buffer length = %d, want 8", got)
	}
}

func TestActivityBufferBoundsSummarySize(t *testing.T) {
	b := newActivityBuffer(1)
	b.add(ActivityEvent{Type: "text", Summary: strings.Repeat("x", maxActivitySummaryBytes+100)})
	events := b.snapshot()
	if len(events) != 1 || len(events[0].Summary) != maxActivitySummaryBytes {
		t.Fatalf("activity summary length = %d, want %d", len(events[0].Summary), maxActivitySummaryBytes)
	}
	if !strings.HasSuffix(events[0].Summary, "...") {
		t.Fatal("bounded activity summary should indicate truncation")
	}
}

func TestCopilotToolOutputSummaryFormatsGadgetEnvelopes(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "memory read",
			output: `{"success":true,"data":{"path":"native-slow-read","body":"large content"}}`,
			want:   "Read memory: native-slow-read",
		},
		{
			name:   "agent list",
			output: `{"success":true,"data":{"agents":[{"name":"one"},{"name":"two"}]}}`,
			want:   "Listed 2 agents",
		},
		{
			name:   "failure",
			output: `{"success":false,"error":"permission denied"}`,
			want:   "Tool failed: permission denied",
		},
		{
			name:   "ordinary json is preserved",
			output: `{"count":2}`,
			want:   `{"count":2}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := copilotToolOutputSummary(tt.output); got != tt.want {
				t.Fatalf("copilotToolOutputSummary(%q) = %q, want %q", tt.output, got, tt.want)
			}
		})
	}
}

// TestCopilotStreamingPhaseClassifiesReply verifies that when Copilot tags
// messages with a phase, the reply is exactly the phase=="final_answer"
// message(s), and phase=="commentary" preambles go to the train of thought —
// regardless of tool-call position. This is the preferred classification path.
func TestCopilotStreamingPhaseClassifiesReply(t *testing.T) {
	var persisted [][2]string
	r := newTestRunner(func(_, eventType, content string) {
		persisted = append(persisted, [2]string{eventType, content})
	})
	jsonl := `{"type":"assistant.turn_start","data":{}}
{"type":"assistant.message","data":{"phase":"commentary","content":"Got it - creating the file now.","toolRequests":[{"name":"bash","arguments":{"command":"echo hi","description":"say hi"}}]}}
{"type":"assistant.message","data":{"phase":"commentary","content":"","toolRequests":[{"name":"bash","arguments":{"command":"echo hi"}}]}}
{"type":"tool.execution_start","data":{"toolName":"bash","arguments":{"command":"echo hi"}}}
{"type":"tool.execution_complete","data":{}}
{"type":"assistant.message","data":{"phase":"final_answer","content":"Done - the file is created."}}
`
	buf := newActivityBuffer(30)
	res, err := r.runCopilotStreaming(fakeCopilotCmd(t, jsonl), buf, "sessP", &bytes.Buffer{}, true)
	if err != nil {
		t.Fatalf("runCopilotStreaming: %v", err)
	}
	if res.Text != "Done - the file is created." {
		t.Errorf("expected final_answer reply, got %q", res.Text)
	}
	var gotPreamble bool
	for _, p := range persisted {
		if p[0] == "text" && p[1] == "Got it - creating the file now." {
			gotPreamble = true
		}
		if p[1] == "Done - the file is created." {
			t.Errorf("final_answer should not be persisted as train of thought, got %v", p)
		}
	}

	if !gotPreamble {
		t.Errorf("expected commentary preamble persisted as agent_text, got %v", persisted)
	}
}

func TestCopilotStreamingRetainsCompletedReplyAfterNonzeroExit(t *testing.T) {
	jsonl := `{"type":"assistant.message","data":{"phase":"final_answer","content":"Completed successfully."}}
{"type":"result","data":{"exitCode":1}}
`
	r := newTestRunner(func(string, string, string) {})
	buf := newActivityBuffer(30)
	res, err := r.runCopilotStreaming(fakeCopilotExitCmd(t, jsonl, 1), buf, "sessExit", &bytes.Buffer{}, true)
	if err != nil {
		t.Fatalf("runCopilotStreaming returned error despite final reply: %v", err)
	}
	if res.Text != "Completed successfully." {
		t.Errorf("reply mismatch: got %q", res.Text)
	}
}

func TestCopilotStreamingRejectsNonzeroExitWithoutReply(t *testing.T) {
	jsonl := `{"type":"result","data":{"exitCode":1}}
`
	r := newTestRunner(func(string, string, string) {})
	buf := newActivityBuffer(30)
	_, err := r.runCopilotStreaming(fakeCopilotExitCmd(t, jsonl, 1), buf, "sessExitEmpty", &bytes.Buffer{}, true)
	if err == nil {
		t.Fatal("runCopilotStreaming accepted a nonzero exit without a final reply")
	}
}

// TestCopilotStreamingPhaseNoFinalAnswer verifies that when Copilot supplies
// phase labels but never emits a final_answer (e.g. the turn ended on tool
// activity), the reply is empty and the commentary is kept as train of thought.
// The positional fallback must NOT kick in once phases are present.
func TestCopilotStreamingPhaseNoFinalAnswer(t *testing.T) {
	var persisted [][2]string
	r := newTestRunner(func(_, eventType, content string) {
		persisted = append(persisted, [2]string{eventType, content})
	})
	jsonl := `{"type":"assistant.turn_start","data":{}}
{"type":"assistant.message","data":{"phase":"commentary","content":"Let me check the logs."}}
{"type":"assistant.message","data":{"phase":"commentary","content":"","toolRequests":[{"name":"bash","arguments":{"command":"cat log","description":"read"}}]}}
{"type":"tool.execution_start","data":{"toolName":"bash","arguments":{"command":"cat log"}}}
{"type":"tool.execution_complete","data":{}}
`
	buf := newActivityBuffer(30)
	res, err := r.runCopilotStreaming(fakeCopilotCmd(t, jsonl), buf, "sessPN", &bytes.Buffer{}, true)
	if err != nil {
		t.Fatalf("runCopilotStreaming: %v", err)
	}
	if res.Text != "" {
		t.Errorf("expected empty reply when no final_answer, got %q", res.Text)
	}
	var gotCommentary bool
	for _, p := range persisted {
		if p[0] == "text" && p[1] == "Let me check the logs." {
			gotCommentary = true
		}
	}
	if !gotCommentary {
		t.Errorf("expected commentary persisted as agent_text, got %v", persisted)
	}
}

func TestCopilotStreamingClassifiesExecutionFailure(t *testing.T) {
	for _, tc := range []struct {
		name, events, stderr, category string
		exitCode                       int
	}{
		{"structured lock", `{"type":"session.error","data":{"errorType":"SessionInUseError","message":"private payload"}}`, "Please log in", CopilotSessionInUse, 1},
		{"sign-in from stderr", `{"type":"result","data":{"exitCode":1}}`, "Error: Not logged in. Please run /login. private payload", CopilotAuthentication, 1},
		{"rejected token on stderr", "", "GitHub returned: Bad credentials\nprivate payload", CopilotAuthentication, 1},
		{"rejected token on stdout", "Authentication token found but could not be validated.\nprivate payload", "", CopilotAuthentication, 1},
		{"structured sign-in without nonzero exit", `{"type":"session.error","data":{"error":{"code":"not_authenticated","message":"private payload"}}}`, "", CopilotAuthentication, 0},
		{"lost session", "", "No conversation found with session ID private payload", CopilotSessionMissing, 1},
		{"unknown", `{"type":"result","data":{"output":"GitHub returned: Bad credentials"}}`, "private payload", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			stderr.WriteString(tc.stderr)
			r := newTestRunner(func(string, string, string) {})
			_, err := r.runCopilotStreaming(fakeCopilotExitCmd(t, tc.events, tc.exitCode), newActivityBuffer(30), "session", &stderr, true)
			var failure *CopilotFailure
			if !errors.As(err, &failure) || failure.Category != tc.category {
				t.Fatalf("unexpected failure category: %v", err)
			}
			if strings.Contains(err.Error(), "private payload") {
				t.Fatal("failure leaked raw Copilot content")
			}
			var exitErr *exec.ExitError
			if tc.exitCode != 0 && (!errors.As(err, &exitErr) || exitErr.ExitCode() != tc.exitCode) {
				t.Fatalf("lost process exit code: %v", err)
			}
		})
	}
}

func TestCopilotStreamingCompletionSummary(t *testing.T) {
	const toolOnly = `{"type":"assistant.message","data":{"content":"","toolRequests":[{"name":"task_complete","arguments":{"summary":"Not a confirmed reply"}}]}}
{"type":"tool.execution_start","data":{"toolName":"task_complete","toolCallId":"finish","arguments":{"summary":"Not a confirmed reply"}}}
{"type":"tool.execution_complete","data":{"toolCallId":"finish","success":true,"result":{"content":"Completed the check."}}}
`
	const completed = `{"type":"session.task_complete","data":{"success":true,"summary":"  Completed the check.  "}}
`
	for _, tc := range []struct {
		name, events, want string
		exitCode           int
	}{
		{"completion only", completed, "Completed the check.", 0},
		{"normal reply wins", completed + `{"type":"assistant.message","data":{"phase":"final_answer","content":"Final answer"}}`, "Final answer", 0},
		{"failed completion", `{"type":"session.task_complete","data":{"success":false,"summary":"Not a reply"}}`, "", 0},
		{"tool request only", "", "", 0},
		{"previous prompt", completed + `{"type":"user.message","data":{}}`, "", 0},
		{"nonzero exit", completed + `{"type":"result","data":{"exitCode":1}}`, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRunner(func(string, string, string) {})
			cmd := fakeCopilotExitCmd(t, toolOnly+tc.events, tc.exitCode)
			got, err := r.runCopilotStreaming(cmd, newActivityBuffer(30), "session", &bytes.Buffer{}, true)
			if tc.exitCode != 0 {
				if err == nil {
					t.Fatal("completion summary masked a failed run")
				}
				return
			}
			if err != nil || got.Text != tc.want {
				t.Fatalf("reply = %+v, error = %v; want %q", got, err, tc.want)
			}
		})
	}
}

// TestCopilotStreamingPreamblesGoToThoughts verifies that pre-tool narration
// (assistant.message events carrying tool calls) is routed to the train of
// thought (persisted as agent_text), and only the trailing no-tool message
// becomes the final reply — so the reply is just the last "turn", not every
// preamble the model emitted while working.
func TestCopilotStreamingPreamblesGoToThoughts(t *testing.T) {
	var persisted [][2]string // {role/eventType, content}
	r := newTestRunner(func(_, eventType, content string) {
		persisted = append(persisted, [2]string{eventType, content})
	})

	jsonl := `{"type":"assistant.turn_start","data":{}}
{"type":"assistant.message","data":{"content":"First substantive answer.","toolRequests":[{"name":"bash","arguments":{"command":"echo hi","description":"say hi"}}]}}
{"type":"tool.execution_start","data":{"toolName":"bash","arguments":{"command":"echo hi"}}}
{"type":"tool.execution_complete","data":{}}
{"type":"assistant.reasoning","data":{"content":"some private reasoning"}}
{"type":"assistant.message","data":{"content":"Done."}}
`

	buf := newActivityBuffer(30)
	res, err := r.runCopilotStreaming(fakeCopilotCmd(t, jsonl), buf, "sess1", &bytes.Buffer{}, true)
	if err != nil {
		t.Fatalf("runCopilotStreaming: %v", err)
	}

	// Only the trailing no-tool message is the reply.
	want := "Done."
	if res.Text != want {
		t.Errorf("reply mismatch:\n got: %q\nwant: %q", res.Text, want)
	}

	// The tool-bearing preamble must be persisted as agent_text ("text"), and
	// the reasoning as "thinking" — both in the train of thought.
	var gotPreamble, gotThinking bool
	for _, p := range persisted {
		if p[0] == "text" && p[1] == "First substantive answer." {
			gotPreamble = true
		}
		if p[0] == "thinking" && p[1] == "some private reasoning" {
			gotThinking = true
		}
		// The reply must NOT be persisted here (handler stores it as the turn).
		if p[1] == "Done." {
			t.Errorf("reply text should not be persisted as train of thought, got %v", p)
		}
	}
	if !gotPreamble {
		t.Errorf("expected preamble persisted as agent_text, got %v", persisted)
	}
	if !gotThinking {
		t.Errorf("expected reasoning persisted as thinking, got %v", persisted)
	}
}

// TestCopilotStreamingBundledAnswerFallback verifies that when the model bundles
// its answer with a housekeeping tool call and emits no trailing no-tool message,
// the reply falls back to that last message (so a real answer is never hidden
// entirely in the train of thought).
func TestCopilotStreamingBundledAnswerFallback(t *testing.T) {
	var persisted [][2]string
	r := newTestRunner(func(_, eventType, content string) {
		persisted = append(persisted, [2]string{eventType, content})
	})
	jsonl := `{"type":"assistant.turn_start","data":{}}
{"type":"assistant.message","data":{"content":"The answer is 42.","toolRequests":[{"name":"bash","arguments":{"command":"git commit","description":"commit"}}]}}
{"type":"tool.execution_start","data":{"toolName":"bash","arguments":{"command":"git commit"}}}
{"type":"tool.execution_complete","data":{}}
`
	buf := newActivityBuffer(30)
	res, err := r.runCopilotStreaming(fakeCopilotCmd(t, jsonl), buf, "sessF", &bytes.Buffer{}, true)
	if err != nil {
		t.Fatalf("runCopilotStreaming: %v", err)
	}
	if res.Text != "The answer is 42." {
		t.Errorf("expected fallback reply, got %q", res.Text)
	}
	for _, p := range persisted {
		if p[1] == "The answer is 42." {
			t.Errorf("fallback reply should not be persisted as train of thought, got %v", p)
		}
	}
}

// TestCopilotStreamingEmptyToolMessageIsBoundary verifies gpt-5.5's edge case:
// narration with NO tool call, followed by a SEPARATE empty-content message that
// carries the tool call, must not be promoted to the reply. The empty tool-only
// message acts as a boundary so the narration stays in the train of thought and
// the reply is empty.
func TestCopilotStreamingEmptyToolMessageIsBoundary(t *testing.T) {
	var persisted [][2]string
	r := newTestRunner(func(_, eventType, content string) {
		persisted = append(persisted, [2]string{eventType, content})
	})
	jsonl := `{"type":"assistant.turn_start","data":{}}
{"type":"assistant.message","data":{"content":"I'll inspect X."}}
{"type":"assistant.message","data":{"content":"","toolRequests":[{"name":"bash","arguments":{"command":"ls","description":"list"}}]}}
{"type":"tool.execution_start","data":{"toolName":"bash","arguments":{"command":"ls"}}}
{"type":"tool.execution_complete","data":{}}
`
	buf := newActivityBuffer(30)
	res, err := r.runCopilotStreaming(fakeCopilotCmd(t, jsonl), buf, "sessB", &bytes.Buffer{}, true)
	if err != nil {
		t.Fatalf("runCopilotStreaming: %v", err)
	}
	if res.Text != "" {
		t.Errorf("expected empty reply (narration is not the answer), got %q", res.Text)
	}
	var gotNarration bool
	for _, p := range persisted {
		if p[0] == "text" && p[1] == "I'll inspect X." {
			gotNarration = true
		}
		if p[1] == "" {
			t.Errorf("empty tool-only message should not be persisted, got %v", p)
		}
	}
	if !gotNarration {
		t.Errorf("expected narration persisted as agent_text, got %v", persisted)
	}
}

// TestCopilotStreamingOnlyToolCalls verifies that a turn producing no
// assistant.message text yields an empty reply (handler then skips the turn).
func TestCopilotStreamingOnlyToolCalls(t *testing.T) {
	r := newTestRunner(func(string, string, string) {})
	jsonl := `{"type":"assistant.turn_start","data":{}}
{"type":"tool.execution_start","data":{"toolName":"bash","arguments":{"command":"echo hi"}}}
{"type":"tool.execution_complete","data":{}}
`
	buf := newActivityBuffer(30)
	res, err := r.runCopilotStreaming(fakeCopilotCmd(t, jsonl), buf, "sess2", &bytes.Buffer{}, true)
	if err != nil {
		t.Fatalf("runCopilotStreaming: %v", err)
	}
	if res.Text != "" {
		t.Errorf("expected empty reply, got %q", res.Text)
	}
}

// TestCopilotStreamingTrimsAndJoins verifies each segment is trimmed before the
// blank-line join so provider newlines don't compound.
func TestCopilotStreamingTrimsAndJoins(t *testing.T) {
	r := newTestRunner(func(string, string, string) {})
	jsonl := `{"type":"assistant.message","data":{"content":"\n\nPart one.\n\n"}}
{"type":"assistant.message","data":{"content":"  Part two.  "}}
`
	buf := newActivityBuffer(30)
	res, err := r.runCopilotStreaming(fakeCopilotCmd(t, jsonl), buf, "sess3", &bytes.Buffer{}, true)
	if err != nil {
		t.Fatalf("runCopilotStreaming: %v", err)
	}
	want := "Part one.\n\nPart two."
	if res.Text != want {
		t.Errorf("reply mismatch:\n got: %q\nwant: %q", res.Text, want)
	}
}
