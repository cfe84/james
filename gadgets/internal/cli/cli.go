package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	MaxRequestBytes  = 1 << 20
	MaxResponseBytes = 4 << 20
)

const Help = `gadgets — session-scoped tools provided by Moneypenny

Usage:
  gadgets conversation search "text" [conversation filters]
  gadgets conversation read [--turn ID] [conversation filters]
      Filters: --session ID --role user|assistant --order newest|oldest
               --after RFC3339 --before RFC3339 --after-turn ID --before-turn ID
               --limit 1–50 --cursor TOKEN (repeat the original filters)
  gadgets ponsonby list                      (attached stores and current introductions)
  gadgets ponsonby ask STORE                 (question on stdin; returns request ID)
  gadgets ponsonby result STORE REQUEST_ID   (pending/running/done/failed and answer)
  gadgets memory get [path] [--offset N] [--limit N]
  gadgets memory list [path] [--due] [--limit N] [--cursor TOKEN]
  gadgets memory search query [--limit N] [--cursor TOKEN]
  gadgets memory query [--text words] [--path topic] [--kind KIND] [--status STATUS]
                      [--confidence LEVEL] [--importance LEVEL] [--method METHOD]
                      [--source reference] [--verified-before RFC3339] [--stale=true|false]
                      [--linked-to ID] [--relation RELATION] [--limit N] [--cursor TOKEN]
  gadgets memory claim-get ID
  gadgets memory claim-set                   (JSON claim on stdin; id/revision for updates)
  gadgets memory claim-delete ID --revision N
  gadgets memory set [path] [--body text] [--review-after RFC3339]  (otherwise reads stdin)
  gadgets memory batch                       (JSON [{path,body}, ...] on stdin)
  gadgets memory delete path [--recursive]
  gadgets memory revisions [path]
  gadgets agents list
  gadgets agents create [--name name] [--nick nick] [--agent agent] [--model model] [--path path | --no-folder] [--moneypenny name] [--traits names-or-IDs] [--yolo]
  gadgets hem copy session SESSION_ID [--moneypenny name] --copy-artifacts --async
                                             (prompt on stdin; creates a top-level agent)
  gadgets agents message id [--body text]     (otherwise reads stdin)
  gadgets traits list
  gadgets traits get ID                      (ID or exact name)
  gadgets traits edit ID                     (complete body on stdin; empty clears; own traits only)
  gadgets subagents list
  gadgets subagents create [--name name] [--nick nick] [--agent agent] [--model model] [--path path | --no-folder] [--moneypenny name] [--traits names-or-IDs] [--yolo]
                                             (prompt on stdin)
  gadgets subagents message id [--body text]   (otherwise reads stdin)
  gadgets subagents edit id [--name name] [--system-prompt text] [--model model] [--effort value] [--context tier] [--path path] [--compaction mode] [--yolo=true|false] [--env NAME=VALUE]
  gadgets subagents complete id
  gadgets subagents stop id
  gadgets subagents delete id
  gadgets sessions edit [session-id] [--name name] [--system-prompt text] [--model model] [--effort value] [--context tier] [--path path] [--compaction mode] [--yolo=true|false] [--env NAME=VALUE]
  gadgets schedule list
  gadgets channels providers
  gadgets channels search --query text [--provider teams]
  gadgets channels list
  gadgets channels create --target-id id [--provider teams] [--label text] [--mention name] [--allow-anyone]
  gadgets channels set id [--mention name] [--allow-anyone=true|false]
  gadgets channels enable|disable|delete id
  gadgets schedule create (--cron expr | --at timestamp) --prompt text [--mark-ready]
  gadgets schedule delete id
  gadgets moneypenny list
  gadgets artifacts publish PATH [--title TITLE] [--project]
  gadgets artifacts update ARTIFACT_ID PATH [--project]
  gadgets artifacts delete ARTIFACT_ID [--project]
  gadgets artifacts list [SESSION_ID | --project]
  gadgets artifacts download SESSION_ID ARTIFACT_ID DESTINATION
  gadgets artifacts download --project ARTIFACT_ID DESTINATION
  gadgets questionnaire publish  (reads questionnaire JSON from stdin)
  gadgets moneypenny logs [--name registered-host] [--lines N]
  gadgets run-and-callback -- command [args...]  (License to Kill required)
  gadgets run list | status ID | stop ID
  gadgets hem VERB [NOUN] [ARGS...]
  gadgets notify [text]                      (otherwise reads stdin)
  gadgets attention get                     (current summary and durable request)
  gadgets attention set [--summary text] [--kind needs_answer|needs_action --reason text]
  gadgets attention resolve --revision N     (explicitly resolve the current request)
  gadgets help
  gadgets version

Flags may follow positional arguments; -- ends flag parsing.
Attention is scoped to your session. Summary is at most 240 Unicode characters;
reason is 1-1000. Reading or sending a message never resolves a request. Omitted
fields preserve state. notify is a compatibility setter for needs_action, not a
transient alert. Children should request help from their parent by default.
Omitted memory paths refer to the root. Batch updates are atomic on the daemon.
Memory list/search/query return paginated summaries {items,has_more,next_cursor}:
10 results by default, at most 50; serialized retrieval is capped at 16000 Unicode
characters. Reuse unchanged filters and the returned cursor for the next page.
Note get returns next_offset when more content remains, even with a large --limit.
Claims require an existing nonroot topic, title/body, kind, status, confidence,
importance and provenance; claim-get includes the full record and linked titles.
Use disproven/superseded status for corrections; claim-delete permanently erases.
Creating top-level agents requires separate opt-in permission (default: false).
Creation uses your moneypenny unless --moneypenny names another registered host, inherits your current gadget permissions, and
automatically attributes the initial prompt to you. No --from override is accepted.
Discovery and managing your own subagents require separate permissions.
Reply with gadgets subagents message parent; Hem resolves your current parent without discovery.
Creation --traits accepts comma-separated names or IDs; --traits="" selects none.
Omitting it applies default traits for top-level agents and none for subagents.
Selecting traits during creation does not require permission to edit shared traits.
Creation accepts --yolo only when the creating agent already has License to Kill;
otherwise the daemon rejects the request.
Session editing requires an explicit edit permission. edit-own-session permits
editing the authenticated session; edit-sessions permits editing any tracked
session. Neither permission can change gadget permissions or routing.
Host and trait discovery are available to every authenticated session:
moneypenny list returns names and enabled/default status, without addresses;
traits list returns IDs, exact names and default status, without prompt contents.
Artifacts publish copies a file snapshot into your own conversation on this MP;
relative paths use the session working directory. Qew fetches only on View/Download.
View supports HTML, PDF, Markdown (.md, .markdown), UTF-8 text (.txt, .text,
.log), and safe ZIPs with root index.html. Other files are download-only.
Limits: 25 MiB/file, 100 files and 100 MiB/session.
With the Agents grant, list and download published artifacts from tracked
sessions. Download writes verified bytes to a new local file; it never
overwrites an existing destination.
Trait get/edit require opt-in permission (default: false). Edits replace shared trait
bodies for future use by all agents, not already-injected session prompts. Agents
may edit only traits assigned to their own session.
No trait create/delete, assignment, rename, or default-setting commands exist.
Moneypenny logs require separate opt-in permission (default: false), allowing
read-only log access on any registered host. Host defaults to your Moneypenny;
lines defaults to 100 (1-10000), with at most the final 2 MiB read per request.
Logs may include other sessions' data. No file path or relay override is accepted.
Background commands run without a shell in the session working directory.
They return a job ID and private stdout/stderr paths immediately. Each output
file is limited to 4 MiB, runtime to one hour, and completion queues a callback
with exit status and paths to the same session. At most 64 job records are
retained per session; completed records expire after 24 hours on the next job
interaction or daemon restart. Jobs stopped or interrupted by a daemon restart
report cancellation/interruption, not successful completion.
Hem proxy requires the separate hem permission (default: false). This is full
administrative access to server commands, including mutations and permission
changes, regardless of other gadget grants. Arguments are forwarded as an array,
not a shell command; interactive/local commands and transport overrides are not
supported. Results remain JSON. No stdin forwarding or automatic retry occurs;
use --async for long-running agent operations. A timeout does not undo an operation.
JAMES_GADGETS_URL and JAMES_GADGETS_TOKEN are supplied by the daemon.
Success envelopes are written as JSON to stdout, error envelopes to stderr.
`

type Request struct {
	Method string         `json:"method"`
	Data   map[string]any `json:"data"`
}

type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type response struct {
	Success *bool           `json:"success"`
	Data    json.RawMessage `json:"data,omitempty"`
	Error   *APIError       `json:"error,omitempty"`
}

func fail(w io.Writer, code, message string) int {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": false, "error": APIError{Code: code, Message: message},
	})
	return 1
}

// Run is independent of process globals so callers can test parsing and I/O.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string, version string) int {
	if len(args) == 0 || (len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h")) {
		_, _ = io.WriteString(stdout, Help)
		return 0
	}
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version") {
		_ = json.NewEncoder(stdout).Encode(map[string]string{"version": version})
		return 0
	}
	if args[0] == "hem" && len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
		_, _ = io.WriteString(stdout, Help)
		return 0
	}
	if args[0] != "hem" && (len(args) == 2 || len(args) == 3) && (args[len(args)-1] == "--help" || args[len(args)-1] == "-h") {
		groupHelp := len(args) == 2 && (args[0] == "conversation" || args[0] == "memory" || args[0] == "agents" || args[0] == "traits" || args[0] == "subagents" || args[0] == "schedule" || args[0] == "moneypenny" || args[0] == "notify" || args[0] == "attention" || args[0] == "artifacts")
		_, rest, err := command(args)
		if groupHelp || (len(args) == 3 && err == nil && len(rest) == 1) {
			_, _ = io.WriteString(stdout, Help)
			return 0
		}
	}
	req, err := Parse(args, stdin)
	if err != nil {
		return fail(stderr, "usage", err.Error())
	}
	endpoint, err := localURL(getenv("JAMES_GADGETS_URL"))
	if err != nil {
		return fail(stderr, "configuration", err.Error())
	}
	token := getenv("JAMES_GADGETS_TOKEN")
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return fail(stderr, "configuration", "JAMES_GADGETS_TOKEN must contain a bearer token")
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		MaxResponseHeaderBytes: 32 << 10,
	}
	defer transport.CloseIdleConnections()
	timeout := 30 * time.Second
	if len(args) >= 3 && args[0] == "hem" && args[1] == "copy" && args[2] == "session" {
		timeout = 13 * time.Minute
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	call := func(req Request) (response, int) {
		return callDaemon(client, endpoint.String(), token, req, stderr)
	}
	var result response
	var status int
	if req.Method == "artifacts.download" {
		result, status = downloadArtifact(req, call, stderr)
	} else {
		result, status = call(req)
	}
	if status != 0 {
		return status
	}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		return fail(stderr, "output", "cannot write response")
	}
	return 0
}

func callDaemon(client *http.Client, endpoint, token string, req Request, stderr io.Writer) (response, int) {
	var envelope response
	payload, err := json.Marshal(req)
	if err != nil || len(payload) > MaxRequestBytes {
		return envelope, fail(stderr, "request_too_large", "JSON request exceeds 1 MiB")
	}
	httpReq, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return envelope, fail(stderr, "configuration", "invalid daemon endpoint")
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	res, err := client.Do(httpReq)
	if err != nil {
		return envelope, fail(stderr, "transport", "cannot reach local gadget daemon")
	}
	defer res.Body.Close()
	body, err := readBounded(res.Body, MaxResponseBytes)
	if err != nil {
		return envelope, fail(stderr, "protocol", "cannot read daemon response (maximum 4 MiB)")
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Success == nil {
		return envelope, fail(stderr, "protocol", "daemon returned an invalid response envelope")
	}
	if !*envelope.Success {
		if envelope.Error == nil || envelope.Error.Code == "" || envelope.Error.Message == "" {
			return envelope, fail(stderr, "protocol", "daemon returned a failure without an error")
		}
		_ = json.NewEncoder(stderr).Encode(envelope)
		return envelope, 1
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 || envelope.Error != nil {
		return envelope, fail(stderr, "protocol", fmt.Sprintf("inconsistent daemon response (HTTP %d)", res.StatusCode))
	}
	return envelope, 0
}

func localURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return nil, errors.New("JAMES_GADGETS_URL must be an HTTP loopback endpoint without credentials, query, or fragment")
	}
	host := u.Hostname()
	if host == "localhost" {
		// Pin localhost rather than depending on DNS or hosts-file resolution.
		host = "127.0.0.1"
		if port := u.Port(); port != "" {
			u.Host = net.JoinHostPort(host, port)
		} else {
			u.Host = host
		}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() || ip.Zone() != "" {
		return nil, errors.New("JAMES_GADGETS_URL must use localhost or a literal loopback address")
	}
	return u, nil
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("input exceeds size limit")
	}
	return b, nil
}
