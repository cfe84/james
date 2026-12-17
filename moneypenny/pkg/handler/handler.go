package handler

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"james/moneypenny/pkg/agent"
	"james/moneypenny/pkg/channel"
	"james/moneypenny/pkg/envelope"
	"james/moneypenny/pkg/memory"
	"james/moneypenny/pkg/store"
)

var sessionIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var operationIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

var environmentNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func initialAgentSessionID(agentName, sessionID string) string {
	if agentName == "opencode" {
		return ""
	}
	return sessionID
}

func validateEnvironment(environment map[string]string) (string, error) {
	if len(environment) == 0 {
		return "{}", nil
	}
	for name, value := range environment {
		if !environmentNamePattern.MatchString(name) {
			return "", fmt.Errorf("invalid environment variable name %q", name)
		}
		if strings.ContainsRune(value, 0) {
			return "", fmt.Errorf("environment variable %q contains a NUL byte", name)
		}
	}
	encoded, err := json.Marshal(environment)
	if err != nil {
		return "", fmt.Errorf("encode environment: %w", err)
	}
	return string(encoded), nil
}

func sessionEnvironment(session *store.Session) (map[string]string, error) {
	if session.Environment == "" || session.Environment == "{}" {
		return nil, nil
	}
	var environment map[string]string
	if err := json.Unmarshal([]byte(session.Environment), &environment); err != nil {
		return nil, fmt.Errorf("decode session environment: %w", err)
	}
	_, err := validateEnvironment(environment)
	return environment, err
}

func sessionEnvironmentForDetail(encoded string) map[string]string {
	if encoded == "" || encoded == "{}" {
		return nil
	}
	var environment map[string]string
	if json.Unmarshal([]byte(encoded), &environment) != nil {
		return nil
	}
	return environment
}

const notifyUserSystemPromptSuffix = `

User intervention:
You MUST signal every required user answer, decision, approval, or external action
with a durable attention request before waiting for the user or ending your turn.
This applies even when you can continue other work, and to questions or choices
in your final reply. Asking in chat alone is not sufficient.
Use gadgets attention set --kind needs_answer --reason "specific question"
for answers, choices, confirmations, or approvals; use --kind needs_action
--reason "specific action" for something the user must do outside the chat.
For example, "Which option should I use?" requires needs_answer; "Sign in and
grant access" requires needs_action. Include what is needed and why.
Do not request attention for optional follow-up offers or work you can finish
without user involvement. Children route requests to their parent first.
If gadgets are unavailable and user intervention is required, write:
<NOTIFY_USER>Concise action the user must take.</NOTIFY_USER>
Emit the complete tag in one streamed thinking or intermediate-text message,
with at most 1000 characters inside it; do not rely on a final-only reply.
Use this fallback for required user input or action, not routine progress.
Never use this tag to report progress, completion, review results, or any
message to another agent. Report to a parent or child through
gadgets subagents message instead.
The message is saved as a durable needs_action request and shown immediately.
Use gadgets attention set --summary "short work summary" to update the dashboard
without requesting attention. Omitted fields never clear an outstanding request.
After the request is satisfied, use gadgets attention get then
gadgets attention resolve --revision N to explicitly resolve it. Reading or an
arbitrary human reply does not resolve it. Children should ask their parent via
gadgets subagents message instead of escalating to the human by default.`

var notifyUserTagRe = regexp.MustCompile(`(?s)<NOTIFY_USER>\s*(.{1,1000}?)\s*</NOTIFY_USER>`)

// Handler processes commands and returns responses.
type Handler struct {
	diagnosticsDatabasePath string
	diagnosticsDispatcher   func() envelope.DispatcherDiagnostics

	store  *store.Store
	runner *agent.Runner
	// runAgentFunc is an injectable seam for compaction/distillation tests;
	// normal handlers use Runner.Run.
	runAgentFunc         func(context.Context, agent.RunParams) (*agent.Result, error)
	version              string
	dataDir              string // moneypenny data root; used for per-session storage
	logFile              string
	vlog                 func(string, ...interface{})
	errorLog             func(string, ...interface{})
	updateStatusFunc     func() envelope.UpdateStatusResponse
	triggerUpdateFunc    func() bool                  // returns true if check was queued
	forceUpdateFunc      func() bool                  // returns true if force-update was queued
	notifyWriter         *envelope.NotificationWriter // for sending async notifications to hem
	watches              *watchRegistry
	channels             *channel.Registry // external communication channel providers
	channelCmd           string            // base command for provider MCP servers (default "agency")
	runsMu               sync.Mutex
	activeRuns           map[string]*activeRun
	runsClosing          bool
	runsWG               sync.WaitGroup
	gadgetsMu            sync.Mutex
	artifactsMu          sync.Mutex
	gadgetsServer        *http.Server
	gadgetsURL           string
	gadgetsTokens        map[[32]byte]string
	gadgetsSessionTokens map[string]string
	jobsMu               sync.Mutex
	jobs                 map[string]*commandJob
	jobsWG               sync.WaitGroup
	jobsClosing          bool
	jobsCleanupStop      chan struct{}
	jobsCleanupDone      chan struct{}
	ponsonbyMu           sync.Mutex
	ponsonbyCommandMu    sync.Mutex
	ponsonbyRoots        map[string]ponsonbyAccess
	ponsonbyActive       *ponsonbyRun
	ponsonbyCancel       context.CancelFunc
	ponsonbyWG           sync.WaitGroup
}

type activeRun struct {
	cancel context.CancelFunc
}

// resultCallback is called when an async agent execution completes.
// It can be set to push notifications, but by default is nil.
type resultCallback func(sessionID, response string, err error)

// New creates a new Handler with the given store, runner, and version string.
// dataDir is the moneypenny data root (e.g. ~/.config/james/moneypenny) and is
// used to allocate per-session persistent directories (sessions/<sessionID>/).
func New(s *store.Store, runner *agent.Runner, version, dataDir string) *Handler {
	h := &Handler{store: s, runner: runner, version: version, dataDir: dataDir, vlog: func(string, ...interface{}) {}, errorLog: log.Printf}
	h.activeRuns = make(map[string]*activeRun)
	h.jobs = make(map[string]*commandJob)
	h.watches = newWatchRegistry()
	h.runAgentFunc = runner.Run
	h.notifyWriter = envelope.NewNotificationWriter(nil)
	s.SetNotificationWriter(h.notifyWriter)
	runner.SetNotificationWriter(h.notifyWriter)
	h.channelCmd = os.Getenv("MONEYPENNY_CHANNEL_CMD")
	if h.channelCmd == "" {
		h.channelCmd = "agency"
	}

	if plugin := os.Getenv("MONEYPENNY_CHANNEL_PLUGIN"); plugin != "" {
		h.channels = channel.NewPluginRegistry(plugin)
	} else {
		h.channels = channel.NewRegistry(h.channelCmd)
	}
	// Persist thinking and intermediate-text activity events as conversation
	// turns so the train of thought survives across reloads.
	runner.SetPersistentActivityFunc(func(sessionID, eventType, content string) {
		content = h.extractAttentionTags(sessionID, content)
		role := "thinking"
		if eventType == "text" {
			role = "agent_text"
		}
		if strings.TrimSpace(content) != "" {
			_ = s.AddConversationTurn(sessionID, role, content)
		}
	})
	return h
}

// Close stops background handler resources.
func (h *Handler) Close() {
	if h.ponsonbyCancel != nil {
		h.ponsonbyCancel()
		h.ponsonbyWG.Wait()
	}
	h.stopCommandJobs()
	h.stopAgentRuns()
	if h.watches != nil {
		h.watches.Close()
	}
}

func (h *Handler) runAuxiliary(ctx context.Context, params agent.RunParams) (*agent.Result, error) {
	if h.runAgentFunc != nil {
		return h.runAgentFunc(ctx, params)
	}
	if h.runner == nil {
		return nil, fmt.Errorf("agent runner unavailable")
	}
	return h.runner.Run(ctx, params)
}

func (h *Handler) reserveOperation(sessionID, operationID string, data envelope.ContinueSessionData, queued bool, requestID string) *envelope.Response {
	if operationID == "" {
		return nil
	}
	if !operationIDPattern.MatchString(operationID) {
		return envelope.ErrorResponse(requestID, envelope.ErrInvalidRequest, "operation_id must be 1-128 ASCII characters matching [A-Za-z0-9][A-Za-z0-9._:-]*")
	}
	raw, _ := json.Marshal(struct {
		Prompt      string   `json:"prompt"`
		Attachments []string `json:"attachments,omitempty"`
		Model       string   `json:"model,omitempty"`
		Effort      string   `json:"effort,omitempty"`
		ContextTier string   `json:"context_tier,omitempty"`
	}{data.Prompt, data.Attachments, data.Model, data.Effort, data.ContextTier})
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	accepted := map[string]interface{}{"session_id": sessionID, "accepted": true, "completed": false, "status": store.OperationAccepted, "operation_id": operationID}
	if queued {
		accepted["queued"] = true
	}
	op, existing, err := h.store.BeginClientOperation(sessionID, operationID, digest, accepted)
	if err != nil {
		return envelope.ErrorResponse(requestID, envelope.ErrInvalidRequest, err.Error())
	}
	if existing {
		return envelope.SuccessResponse(requestID, json.RawMessage(op.Response))
	}
	return nil
}

func (h *Handler) operationState(sessionID, operationID string, data envelope.ContinueSessionData) (store.ClientOperation, bool, error) {
	if operationID == "" {
		return store.ClientOperation{}, false, nil
	}
	if !operationIDPattern.MatchString(operationID) {
		return store.ClientOperation{}, false, fmt.Errorf("operation_id must be 1-128 ASCII characters matching [A-Za-z0-9][A-Za-z0-9._:-]*")
	}
	raw, _ := json.Marshal(struct {
		Prompt      string   `json:"prompt"`
		Attachments []string `json:"attachments,omitempty"`
		Model       string   `json:"model,omitempty"`
		Effort      string   `json:"effort,omitempty"`
		ContextTier string   `json:"context_tier,omitempty"`
	}{data.Prompt, data.Attachments, data.Model, data.Effort, data.ContextTier})
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	op, found, err := h.store.GetClientOperation(sessionID, operationID)
	if err != nil || !found {
		return op, found, err
	}
	if op.Digest != digest {
		return store.ClientOperation{}, false, fmt.Errorf("operation_id %q was already used with different input", operationID)
	}
	if op.Status == store.OperationCanceled {
		return store.ClientOperation{}, false, fmt.Errorf("queued message was canceled")
	}
	return op, true, nil
}

// sessionDir returns the per-session persistent directory under the data dir,
// creating it if it doesn't exist. Returns "" if the ID is invalid or creation
// fails (caller should treat as "no session dir available").
func (h *Handler) sessionDir(sessionID string) string {
	dir, err := h.sessionDirPath(sessionID)
	if err != nil {
		return ""
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		h.vlog("sessionDir: failed to create %s: %v", dir, err)
		return ""
	}
	return dir
}

func (h *Handler) sessionDirPath(sessionID string) (string, error) {
	if h.dataDir == "" {
		return "", fmt.Errorf("session data directory is not configured")
	}
	if !sessionIDPattern.MatchString(sessionID) {
		return "", fmt.Errorf("invalid session ID")
	}
	root := filepath.Join(h.dataDir, "sessions")
	dir := filepath.Join(root, sessionID)
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("session directory escapes root")
	}
	return dir, nil
}

// memoryDir is the historical location used by the memory API to resolve the
// authoritative sibling memory.db. Files here are retained inactive backups.
func (h *Handler) memoryDir(sessionID string) string {
	h.ponsonbyMu.Lock()
	access, ok := h.ponsonbyRoots[sessionID]
	h.ponsonbyMu.Unlock()
	if ok {
		return access.root
	}
	sd := h.sessionDir(sessionID)
	if sd == "" {
		return ""
	}
	return filepath.Join(sd, "memory")
}

// attachmentsDir returns the per-session attachments folder
// (<sessionDir>/attachments), creating it if needed. Uploaded files (images,
// documents) are stored here — outside the working directory so they don't
// pollute the user's repo — and referenced by absolute path when invoking the
// agent. Returns "" when no session dir is available.
func (h *Handler) attachmentsDir(sessionID string) string {
	sd := h.sessionDir(sessionID)
	if sd == "" {
		return ""
	}
	dir := filepath.Join(sd, "attachments")
	if err := os.MkdirAll(dir, 0700); err != nil {
		h.vlog("attachmentsDir: failed to create %s: %v", dir, err)
		return ""
	}
	return dir
}

// SetLogger sets a verbose logger.
func (h *Handler) SetLogger(vlog func(string, ...interface{})) {
	h.vlog = vlog
}

// SetErrorLogger configures always-on logging for operational failures.
func (h *Handler) SetErrorLogger(errorLog func(string, ...interface{})) {
	h.errorLog = errorLog
}

// SetLogFile configures the daemon log made available through get_logs.
func (h *Handler) SetLogFile(path string) {
	h.logFile = path
}

// SetUpdateStatusFunc sets the function called to get update status from the updater.
func (h *Handler) SetUpdateStatusFunc(f func() envelope.UpdateStatusResponse) {
	h.updateStatusFunc = f
}

// SetTriggerUpdateFunc sets the function called to trigger an immediate update check.
// Returns true if a check was queued, false if one was already pending or auto-update
// is disabled.
func (h *Handler) SetTriggerUpdateFunc(f func() bool) {
	h.triggerUpdateFunc = f
}

// SetForceUpdateFunc sets the function called to queue an update that bypasses
// the all-sessions-idle gate and restarts the daemon after installation.
func (h *Handler) SetForceUpdateFunc(f func() bool) {
	h.forceUpdateFunc = f
}

// SetNotificationWriter sets the writer for sending async notifications.
func (h *Handler) SetNotificationWriter(nw *envelope.NotificationWriter) {
	if nw == nil {
		h.notifyWriter.SetWriter(nil)
	} else {
		h.notifyWriter.SetWriter(nw)
	}
}

// AllSessionsIdle returns true if no sessions are in the "working" state.
// Implements updater.SessionChecker.
func (h *Handler) AllSessionsIdle() bool {
	sessions, err := h.store.ListSessions()
	if err != nil {
		h.vlog("allSessionsIdle: error listing sessions: %v", err)
		return false // err on the side of caution
	}
	for _, s := range sessions {
		if s.Status == store.StateWorking {
			return false
		}
	}
	return true
}

// Handle dispatches a command to the appropriate method handler.
// Returns a Response (never nil).
func (h *Handler) Handle(ctx context.Context, cmd *envelope.Command) *envelope.Response {
	if err := h.refreshGadgetRoute(cmd); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	switch cmd.Method {
	case "ponsonby_save", "ponsonby_get", "ponsonby_submit", "ponsonby_result", "ponsonby_retry", "ponsonby_delete":
		return h.ponsonbyCommand(cmd)
	case "get_diagnostics":
		return h.getDiagnostics(ctx, cmd)
	case "create_session", "create_session_with_history", "create_session_with_memory", "create_session_with_artifacts":
		return h.createSession(ctx, cmd)
	case "stage_artifact_copy":
		return h.stageArtifactCopy(cmd)
	case "discard_artifact_copy":
		return h.discardArtifactCopy(cmd)
	case "export_conversation":
		return h.exportConversation(ctx, cmd)
	case "export_session_memory":
		return h.exportSessionMemory(cmd)
	case "continue_session":
		return h.continueSession(ctx, cmd)
	case "list_sessions":
		return h.listSessions(ctx, cmd)
	case "get_session":
		return h.getSession(ctx, cmd)
	case "get_session_conversation":
		return h.getSessionConversation(ctx, cmd)
	case "query_conversation":
		return h.queryConversation(ctx, cmd)
	case "reconcile_session":
		return h.reconcileSession(ctx, cmd)
	case "update_attention":
		return h.updateAttention(ctx, cmd)
	case "watch_session":
		return h.watchSession(cmd.Data, cmd.RequestID)
	case "renew_watch":
		return h.renewWatch(cmd.Data, cmd.RequestID)
	case "unwatch_session":
		return h.unwatchSession(cmd.Data, cmd.RequestID)
	case "get_logs":
		return h.getLogs(cmd)
	case "queue_prompt":
		return h.queuePrompt(ctx, cmd)
	case "edit_queued_prompt", "cancel_queued_prompt":
		return h.mutateQueuedPrompt(cmd)
	case "delete_session":
		return h.deleteSession(ctx, cmd)
	case "stop_session":
		return h.stopSession(ctx, cmd)
	case "update_session":
		return h.updateSession(ctx, cmd)
	case "import_session":
		return h.importSession(ctx, cmd)
	case "git_diff":
		return h.gitDiff(ctx, cmd)
	case "git_log":
		return h.gitLog(ctx, cmd)
	case "git_info":
		return h.gitInfo(ctx, cmd)
	case "git_show":
		return h.gitShow(ctx, cmd)
	case "git_commit":
		return h.gitCommit(ctx, cmd)
	case "git_branch":
		return h.gitBranch(ctx, cmd)
	case "git_push":
		return h.gitPush(ctx, cmd)
	case "execute_command":
		return h.executeCommand(ctx, cmd)
	case "list_directory":
		return h.listDirectory(ctx, cmd)
	case "create_directory":
		return h.createDirectory(ctx, cmd)
	case "transfer_file":
		return h.transferFile(ctx, cmd)
	case "save_attachment":
		return h.saveAttachment(ctx, cmd)
	case "read_artifact", "read_staged_artifact":
		return h.readArtifact(ctx, cmd)
	case "list_artifacts":
		return h.listArtifacts(cmd)
	case "delete_artifact", "delete_staged_artifact":
		return h.deleteArtifact(cmd)
	case "stage_artifact":
		return h.stageArtifact(ctx, cmd)
	case "resolve_questionnaire":
		return h.resolveQuestionnaire(cmd)
	case "schedule":
		return h.schedule(ctx, cmd)
	case "list_schedules":
		return h.listSchedules(ctx, cmd)
	case "get_schedule":
		return h.getSchedule(ctx, cmd)
	case "cancel_schedule":
		return h.cancelSchedule(ctx, cmd)
	case "update_schedule":
		return h.updateSchedule(ctx, cmd)
	case "show_memory":
		return h.showMemory(ctx, cmd)
	case "query_memory_claims", "get_memory_claim":
		return h.readMemoryClaims(cmd)
	case "list_memory":
		return h.listMemory(ctx, cmd)
	case "search_memory":
		return h.searchMemory(ctx, cmd)
	case "update_memory":
		return h.updateMemory(ctx, cmd)
	case "delete_memory":
		return h.deleteMemory(ctx, cmd)
	case "get_session_activity":
		return h.getSessionActivity(ctx, cmd)
	case "list_session_skills":
		return h.listSessionSkills(ctx, cmd)
	case "list_models":
		return h.listModels(ctx, cmd)
	case "get_version":
		return h.getVersion(cmd)
	case "check_agents":
		return h.checkAgents(cmd)
	case "update_status":
		return h.updateStatus(cmd)
	case "check_update":
		return h.checkUpdate(cmd)
	case "force_update":
		return h.forceUpdate(cmd)
	case "summarize_session":
		return h.summarizeSession(ctx, cmd)
	case "compact_session":
		return h.compactSessionCmd(ctx, cmd)
	case "distill_session":
		return h.distillSessionCmd(ctx, cmd)
	case "list_channel_providers":
		return h.listChannelProviders(ctx, cmd)
	case "search_channel_targets":
		return h.searchChannelTargets(ctx, cmd)
	case "create_channel":
		return h.createChannel(ctx, cmd)
	case "list_channels":
		return h.listChannels(ctx, cmd)
	case "delete_channel":
		return h.deleteChannel(ctx, cmd)
	case "set_channel_enabled":
		return h.setChannelEnabled(ctx, cmd)
	case "update_channel":
		return h.updateChannel(ctx, cmd)
	default:
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("unknown method: %s", cmd.Method))
	}
}

func (h *Handler) createSession(ctx context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.CreateSessionData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	// Validate required fields.
	if data.Agent == "" || data.Prompt == "" || data.SessionID == "" || data.Name == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "agent, prompt, session_id, and name are required")
	}
	if !sessionIDPattern.MatchString(data.SessionID) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id must be a canonical UUID")
	}
	localHistory, remoteHistory := data.CopyHistoryFrom != "", data.ImportedHistory != nil
	withArtifacts := cmd.Method == "create_session_with_artifacts"
	if withArtifacts != (data.CopiedArtifacts != nil) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "invalid artifact copy request")
	}
	withMemory := data.ImportedMemory != nil
	withHistory := localHistory || remoteHistory
	if (!withArtifacts && withMemory != (cmd.Method == "create_session_with_memory")) ||
		(withMemory && (data.CopyMemoryFrom != "" || localHistory)) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "invalid memory copy request")
	}
	if (!withArtifacts && !withMemory && (cmd.Method == "create_session_with_history") != withHistory) || (localHistory && remoteHistory) ||
		(localHistory && (!sessionIDPattern.MatchString(data.CopyHistoryFrom) || data.CopyHistoryFrom == data.SessionID)) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "invalid conversation history copy request")
	}
	var transferredMemory *memory.Snapshot
	if withMemory {
		var err error
		transferredMemory, err = memory.DecodeSnapshot(data.ImportedMemory)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
	}
	var transferredTurns []*store.ConversationTurn
	if remoteHistory {
		var err error
		transferredTurns, err = importedConversation(data.ImportedHistory)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
	}

	if (data.NoFolder && data.Worktree != nil) || (data.Path != "" && (data.NoFolder || data.Worktree != nil)) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "select exactly one workspace option")
	}
	if !data.NoFolder && data.Worktree == nil {
		if _, err := os.Stat(data.Path); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidPath, fmt.Sprintf("path does not exist: %s", data.Path))
		}
	}

	// Check agent binary exists (PATH or well-known install locations).
	if _, err := agent.FindAgent(data.Agent); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrAgentNotFound, fmt.Sprintf("agent binary not found: %s", data.Agent))
	}

	systemPrompt := data.SystemPrompt

	compactionThresholdTokens := envelope.DefaultCompactionThresholdTokensForContext(data.ContextTier)
	if data.CompactionThresholdTokens != nil {
		if err := envelope.ValidateCompactionThresholdTokens(*data.CompactionThresholdTokens); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
		compactionThresholdTokens = *data.CompactionThresholdTokens
	}
	environment, err := validateEnvironment(data.Environment)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	gadgetRoute, err := validateGadgetRoute(data.GadgetRoute)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}

	// Create session in store.
	sess := &store.Session{
		SessionID:                 data.SessionID,
		Name:                      data.Name,
		Agent:                     data.Agent,
		SystemPrompt:              systemPrompt,
		Model:                     data.Model,
		Effort:                    data.Effort,
		ContextTier:               data.ContextTier,
		Yolo:                      data.Yolo,
		Path:                      data.Path,
		Environment:               environment,
		GadgetRoute:               gadgetRoute,
		AgentSessionID:            initialAgentSessionID(data.Agent, data.SessionID),
		CompactionMode:            data.CompactionMode,
		CompactionThresholdTokens: compactionThresholdTokens,
	}
	if data.GadgetCapabilities != nil {
		encoded, err := patchedGadgetCapabilities(cmd.Data, envelope.DefaultGadgetCapabilities())
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
		sess.GadgetCapabilities = encoded
	}
	if data.NoFolder || data.Worktree != nil || withMemory || withArtifacts {
		if err := ctx.Err(); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
		}
		existing, err := h.store.GetSession(data.SessionID)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
		}
		if existing != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionAlreadyExists, "session already exists")
		}
		if data.CopyHistoryFrom != "" {
			source, err := h.store.GetSession(data.CopyHistoryFrom)
			if err != nil {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
			}
			if source == nil {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, "copy_history_from is not a known session")
			}
		}
	}
	registered := false
	if withArtifacts {
		dir, turns, err := h.installArtifactCopies(data.SessionID, data.CopiedArtifacts)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("installing copied artifacts: %v", err))
		}
		if dir != "" {
			defer func() {
				if !registered {
					if err := os.RemoveAll(dir); err != nil {
						h.errorLog("failed to remove unregistered artifact copies for %s: %v", data.SessionID, err)
					}
				}
			}()
		}
		transferredTurns = append(transferredTurns, turns...)
		if err := ctx.Err(); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
		}
	}
	if withMemory && !transferredMemory.Empty() {
		dir, err := h.sessionDirPath(data.SessionID)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
		}
		root := filepath.Join(dir, "memory")
		file, err := reserveMemoryImport(root)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("reserving imported memory: %v", err))
		}
		defer func() {
			if !registered {
				if err := os.Remove(file.Name()); err != nil {
					h.errorLog("failed to remove unregistered memory for %s: %v", data.SessionID, err)
				}
			}
		}()
		if err := file.Close(); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("closing reserved memory: %v", err))
		}
		if err := transferredMemory.Restore(root); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("importing James memory: %v", err))
		}
		if err := ctx.Err(); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
		}
	}
	var scratch string
	if data.NoFolder {
		scratch, err = scratchRoot()
		if err == nil {
			err = os.MkdirAll(scratch, 0700)
		}
		if err == nil {
			data.Path = filepath.Join(scratch, data.SessionID)
			err = os.Mkdir(data.Path, 0700)
		}
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("creating scratch workspace: %v", err))
		}
	} else if data.Worktree != nil {
		data.Path, err = createSessionWorktree(ctx, data.Worktree)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidPath, err.Error())
		}
	}
	sess.Path = data.Path
	create := h.store.CreateSession
	if withHistory || withArtifacts {
		create = func(s *store.Session) error {
			return h.store.CreateSessionWithTurns(s, data.CopyHistoryFrom, transferredTurns)
		}
	}
	if err := create(sess); err != nil {
		if scratch != "" {
			if cleanupErr := removeScratchWorkspace(scratch, data.SessionID); cleanupErr != nil {
				h.errorLog("failed to remove unregistered scratch workspace for %s: %v", data.SessionID, cleanupErr)
			}
		}
		if withHistory || withMemory || withArtifacts {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
		}
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionAlreadyExists, fmt.Sprintf("session already exists: %s", data.SessionID))
	}
	registered = true
	// Set status to working.
	if err := h.store.UpdateSessionStatus(data.SessionID, store.StateWorking); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to update status: %v", err))
	}

	// Inherit the source session's memory folder when duplicating.
	// Validate the source is a real session in the store first — moneypenny
	// receives raw JSON, so this is the trust boundary that prevents a crafted
	// copy_memory_from value (e.g. "../../") from escaping the sessions dir.
	if data.CopyMemoryFrom != "" {
		if source, err := h.store.GetSession(data.CopyMemoryFrom); err != nil || source == nil {
			_ = h.store.UpdateSessionStatus(data.SessionID, store.StateIdle)
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, "copy_memory_from is not a known session")
		} else {
			srcMem := h.memoryDir(data.CopyMemoryFrom)
			dstMem := h.memoryDir(data.SessionID)
			if srcMem != "" && dstMem != "" {
				if err := memory.CopyTree(srcMem, dstMem); err != nil {
					_ = h.store.UpdateSessionStatus(data.SessionID, store.StateIdle)
					return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
				}
			}
		}
	}

	// Notify that session is now working.
	if h.notifyWriter != nil {
		_ = h.notifyWriter.SendAsync(envelope.EventChatStatus, data.SessionID, map[string]string{
			"status": store.StateWorking,
			"reason": "agent_started",
		})
	}

	// Add user prompt to conversation.
	if err := h.store.AddConversationTurnFrom(data.SessionID, "user", data.Prompt, data.SourceSessionID, data.SourceName); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to add conversation turn: %v", err))
	}

	// Run agent asynchronously.
	h.startAgent(data.SessionID, agent.RunParams{
		SessionID:    data.SessionID,
		Agent:        data.Agent,
		Prompt:       data.Prompt,
		SystemPrompt: systemPrompt,
		Model:        data.Model,
		Effort:       data.Effort,
		ContextTier:  data.ContextTier,
		Yolo:         data.Yolo,
		Path:         data.Path,
		Resume:       false,
	})

	return envelope.SuccessResponse(cmd.RequestID, envelope.CreateSessionResponse{
		SessionID: data.SessionID,
	})
}

func (h *Handler) continueSession(ctx context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.ContinueSessionData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if !sessionIDPattern.MatchString(data.SessionID) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id must be a canonical UUID")
	}

	// Validate required fields.
	if data.SessionID == "" || data.Prompt == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id and prompt are required")
	}

	// Get session from store.
	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}
	op, found, err := h.operationState(data.SessionID, data.OperationID, data)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	if found && op.Status != store.OperationAccepted && op.Status != store.OperationFailed {
		return envelope.SuccessResponse(cmd.RequestID, json.RawMessage(op.Response))
	}
	if found && op.Status == store.OperationAccepted {
		if queued, err := h.store.HasQueuedOperation(data.SessionID, data.OperationID); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
		} else if queued {
			updated, err := h.store.UpdateClientOperationStatus(data.SessionID, data.OperationID, store.OperationAccepted, store.OperationQueued, map[string]interface{}{
				"session_id": data.SessionID, "accepted": true, "completed": false, "status": store.OperationQueued, "queued": true, "operation_id": data.OperationID,
			})
			if err != nil {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to repair queued operation: %v", err))
			}
			if !updated {
				reloaded, found, err := h.store.GetClientOperation(data.SessionID, data.OperationID)
				if err != nil || !found {
					return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "queued operation disappeared during repair")
				}
				return envelope.SuccessResponse(cmd.RequestID, json.RawMessage(reloaded.Response))
			}
			reloaded, found, err := h.store.GetClientOperation(data.SessionID, data.OperationID)
			if err != nil || !found {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "queued operation could not be reloaded after repair")
			}
			return envelope.SuccessResponse(cmd.RequestID, json.RawMessage(reloaded.Response))
		}
	}
	if found && op.Status == store.OperationFailed {
		updated, err := h.store.UpdateClientOperationStatus(data.SessionID, data.OperationID, store.OperationFailed, store.OperationAccepted, map[string]interface{}{
			"session_id": data.SessionID, "accepted": true, "completed": false, "status": store.OperationAccepted, "operation_id": data.OperationID,
		})
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to repair failed operation: %v", err))
		}
		if !updated {
			op, found, err = h.store.GetClientOperation(data.SessionID, data.OperationID)
			if err != nil || !found {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "failed operation disappeared during repair")
			}
		}
	}
	if !found {
		if response := h.reserveOperation(data.SessionID, data.OperationID, data, false, cmd.RequestID); response != nil {
			return response
		}
	}
	// Check status is idle.
	if sess.Status != store.StateIdle {
		if data.OperationID != "" {
			return h.queuePrompt(ctx, cmd)
		}
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotIdle, fmt.Sprintf("session is not idle: %s", sess.Status))
	}

	// Compete with the scheduler for the idle session rather than overwriting
	// a claim made after the status read above.
	claimed, err := h.store.ClaimIdleSession(ctx, data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to update status: %v", err))
	}
	if !claimed {
		if data.OperationID != "" {
			return h.queuePrompt(ctx, cmd)
		}
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotIdle, "session is no longer idle")
	}
	if data.OperationID != "" {
		if ok, err := h.store.UpdateClientOperationStatus(data.SessionID, data.OperationID, store.OperationAccepted, store.OperationRunning, nil); err != nil || !ok {
			_ = h.store.UpdateSessionStatus(data.SessionID, store.StateIdle)
			if err != nil {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
			}
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotIdle, "operation is already being processed")
		}
		_, _ = h.store.UpdateClientOperationStatus(data.SessionID, data.OperationID, store.OperationRunning, store.OperationRunning, map[string]interface{}{
			"session_id": data.SessionID, "accepted": true, "completed": false, "status": store.OperationRunning, "operation_id": data.OperationID,
		})
	}

	// Notify that session is now working.
	if h.notifyWriter != nil {
		_ = h.notifyWriter.SendAsync(envelope.EventChatStatus, data.SessionID, map[string]string{
			"status": store.StateWorking,
			"reason": "agent_started",
		})
	}

	// Build the effective prompt: when attachments accompany the prompt, append
	// a human-readable addendum listing their absolute paths. This serves two
	// purposes: the persisted user turn reflects what was sent, and the agent
	// can find files granted via --add-dir rather than a native attachment flag.
	prompt := data.Prompt
	if len(data.Attachments) > 0 {
		prompt += attachmentPromptAddendum(data.Attachments)
	}

	// Add user prompt to conversation. A callback-sourced prompt (a subagent
	// reporting back) is recorded with the "callback" role so it renders as a
	// highlighted callback rather than a normal user message.
	promptRole := "user"
	if data.Source == "callback" {
		promptRole = "callback"
	}
	if err := h.store.AddConversationTurnFrom(data.SessionID, promptRole, prompt, data.SourceSessionID, data.SourceName); err != nil {
		if data.OperationID != "" {
			_, _ = h.store.UpdateClientOperationStatus(data.SessionID, data.OperationID, store.OperationRunning, store.OperationFailed, map[string]interface{}{
				"session_id": data.SessionID, "accepted": false, "completed": false, "status": store.OperationFailed, "operation_id": data.OperationID,
			})
		}
		_ = h.store.UpdateSessionStatus(data.SessionID, store.StateIdle)
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to add conversation turn: %v", err))
	}

	// Resolve the effective model/effort: a per-prompt override (when supplied)
	// takes precedence over the session's stored default.
	effModel := sess.Model
	if data.Model != "" {
		effModel = data.Model
	}
	effEffort := sess.Effort
	if data.Effort != "" {
		effEffort = data.Effort
	}
	effTier := sess.ContextTier
	if data.ContextTier != "" {
		effTier = data.ContextTier
	}

	// If custom compaction is enabled and the context has grown past the
	// threshold, compact first, seeding the fresh underlying session with this
	// prompt (automatic compaction provides the next prompt).
	if h.shouldCompact(sess) {
		h.vlog("context threshold reached for session %s; auto-compacting before continue", data.SessionID)
		go h.runCompactionWithParams(data.SessionID, prompt, effModel, effEffort, compactionContinue, agent.RunParams{
			ContextTier: data.ContextTier, Attachments: data.Attachments, OperationID: data.OperationID,
			SuppressResultReady: suppressPromptResultReady(data.Source, data.SourceSessionID, false),
		})
		return envelope.SuccessResponse(cmd.RequestID, envelope.ContinueSessionResponse{
			SessionID: data.SessionID,
		})
	}

	// Run agent asynchronously with Resume=true.
	h.startAgent(data.SessionID, agent.RunParams{
		SessionID:           data.SessionID,
		Agent:               sess.Agent,
		Prompt:              prompt,
		SystemPrompt:        sess.SystemPrompt,
		Model:               effModel,
		Effort:              effEffort,
		ContextTier:         effTier,
		Yolo:                sess.Yolo,
		Path:                sess.Path,
		Resume:              true,
		Attachments:         data.Attachments,
		OperationID:         data.OperationID,
		SuppressResultReady: suppressPromptResultReady(data.Source, data.SourceSessionID, false),
	})

	return envelope.SuccessResponse(cmd.RequestID, envelope.ContinueSessionResponse{
		SessionID: data.SessionID,
	})
}

func (h *Handler) queuePrompt(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.ContinueSessionData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.SessionID == "" || data.Prompt == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id and prompt are required")
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}
	op, found, err := h.operationState(data.SessionID, data.OperationID, data)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	if found && op.Status != store.OperationAccepted && op.Status != store.OperationFailed {
		return envelope.SuccessResponse(cmd.RequestID, json.RawMessage(op.Response))
	}
	if found && op.Status == store.OperationFailed {
		updated, err := h.store.UpdateClientOperationStatus(data.SessionID, data.OperationID, store.OperationFailed, store.OperationAccepted, map[string]interface{}{
			"session_id": data.SessionID, "accepted": true, "completed": false, "status": store.OperationAccepted, "queued": true, "operation_id": data.OperationID,
		})
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to repair failed queued operation: %v", err))
		}
		if !updated {
			op, found, err = h.store.GetClientOperation(data.SessionID, data.OperationID)
			if err != nil || !found {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "failed queued operation disappeared during repair")
			}
			if op.Status != store.OperationAccepted && op.Status != store.OperationFailed {
				return envelope.SuccessResponse(cmd.RequestID, json.RawMessage(op.Response))
			}
		}
	}
	if !found {
		if response := h.reserveOperation(data.SessionID, data.OperationID, data, true, cmd.RequestID); response != nil {
			return response
		}
	}

	if err := h.store.QueuePromptChannelFromOperation(data.SessionID, data.Prompt, data.Model, data.Effort, data.ContextTier, data.Source, data.SourceSessionID, data.SourceName, 0, false, data.OperationID); err != nil {
		if data.OperationID != "" {
			queued, checkErr := h.store.HasQueuedOperation(data.SessionID, data.OperationID)
			if checkErr != nil {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to verify queued operation after enqueue error: %v", checkErr))
			}
			if queued {
				updated, transitionErr := h.store.UpdateClientOperationStatus(data.SessionID, data.OperationID, store.OperationAccepted, store.OperationQueued, map[string]interface{}{
					"session_id": data.SessionID, "accepted": true, "completed": false, "status": store.OperationQueued, "queued": true, "operation_id": data.OperationID,
				})
				if transitionErr != nil {
					return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to repair queued operation after enqueue error: %v", transitionErr))
				}
				if !updated {
					reloaded, found, getErr := h.store.GetClientOperation(data.SessionID, data.OperationID)
					if getErr != nil || !found {
						return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "queued operation disappeared during enqueue repair")
					}
					return envelope.SuccessResponse(cmd.RequestID, json.RawMessage(reloaded.Response))
				}
				reloaded, found, getErr := h.store.GetClientOperation(data.SessionID, data.OperationID)
				if getErr != nil || !found {
					return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "queued operation could not be reloaded after enqueue repair")
				}
				return envelope.SuccessResponse(cmd.RequestID, json.RawMessage(reloaded.Response))
			}
		}
		if data.OperationID != "" {
			_, _ = h.store.UpdateClientOperationStatus(data.SessionID, data.OperationID, store.OperationAccepted, store.OperationFailed, map[string]interface{}{
				"session_id": data.SessionID, "accepted": false, "completed": false, "status": store.OperationFailed, "operation_id": data.OperationID,
			})
		}
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to queue prompt: %v", err))
	}
	if data.OperationID != "" {
		updated, err := h.store.UpdateClientOperationStatus(data.SessionID, data.OperationID, store.OperationAccepted, store.OperationQueued, map[string]interface{}{
			"session_id": data.SessionID, "accepted": true, "completed": false, "status": store.OperationQueued, "queued": true, "operation_id": data.OperationID,
		})
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to mark queued operation: %v", err))
		}
		if !updated {
			reloaded, found, err := h.store.GetClientOperation(data.SessionID, data.OperationID)
			if err != nil || !found {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "queued operation disappeared after enqueue")
			}
			return envelope.SuccessResponse(cmd.RequestID, json.RawMessage(reloaded.Response))
		}
	}

	queueLen, _ := h.store.QueueLength(data.SessionID)
	h.vlog("queued prompt for session %s (queue length: %d)", data.SessionID, queueLen)
	h.notifyQueueChanged(data.SessionID)

	return envelope.SuccessResponse(cmd.RequestID, map[string]interface{}{
		"session_id":   data.SessionID,
		"queued":       true,
		"accepted":     true,
		"completed":    false,
		"status":       store.OperationQueued,
		"operation_id": data.OperationID,
		"queue_length": queueLen,
	})
}

// isSessionNotFoundErr returns true if the agent error indicates that the
// underlying agent-side session was lost / never existed (so we should
// compact our history and start fresh on the agent side).
func isSessionNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	var openCodeErr *agent.OpenCodeFailure
	if errors.As(err, &openCodeErr) {
		return openCodeErr.Category == "session_not_found"
	}
	var copilotErr *agent.CopilotFailure
	if errors.As(err, &copilotErr) {
		return copilotErr.Category == agent.CopilotSessionMissing
	}
	s := err.Error()
	for _, needle := range []string{
		"No conversation found with session ID",
		"No session, task, or name matched",
		"session not found",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// CompactSession asks the session's configured agent to produce a summary of
// the conversation history stored in moneypenny. Reusable for recovery (when
// the agent-side session is gone) and future uses (e.g. explicit user-driven
// compaction). Returns "" if there's no history to compact.
// summarizeOverrides optionally replaces the agent/model used to generate a
// session summary. Any empty (or nil, for Yolo) field falls back to the source
// session's configured value. Used by copy-session so a duplicate targeting a
// different agent doesn't depend on the source agent being available.
type summarizeOverrides struct {
	Agent       string
	Model       string
	Effort      string
	ContextTier string
	Yolo        *bool
}

// CompactSession summarizes the session's conversation history into a
// standalone summary. When ov is non-nil, its set fields override the agent
// parameters used for the one-shot (otherwise the source session's own agent
// configuration is used).
func (h *Handler) CompactSession(ctx context.Context, sessionID string, ov *summarizeOverrides) (string, int, error) {
	sess, err := h.store.GetSession(sessionID)
	if err != nil {
		return "", 0, fmt.Errorf("get session: %w", err)
	}
	if sess == nil {
		return "", 0, fmt.Errorf("session not found: %s", sessionID)
	}
	turns, err := h.store.GetConversation(sessionID)
	if err != nil {
		return "", 0, fmt.Errorf("get conversation: %w", err)
	}
	if len(turns) == 0 {
		return "", 0, nil
	}

	// Resolve the effective agent parameters: start from the source session's
	// config, then apply any overrides.
	agentName := sess.Agent
	model := sess.Model
	effort := sess.Effort
	contextTier := sess.ContextTier
	yolo := sess.Yolo
	if ov != nil {
		if ov.Agent != "" {
			agentName = ov.Agent
			// The overriding agent has its own model namespace, so don't carry
			// the source model/effort/context forward unless explicitly given.
			model = ov.Model
			effort = ov.Effort
			contextTier = ov.ContextTier
		} else {
			if ov.Model != "" {
				model = ov.Model
			}
			if ov.Effort != "" {
				effort = ov.Effort
			}
			if ov.ContextTier != "" {
				contextTier = ov.ContextTier
			}
		}
		if ov.Yolo != nil {
			yolo = *ov.Yolo
		}
	}

	// Build a clean transcript. Skip thinking/agent_text noise — keep only
	// user, assistant, and system role turns.
	transcript := cleanTranscript(turns)

	prompt := fmt.Sprintf(`Below is the full history of a prior conversation. Provide a comprehensive summary that captures:
- The original task or question
- Key decisions made and their rationale
- Important context: file paths, names, conventions, learnings
- Current state — what was being worked on at the end
- Any pending actions or unresolved questions

Be detailed enough that the conversation can be RESUMED with this summary alone as context. Output ONLY the summary text, no preamble or meta-commentary.

Conversation:
%s`, transcript)

	// For copilot, system-prompt-via-AGENTS.md isn't available for one-shots,
	// so prepend any system prompt directly into the user prompt. Gate on the
	// effective agent (which may be an override) rather than the source's.
	if agentName == "copilot" && sess.SystemPrompt != "" {
		prompt = "Context for this task:\n" + sess.SystemPrompt + "\n\n---\n\n" + prompt
	}

	summary, err := h.runner.RunOneShot(ctx, agent.RunParams{
		Agent:        agentName,
		Model:        model,
		Effort:       effort,
		ContextTier:  contextTier,
		Yolo:         yolo,
		Path:         sess.Path,
		Prompt:       prompt,
		SystemPrompt: sess.SystemPrompt, // used by claude one-shot
	})
	return summary, len(turns), err
}

// summarizeSession is the user-facing dispatch for summarize_session.
// Returns the summary as a SummarizeSessionResponse. Empty summary is a
// successful response (e.g. the session exists but has no history yet).
func (h *Handler) summarizeSession(ctx context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.SummarizeSessionData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}

	// Bound the summarization call to a generous timeout; it spawns a one-shot
	// agent that walks the entire transcript.
	sumCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	// Optional agent overrides (e.g. copy-session summarizing with the target
	// agent when the source agent is unavailable). All fields default to the
	// source session's own config when unset.
	var ov *summarizeOverrides
	if data.Agent != "" || data.Model != "" || data.Effort != "" || data.ContextTier != "" || data.Yolo != nil {
		ov = &summarizeOverrides{
			Agent:       data.Agent,
			Model:       data.Model,
			Effort:      data.Effort,
			ContextTier: data.ContextTier,
			Yolo:        data.Yolo,
		}
	}

	summary, turnCount, err := h.CompactSession(sumCtx, data.SessionID, ov)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.SummarizeSessionResponse{
		SessionID: data.SessionID,
		Summary:   summary,
		TurnCount: turnCount,
	})
}

func (h *Handler) startAgent(sessionID string, params agent.RunParams) {
	ctx, cancel := context.WithCancel(context.Background())
	run := &activeRun{cancel: cancel}
	h.runsMu.Lock()
	if h.runsClosing {
		h.runsMu.Unlock()
		cancel()
		return
	}
	h.runsWG.Add(1)
	h.activeRuns[sessionID] = run
	h.runsMu.Unlock()

	go func() {
		defer h.runsWG.Done()
		defer cancel()
		defer func() {
			h.runsMu.Lock()
			if h.activeRuns[sessionID] == run {
				delete(h.activeRuns, sessionID)
			}
			h.runsMu.Unlock()
		}()
		h.runAgentWithContext(ctx, sessionID, params)
	}()
}

func (h *Handler) stopAgentRuns() {
	h.runsMu.Lock()
	h.runsClosing = true
	for _, run := range h.activeRuns {
		run.cancel()
	}
	h.runsMu.Unlock()
	h.runsWG.Wait()
}

func (h *Handler) cancelActiveRun(sessionID string) {
	h.runsMu.Lock()
	run := h.activeRuns[sessionID]
	h.runsMu.Unlock()
	if run != nil {
		run.cancel()
	}
}

// runAgent executes an agent synchronously for tests and internal callers that
// do not need cancellation. Asynchronous session work must use startAgent.
func (h *Handler) runAgent(sessionID string, params agent.RunParams) {
	h.runAgentWithContext(context.Background(), sessionID, params)
}

// runAgentWithContext updates session state after an agent completes. A canceled
// context fences a stopped run from publishing a late response or draining work.
func (h *Handler) runAgentWithContext(ctx context.Context, sessionID string, params agent.RunParams) {
	// Provide the per-session persistent directory to the agent runner so it
	// can use it for things like copilot's COPILOT_CUSTOM_INSTRUCTIONS_DIRS.
	if params.SessionDir == "" {
		params.SessionDir = h.sessionDir(sessionID)
	}

	// Resolve the underlying agent session id (decoupled from the James
	// session id to support custom-compaction substitution). Falls back to the
	// James session id for sessions created before this column existed.
	sess, err := h.store.GetSession(sessionID)
	if err != nil {
		err = fmt.Errorf("load session environment: %w", err)
	} else if sess == nil {
		err = fmt.Errorf("session %s no longer exists", sessionID)
	} else {
		if params.AgentSessionID == "" && sess.AgentSessionID != "" {
			params.AgentSessionID = sess.AgentSessionID
		}
		params.Environment, err = sessionEnvironment(sess)
	}
	promptErr := h.prepareRunInstructions(sessionID, &params)
	if promptErr != nil {
		err = promptErr
	}

	var result *agent.Result
	if err == nil && ctx.Err() == nil {
		emptySummary := ""
		if _, _, reportErr := h.store.SetSessionReport(sessionID, envelope.AttentionUpdate{Summary: &emptySummary}, "daemon"); reportErr != nil {
			h.errorLog("failed to clear dashboard summary: session=%s error=%v", sessionID, reportErr)
		}
		result, err = h.runAuxiliary(ctx, params)
	}
	if ctx.Err() != nil {
		h.vlog("discarding canceled agent run for session %s", sessionID)
		return
	}
	if result != nil && result.AgentSessionID != "" {
		if persistErr := h.store.SetAgentSessionID(sessionID, result.AgentSessionID); persistErr != nil {
			h.vlog("failed to persist agent session id for session %s: %v", sessionID, persistErr)
		}
	}

	// Recovery: if the agent reports its session is gone, compact our history
	// and retry as a fresh agent-side session with the summary as context.
	if err != nil && isSessionNotFoundErr(err) {
		h.vlog("session %s gone on agent side; compacting history and retrying", sessionID)
		_ = h.store.AddConversationTurn(sessionID, "system",
			"Underlying agent session was lost. Compacting prior conversation and starting fresh…")
		compactCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		summary, turnCount, sumErr := h.CompactSession(compactCtx, sessionID, nil)
		cancel()
		if sumErr != nil {
			h.vlog("compaction failed for session %s: %v", sessionID, sumErr)
		} else if summary == "" && turnCount > 0 {
			// History existed but the summarizer returned nothing (e.g. a
			// retired model). Surface it so the fresh retry's lack of prior
			// context is explained rather than silently lost.
			h.vlog("compaction returned empty summary for session %s despite %d stored turns; retrying without prior context", sessionID, turnCount)
			_ = h.store.AddConversationTurn(sessionID, "system",
				"Could not summarize prior conversation before restarting; continuing without earlier context.")
		}
		// Retry as a CREATE against a fresh underlying agent session id (the old
		// one is gone; reusing it can collide on agents that treat --session-id
		// as create-only).
		newAgentID := initialAgentSessionID(params.Agent, newAgentSessionID())
		_ = h.store.SetAgentSessionID(sessionID, newAgentID)
		params.AgentSessionID = newAgentID
		params.Resume = false
		if summary != "" {
			params.SystemPrompt += "\n\n<prior-session-summary>\n" + summary + "\n</prior-session-summary>"
		}
		result, err = h.runAuxiliary(ctx, params)
		if ctx.Err() == nil && result != nil && result.AgentSessionID != "" {
			if persistErr := h.store.SetAgentSessionID(sessionID, result.AgentSessionID); persistErr != nil {
				h.vlog("failed to persist recovered agent session id for session %s: %v", sessionID, persistErr)
			}
		}
	}
	if ctx.Err() != nil {
		h.vlog("discarding canceled agent run for session %s", sessionID)
		return
	}
	if err != nil {
		h.vlog("agent error for session %s: %v", sessionID, err)
		h.logAgentFailure(sessionID, params.Agent, err)
		// Surface the error as a conversation turn so the user can see it.
		errMsg := agentFailureMessage(params, err)

		_ = h.store.AddConversationTurn(sessionID, "system", errMsg)
		reason := []rune(errMsg)
		if len(reason) > 1000 {
			reason = reason[:1000]
		}
		if _, _, persistErr := h.setAttention(sessionID, "failed", string(reason), "daemon"); persistErr != nil {
			h.errorLog("failed to persist execution failure: session=%s error=%v", sessionID, persistErr)
		}
		_ = h.store.UpdateSessionStatus(sessionID, store.StateIdle)
		if params.OperationID != "" {
			_, _ = h.store.UpdateClientOperationStatus(sessionID, params.OperationID, store.OperationRunning, store.OperationFailed, map[string]interface{}{
				"session_id": sessionID, "accepted": false, "completed": false, "status": store.OperationFailed, "operation_id": params.OperationID,
			})
		}

		// Notify hem that session became idle after error.
		if h.notifyWriter != nil {
			_ = h.notifyWriter.SendAsync(envelope.EventSessionStateChanged, sessionID, map[string]string{
				"status": store.StateIdle,
				"reason": "agent_error",
			})
			_ = h.notifyWriter.SendAsync(envelope.EventChatStatus, sessionID, map[string]string{
				"status": store.StateIdle,
				"reason": "agent_error",
			})
		}
		return
	}
	if result.OpenCodeRecovery != "" && h.errorLog != nil {
		h.errorLog("opencode run recovered: session=%s source=%s", sessionID, result.OpenCodeRecovery)
	}
	// Parse and create any <schedule> tags from agent output.
	responseText := h.extractAttentionTags(sessionID, h.parseAndCreateSchedules(sessionID, result.Text))

	// Dedupe (Claude only): the Claude streaming parser saves each text block
	// as an intermediate `agent_text` turn, and the final `result` event often
	// duplicates the last block. Drop that trailing duplicate before adding the
	// assistant turn. The Copilot parser persists only *preamble* narration as
	// `agent_text` (never the reply text), so its reply won't match a trailing
	// agent_text turn and this is effectively a no-op for Copilot sessions.
	if dropped, _ := h.store.DeleteLastTurnIfMatches(sessionID, "agent_text", responseText); dropped {
		h.vlog("dedup: removed trailing agent_text turn matching final response for session %s", sessionID)
	}

	// Skip storing an empty assistant turn: when the agent's last action is
	// a tool call (or it otherwise finishes without producing a final text
	// block), result.Text is empty. The chain-of-thought already captured
	// whatever the agent produced via agent_text turns, so an empty
	// assistant turn would just render as "(empty)" in the chat.
	resultPersisted := true
	if strings.TrimSpace(responseText) != "" {
		if err := h.store.AddConversationTurn(sessionID, "assistant", responseText); err != nil {
			resultPersisted = false
			h.vlog("failed to add conversation turn for session %s: %v", sessionID, err)
		}
	} else {
		h.vlog("skipping empty assistant turn for session %s (agent produced no final text)", sessionID)
	}
	if resultPersisted && !params.SuppressResultReady {
		if err := h.store.MarkSessionResult(sessionID); err != nil {
			h.errorLog("failed to persist completed result: session=%s error=%v", sessionID, err)
		}
	}

	// Mirror the response to an external channel when this run was routed there
	// (channel-originated message or a scheduled prompt with --channel). The
	// outbox drainer adds the "[<session name>]\n" prefix and performs the send.
	if params.ReplyChannelID != 0 && strings.TrimSpace(responseText) != "" {
		if err := h.store.EnqueueOutbox(params.ReplyChannelID, responseText); err != nil {
			h.vlog("failed to enqueue channel reply for session %s: %v", sessionID, err)
		}
	}

	h.vlog("agent completed for session %s", sessionID)
	if params.OperationID != "" {
		_, _ = h.store.UpdateClientOperationStatus(sessionID, params.OperationID, store.OperationRunning, store.OperationCompleted, map[string]interface{}{
			"session_id": sessionID, "accepted": true, "completed": true, "status": store.OperationCompleted, "operation_id": params.OperationID,
		})
	}

	// Record context usage for this turn so custom compaction can be triggered
	// at the configured threshold and clients can display usage. Claude reports
	// real token counts and its model's window; Copilot reports neither, so we
	// estimate from the stored transcript and fall back to a burned-in window.
	h.recordContextUsage(sessionID, params, result)
	if result.OpenCodeCost != 0 {
		if err := h.store.AddOpenCodeCost(sessionID, result.OpenCodeCost); err != nil {
			h.vlog("failed to record OpenCode cost for session %s: %v", sessionID, err)
		}
	}
	if params.MarkReady {
		if err := h.store.MarkScheduleResultReady(sessionID); err != nil {
			h.vlog("failed to mark scheduled result ready for session %s: %v", sessionID, err)
		}
	}

	h.continueQueuedPrompts(sessionID)
}

func (h *Handler) logAgentFailure(sessionID, agentName string, err error) {
	if h.errorLog == nil {
		return
	}
	var openCodeErr *agent.OpenCodeFailure
	if errors.As(err, &openCodeErr) {
		h.errorLog("agent run failed: session=%s agent=%s %s", sessionID, agentName, openCodeErr)
		return
	}
	message := strings.SplitN(err.Error(), "\n", 2)[0]
	h.errorLog("agent run failed: session=%s agent=%s error=%s", sessionID, agentName, message)
}

func suppressPromptResultReady(source, sourceSessionID string, markReady bool) bool {
	return !markReady && (sourceSessionID != "" || source == "callback" || source == "scheduled")
}

func (h *Handler) continueQueuedPrompts(sessionID string) {
	// Check for queued prompts before going idle. Drain one override-group at a
	// time: prompts sharing the same per-prompt model/effort override are
	// processed together, and the next group (if any) is handled by the
	// recursive drain at the end of this run. This honors distinct overrides
	// without re-inserting prompts, so queue order is always preserved.
	group, err := h.store.DrainQueueGroup(sessionID)
	if err != nil {
		h.vlog("failed to drain queue for session %s: %v", sessionID, err)
		if err := h.store.UpdateSessionStatus(sessionID, store.StateIdle); err != nil {
			h.vlog("failed to release session %s after queue failure: %v", sessionID, err)
		}
		return
	}

	if len(group) > 0 {
		h.vlog("processing %d queued prompt(s) for session %s", len(group), sessionID)

		// Re-fetch session for latest settings.
		sess, err := h.store.GetSession(sessionID)
		if err != nil || sess == nil {
			h.vlog("failed to get session %s for queued continuation: %v", sessionID, err)
			_ = h.store.UpdateSessionStatus(sessionID, store.StateIdle)
			return
		}

		first := group[0]
		if first.OperationID != "" {
			if ok, err := h.store.UpdateClientOperationStatus(sessionID, first.OperationID, store.OperationQueued, store.OperationRunning, map[string]interface{}{
				"session_id": sessionID, "accepted": true, "completed": false, "status": store.OperationRunning, "operation_id": first.OperationID,
			}); err != nil || !ok {
				h.vlog("failed to transition queued operation %s for session %s: %v", first.OperationID, sessionID, err)
				_ = h.store.UpdateSessionStatus(sessionID, store.StateIdle)
				return
			}
		}

		// Process each prompt in the group as its own conversation turn.
		texts := make([]string, 0, len(group))
		suppressResultReady := true
		for _, qp := range group {
			suppressResultReady = suppressResultReady && suppressPromptResultReady(qp.Source, qp.SourceSessionID, qp.MarkReady)
			role := "user"
			if qp.Source == "scheduled" {
				role = "scheduled"
			} else if qp.Source == "callback" {
				role = "callback"
			}
			if err := h.store.AddConversationTurnFrom(sessionID, role, qp.Prompt, qp.SourceSessionID, qp.SourceName); err != nil {
				h.vlog("failed to add queued conversation turn for session %s: %v", sessionID, err)
				if qp.OperationID != "" {
					_, _ = h.store.UpdateClientOperationStatus(sessionID, qp.OperationID, store.OperationRunning, store.OperationFailed, map[string]interface{}{
						"session_id": sessionID, "accepted": false, "completed": false, "status": store.OperationFailed, "operation_id": qp.OperationID,
					})
				}
				_ = h.store.UpdateSessionStatus(sessionID, store.StateIdle)
				return
			}
			texts = append(texts, qp.Prompt)
		}
		h.notifyQueueChanged(sessionID)

		// A per-prompt override (when present) wins over the session default.
		effModel := sess.Model
		if first.Model != "" {
			effModel = first.Model
		}
		effEffort := sess.Effort
		if first.Effort != "" {
			effEffort = first.Effort
		}
		effTier := sess.ContextTier
		if first.ContextTier != "" {
			effTier = first.ContextTier
		}

		// Continue with this group's prompts joined for the agent.
		combinedPrompt := strings.Join(texts, "\n")

		// If custom compaction is enabled and the context has grown past the
		// threshold, compact before handling this group, seeding the fresh
		// underlying session with these prompts (automatic compaction provides
		// the next prompt rather than "await instructions").
		if h.shouldCompact(sess) {
			h.vlog("context threshold reached for session %s; auto-compacting before queued group", sessionID)
			h.runCompactionWithParams(sessionID, combinedPrompt, effModel, effEffort, compactionContinue, agent.RunParams{
				ContextTier: first.ContextTier, ReplyChannelID: first.ReplyChannelID, MarkReady: first.MarkReady,
				SuppressResultReady: suppressResultReady,
			})
			return
		}

		h.startAgent(sessionID, agent.RunParams{
			SessionID:           sessionID,
			Agent:               sess.Agent,
			Prompt:              combinedPrompt,
			SystemPrompt:        sess.SystemPrompt,
			Model:               effModel,
			Effort:              effEffort,
			ContextTier:         effTier,
			Yolo:                sess.Yolo,
			Path:                sess.Path,
			Resume:              true,
			ReplyChannelID:      first.ReplyChannelID,
			MarkReady:           first.MarkReady,
			SuppressResultReady: suppressResultReady,
			OperationID:         first.OperationID,
		})
		return
	}

	// Notify hem that session became idle after completion.
	if h.notifyWriter != nil {
		_ = h.notifyWriter.SendAsync(envelope.EventSessionStateChanged, sessionID, map[string]string{
			"status": store.StateIdle,
			"reason": "completed",
		})
		_ = h.notifyWriter.SendAsync(envelope.EventChatStatus, sessionID, map[string]string{
			"status": store.StateIdle,
			"reason": "completed",
		})
	}
}

func (h *Handler) listSessions(_ context.Context, cmd *envelope.Command) *envelope.Response {
	sessions, err := h.store.ListSessions()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to list sessions: %v", err))
	}

	infos := make([]envelope.SessionInfo, 0, len(sessions))
	for _, s := range sessions {
		info := envelope.SessionInfo{
			SessionReport: s.SessionReport,
			SessionID:     s.SessionID,
			Name:          s.Name,
			Status:        s.Status,
			Agent:         s.Agent,
			Model:         s.Model,
			CreatedAt:     s.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
			Revision:      s.Revision, Generation: s.Generation,
			ResultRevision: s.ResultRevision,
		}
		// Use the last conversation turn as last_accessed, falling back to
		// the session's updated_at (which tracks status changes like working→idle).
		if ts, err := h.store.GetSessionTimestamps(s.SessionID); err == nil && ts != nil {
			info.LastAccessed = ts.LastTurn.UTC().Format("2006-01-02T15:04:05Z")
		}
		if info.LastAccessed == "" {
			info.LastAccessed = s.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z")
		}
		if !s.ScheduleReadyAt.IsZero() {
			info.ScheduleReadyAt = s.ScheduleReadyAt.UTC().Format("2006-01-02T15:04:05Z")
		}
		infos = append(infos, info)
	}

	return envelope.SuccessResponse(cmd.RequestID, infos)
}

func (h *Handler) getSession(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data struct {
		envelope.SessionIDData
		Questionnaires bool `json:"questionnaires"`
	}
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	detail := envelope.SessionDetail{
		SessionReport:             sess.SessionReport,
		SessionID:                 sess.SessionID,
		Name:                      sess.Name,
		Status:                    sess.Status,
		Agent:                     sess.Agent,
		SystemPrompt:              sess.SystemPrompt,
		Model:                     sess.Model,
		Effort:                    sess.Effort,
		ContextTier:               sess.ContextTier,
		Yolo:                      sess.Yolo,
		Path:                      sess.Path,
		CompactionMode:            sess.CompactionMode,
		CompactionThresholdTokens: envelope.EffectiveCompactionThresholdTokens(sess.CompactionThresholdTokens, sess.ContextTier),
		Environment:               sessionEnvironmentForDetail(sess.Environment),
		ContextTokens:             sess.ContextTokens,
		ContextWindow:             sess.ContextWindow,
		OpenCodeCost:              sess.OpenCodeCost,
		Revision:                  sess.Revision,
		Generation:                sess.Generation,
	}
	capabilities, err := h.gadgetCapabilities(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
	}
	detail.GadgetCapabilities = &capabilities
	if data.Questionnaires {
		cards, err := h.store.PendingQuestionnaires(data.SessionID)
		if err != nil {
			h.errorLog("list questionnaires for session %s: %v", data.SessionID, err)
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "failed to list questionnaires")
		}
		detail.Questionnaires = &cards
	}

	if ts, err := h.store.GetSessionTimestamps(data.SessionID); err == nil && ts != nil {
		detail.LastAccessed = ts.LastTurn.UTC().Format("2006-01-02T15:04:05Z")
	}

	return envelope.SuccessResponse(cmd.RequestID, detail)
}

func (h *Handler) getSessionConversation(ctx context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.GetConversationData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}
	offset, chunkStart, err := cursorPosition(data.Cursor, sess.Generation)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}

	total, err := h.store.GetConversationCount(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to count conversation: %v", err))
	}

	var turns []*store.ConversationTurn
	if data.All {
		// Never materialize an unbounded transcript for a wire read. Full
		// transcript consumers use the same paginated path repeatedly.
		turns, err = h.store.GetConversationPaginated(data.SessionID, 100, data.From+offset)
	} else {
		count := data.Count
		if count <= 0 {
			count = 10
		}
		turns, err = h.store.GetConversationPaginated(data.SessionID, count, data.From+offset)
	}
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get conversation: %v", err))
	}

	maxBytes := data.MaxBytes
	if maxBytes <= 0 || maxBytes > 4*1024*1024 {
		maxBytes = 1024 * 1024
	}
	conversation, nextCursor, hasMore, _, err := boundedConversation(data.SessionID, turns, total, sess.Revision, sess.Generation, data.From+offset, chunkStart, maxBytes, false)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.SessionConversation{
		SessionReport: sess.SessionReport,
		SessionID:     data.SessionID,
		Conversation:  conversation,
		Total:         total,
		Revision:      sess.Revision,
		Generation:    sess.Generation,
		NextCursor:    nextCursor,
		HasMore:       hasMore,
	})
}

func (h *Handler) reconcileSession(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.GetConversationData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}
	total, err := h.store.GetConversationCount(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to count conversation: %v", err))
	}
	offset, chunkStart, err := cursorPosition(data.Cursor, sess.Generation)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	if data.Revision == sess.Revision && data.Generation == sess.Generation {
		return envelope.SuccessResponse(cmd.RequestID, envelope.SessionReconcile{
			SessionReport: sess.SessionReport,
			SessionID:     data.SessionID, Total: total, Revision: sess.Revision, Generation: sess.Generation,
		})
	}
	turns, err := h.store.GetConversationPaginated(data.SessionID, 100, offset)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to reconcile conversation: %v", err))
	}
	conversation, nextCursor, hasMore, _, err := boundedConversation(data.SessionID, turns, total, sess.Revision, sess.Generation, offset, chunkStart, maxConversationResponseBytes, true)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	return envelope.SuccessResponse(cmd.RequestID, envelope.SessionReconcile{
		SessionReport: sess.SessionReport,
		SessionID:     data.SessionID, Conversation: conversation, Total: total,
		Revision: sess.Revision, Generation: sess.Generation,
		ResetRequired: data.Generation != 0 && data.Generation != sess.Generation,
		Truncated:     hasMore,
		NextCursor:    nextCursor,
		HasMore:       hasMore,
	})
}

func (h *Handler) listSessionSkills(ctx context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.SessionIDData
	if err := json.Unmarshal(cmd.Data, &data); err != nil || data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}
	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "could not load session")
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, "session not found")
	}
	if sess.Agent != "copilot" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "skill discovery is only supported for Copilot sessions")
	}
	env, err := sessionEnvironment(sess)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "could not load session environment")
	}
	skills, err := agent.ListCopilotSkills(ctx, sess.Path, env)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
	}
	return envelope.SuccessResponse(cmd.RequestID, skills)
}

func (h *Handler) getSessionActivity(ctx context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.SessionActivityData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	events := h.runner.GetActivity(data.SessionID)
	// Convert agent.ActivityEvent to envelope.ActivityEvent.
	activity := make([]envelope.ActivityEvent, len(events))
	for i, ev := range events {
		activity[i] = envelope.ActivityEvent{
			Type:      ev.Type,
			Summary:   ev.Summary,
			Timestamp: ev.Timestamp,
		}
	}

	result := envelope.SessionActivityResponse{
		SessionID: data.SessionID,
		Activity:  activity,
	}
	if data.Queue {
		queue, err := h.store.ListOperatorQueuedPrompts(data.SessionID)
		if err != nil {
			h.errorLog("could not list queued messages: session=%s error=%v", data.SessionID, err)
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "could not load queued messages")
		}
		result.Queue = queue
	}
	if data.Todos {
		sess, err := h.store.GetSession(data.SessionID)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "could not load session")
		}
		if sess != nil && sess.Status == store.StateWorking && (sess.Agent == "copilot" || sess.Agent == "opencode") {
			todos := envelope.SessionTodos{Unavailable: true}
			env, err := sessionEnvironment(sess)
			if err == nil {
				readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				todos, err = h.runner.ReadSessionTodos(readCtx, agent.RunParams{
					SessionID: sess.SessionID, AgentSessionID: sess.AgentSessionID,
					Agent: sess.Agent, Path: sess.Path, Environment: env,
				})
			}
			if err != nil {
				todos.Unavailable = true
			}
			result.Todos = &todos
		}
	}
	return envelope.SuccessResponse(cmd.RequestID, result)
}

func (h *Handler) deleteSession(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.SessionIDData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if !sessionIDPattern.MatchString(data.SessionID) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id must be a canonical UUID")
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}
	h.stopSessionCommandJobs(data.SessionID)

	// A command job can claim an idle session while deletion is waiting for
	// its process to exit; stop any newly launched callback run as well.
	h.cancelActiveRun(data.SessionID)
	if err := h.runner.Stop(data.SessionID); err != nil {
		h.errorLog("failed to stop agent before deleting session %s: %v", data.SessionID, err)
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to stop agent: %v", err))
	}

	h.artifactsMu.Lock()
	defer h.artifactsMu.Unlock()
	if h.dataDir != "" {
		artifactSessionDir, err := h.sessionDirPath(data.SessionID)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
		}
		if err := os.RemoveAll(filepath.Join(artifactSessionDir, "artifacts")); err != nil {
			h.errorLog("failed to delete artifacts for session %s: %v", data.SessionID, err)
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "failed to delete session artifacts")
		}
	}
	root, err := scratchRoot()
	if err == nil {
		err = removeScratchWorkspace(root, data.SessionID)
	}
	if err != nil {
		h.errorLog("failed to resolve or delete scratch workspace for %s: %v", data.SessionID, err)
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "failed to delete scratch workspace")
	}
	if err := h.store.DeleteSession(data.SessionID); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to delete session: %v", err))
	}
	if h.notifyWriter != nil {
		_ = h.notifyWriter.SendAsync(envelope.EventChatStatus, data.SessionID, map[string]interface{}{
			"status": "deleted", "reset_required": true,
			"revision": sess.Revision + 1, "generation": sess.Generation + 1,
		})
	}
	h.revokeGadgetToken(data.SessionID)

	// Clean up the per-session persistent dir (best-effort).
	if dir, err := h.sessionDirPath(data.SessionID); err != nil {
		h.vlog("deleteSession: invalid session ID %q: %v", data.SessionID, err)
	} else {
		if err := os.RemoveAll(dir); err != nil {
			h.vlog("deleteSession: failed to remove session dir %s: %v", dir, err)
		}
	}

	return envelope.SuccessResponse(cmd.RequestID, map[string]string{"session_id": data.SessionID})
}

func (h *Handler) updateSession(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.UpdateSessionData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}
	if data.CompactionThresholdTokens != nil {
		if err := envelope.ValidateCompactionThresholdTokens(*data.CompactionThresholdTokens); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
	}

	// Validate path if provided.
	if data.Path != nil && *data.Path != "" {
		if _, err := os.Stat(*data.Path); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidPath, fmt.Sprintf("path does not exist: %s", *data.Path))
		}
	}
	var environment *string
	if data.Environment != nil {
		encoded, err := validateEnvironment(*data.Environment)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
		environment = &encoded
	}
	var route *string
	if data.GadgetRoute != nil {
		encoded, err := validateGadgetRoute(*data.GadgetRoute)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
		route = &encoded
	}
	var capabilities *string
	if data.GadgetCapabilities != nil {
		current, err := h.gadgetCapabilities(data.SessionID)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
		value, err := patchedGadgetCapabilities(cmd.Data, current)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
		capabilities = &value
	}
	if err := h.store.UpdateSessionFieldsWithCompactionThresholdTokens(data.SessionID, data.Name, data.SystemPrompt, data.Model, data.Effort, data.ContextTier, data.Path, data.CompactionMode, data.CompactionThresholdTokens, environment, route, data.Yolo, capabilities); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to update session: %v", err))
	}

	return envelope.SuccessResponse(cmd.RequestID, map[string]string{"session_id": data.SessionID})
}

// memNodePayload converts an authoritative memory node to its protocol payload.
func memNodePayload(n *memory.Node, withBody bool) envelope.MemoryNodePayload {
	p := envelope.MemoryNodePayload{Path: n.Path, Description: n.Description, CreatedAt: n.CreatedAt, UpdatedAt: n.UpdatedAt}
	if n.ReviewAfter != nil {
		p.ReviewAfter = *n.ReviewAfter
	}
	if withBody {
		p.Body = n.Body
	}
	return p
}

func (h *Handler) showMemory(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.ShowMemoryData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}
	memDir := h.memoryDir(data.SessionID)
	if memDir == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "no session directory available")
	}

	resp := envelope.ShowMemoryResponse{SessionID: data.SessionID, Path: data.Path}
	if strings.TrimSpace(data.Path) == "" {
		outline, err := memory.Outline(memDir)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
		}
		resp.Outline = outline
		// Surface the root README itself (with body) so clients can show and
		// edit the root note. It has an empty path, which the node branch below
		// can't be reached for, so include it here in the overview response.
		if root, gerr := memory.Get(memDir, ""); gerr == nil && root != nil {
			payload := memNodePayload(root, true)
			resp.Node = &payload
		}
		nodes, err := memory.List(memDir)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
		}
		for _, n := range nodes {
			// Skip the root here (empty path) — it's returned as resp.Node
			// above; resp.Nodes lists only the named, drill-into child nodes.
			if n.Path == "" {
				continue
			}
			resp.Nodes = append(resp.Nodes, memNodePayload(n, false))
		}
		return envelope.SuccessResponse(cmd.RequestID, resp)
	}

	path, err := memory.NormalizePath(data.Path)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	node, err := memory.Get(memDir, path)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
	}
	if node == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("no memory node at %q", path))
	}
	payload := memNodePayload(node, true)
	resp.Node = &payload
	children, err := memory.Children(memDir, path)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
	}
	for _, c := range children {
		resp.Children = append(resp.Children, memNodePayload(c, false))
	}
	return envelope.SuccessResponse(cmd.RequestID, resp)
}

func (h *Handler) listMemory(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.ListMemoryData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}
	memDir := h.memoryDir(data.SessionID)
	if memDir == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "no session directory available")
	}

	parent := ""
	if strings.TrimSpace(data.Path) != "" {
		p, err := memory.NormalizePath(data.Path)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
		parent = p
	}
	children, err := memory.Children(memDir, parent)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
	}
	resp := envelope.ListMemoryResponse{SessionID: data.SessionID, Path: parent}
	for _, c := range children {
		resp.Children = append(resp.Children, memNodePayload(c, false))
	}
	return envelope.SuccessResponse(cmd.RequestID, resp)
}

func (h *Handler) searchMemory(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.SearchMemoryData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}
	if strings.TrimSpace(data.Query) == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "query is required")
	}
	memDir := h.memoryDir(data.SessionID)
	if memDir == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "no session directory available")
	}

	nodes, err := memory.Search(memDir, data.Query)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, err.Error())
	}
	resp := envelope.SearchMemoryResponse{SessionID: data.SessionID, Query: data.Query}
	for _, n := range nodes {
		resp.Results = append(resp.Results, memNodePayload(n, true))
	}
	return envelope.SuccessResponse(cmd.RequestID, resp)
}

func (h *Handler) updateMemory(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.UpdateMemoryData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}
	if data.Path == nil || (*data.Path != "" && strings.TrimSpace(*data.Path) == "") {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "path is required (use an empty string for the root)")
	}
	memDir := h.memoryDir(data.SessionID)
	if memDir == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "no session directory available")
	}

	// Body is authoritative for the file model. For backward compatibility with
	// callers that still split Title/Description from Body, fold them into the
	// note so nothing is lost.
	body := data.Body
	if data.Title != "" || data.Description != "" {
		var hb strings.Builder
		if data.Title != "" {
			hb.WriteString("# " + data.Title + "\n\n")
		}
		if data.Description != "" {
			hb.WriteString(data.Description + "\n\n")
		}
		hb.WriteString(body)
		body = hb.String()
	}
	path, err := memory.SetWithReview(memDir, *data.Path, body, data.ReviewAfter)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	return envelope.SuccessResponse(cmd.RequestID, envelope.MemoryWriteResponse{
		SessionID: data.SessionID,
		Path:      path,
	})
}

func (h *Handler) deleteMemory(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.DeleteMemoryData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}
	if strings.TrimSpace(data.Path) == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "path is required")
	}
	memDir := h.memoryDir(data.SessionID)
	if memDir == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "no session directory available")
	}

	deleted, err := memory.Delete(memDir, data.Path, data.Recursive)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	path, _ := memory.NormalizePath(data.Path)
	return envelope.SuccessResponse(cmd.RequestID, envelope.MemoryWriteResponse{
		SessionID: data.SessionID,
		Path:      path,
		Deleted:   deleted,
	})
}

func (h *Handler) executeCommand(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.ExecuteCommandData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.Command == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "command is required")
	}

	if data.Path != "" {
		if _, err := os.Stat(data.Path); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidPath, fmt.Sprintf("path does not exist: %s", data.Path))
		}
	}

	var shellCmd *exec.Cmd
	if runtime.GOOS == "windows" {
		shellCmd = exec.Command("cmd", "/C", data.Command)
	} else {
		shellCmd = exec.Command("sh", "-c", data.Command)
	}
	if data.Path != "" {
		shellCmd.Dir = data.Path
	}
	output, err := shellCmd.CombinedOutput()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to execute command: %v", err))
		}
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.ExecuteCommandResponse{
		Output:   string(output),
		ExitCode: exitCode,
	})
}

func (h *Handler) getVersion(cmd *envelope.Command) *envelope.Response {
	return envelope.SuccessResponse(cmd.RequestID, map[string]string{"version": h.version})
}

const (
	defaultLogLines       = 100
	maxLogLines           = 10_000
	maxLogTailBytes int64 = 2 * 1024 * 1024
)

func (h *Handler) getLogs(cmd *envelope.Command) *envelope.Response {
	var data envelope.GetLogsData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.Lines == 0 {
		data.Lines = defaultLogLines
	}
	if data.Lines < 1 || data.Lines > maxLogLines {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest,
			fmt.Sprintf("lines must be between 1 and %d", maxLogLines))
	}
	if h.logFile == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "daemon log file is not configured")
	}

	result, err := tailLogFile(h.logFile, data.Lines)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("read daemon log: %v", err))
	}
	return envelope.SuccessResponse(cmd.RequestID, result)
}

func tailLogFile(path string, lineCount int) (envelope.GetLogsResponse, error) {
	f, err := os.Open(path)
	if err != nil {
		return envelope.GetLogsResponse{}, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return envelope.GetLogsResponse{}, err
	}
	if info.Size() == 0 {
		return envelope.GetLogsResponse{}, nil
	}

	readSize := min(info.Size(), maxLogTailBytes)
	start := info.Size() - readSize
	buf := make([]byte, readSize)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return envelope.GetLogsResponse{}, err
	}

	truncated := start > 0
	if start > 0 {
		if firstNewline := bytes.IndexByte(buf, '\n'); firstNewline >= 0 {
			buf = buf[firstNewline+1:]
		}
	}

	content := strings.TrimSuffix(string(buf), "\n")
	if content == "" {
		return envelope.GetLogsResponse{Truncated: truncated}, nil
	}
	lines := strings.Split(content, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	if len(lines) > lineCount {
		lines = lines[len(lines)-lineCount:]
	}
	content = strings.Join(lines, "\n")
	return envelope.GetLogsResponse{
		Content:   content,
		Lines:     len(lines),
		Truncated: truncated,
	}, nil
}

func (h *Handler) checkAgents(cmd *envelope.Command) *envelope.Response {
	knownAgents := []string{"claude", "copilot", "opencode"}
	var agents []envelope.AgentAvailability
	for _, name := range knownAgents {
		a := envelope.AgentAvailability{Name: name}
		if path, err := agent.FindAgent(name); err == nil {
			a.Found = true
			a.Path = path
		}
		agents = append(agents, a)
	}
	return envelope.SuccessResponse(cmd.RequestID, envelope.CheckAgentsResponse{Agents: agents})
}

func (h *Handler) updateStatus(cmd *envelope.Command) *envelope.Response {
	if h.updateStatusFunc == nil {
		return envelope.SuccessResponse(cmd.RequestID, envelope.UpdateStatusResponse{
			CurrentVersion: h.version,
			Status:         "disabled",
		})
	}
	return envelope.SuccessResponse(cmd.RequestID, h.updateStatusFunc())
}

func (h *Handler) checkUpdate(cmd *envelope.Command) *envelope.Response {
	if h.triggerUpdateFunc == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "auto-update is disabled on this moneypenny")
	}
	queued := h.triggerUpdateFunc()
	return envelope.SuccessResponse(cmd.RequestID, envelope.CheckUpdateResponse{
		Queued: queued,
	})
}

func (h *Handler) forceUpdate(cmd *envelope.Command) *envelope.Response {
	if h.forceUpdateFunc == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "remote force-update is disabled on this moneypenny")
	}
	return envelope.SuccessResponse(cmd.RequestID, envelope.ForceUpdateResponse{Queued: h.forceUpdateFunc()})
}

func (h *Handler) listModels(ctx context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.ListModelsData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	agentName := data.Agent
	if agentName == "" {
		agentName = "claude"
	}

	var models []envelope.ModelInfo
	switch agentName {
	case "claude":
		models = claudeModels()
	case "copilot":
		if data.Refresh {
			var err error
			models, err = copilotModelsRefresh(ctx)
			if err != nil {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("copilot model discovery failed: %v", err))
			}
		} else {
			models = copilotModels()
		}
	case "opencode":
		if data.Refresh {
			models = openCodeModels()
			if len(models) == 0 {
				return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "opencode model discovery returned no models")
			}
		} else {
			opencodeModelMu.Lock()
			if !opencodeModelRefreshing {
				opencodeModelRefreshing = true
				go func() {
					openCodeModels()
					opencodeModelMu.Lock()
					opencodeModelRefreshing = false
					opencodeModelMu.Unlock()
				}()
			}
			opencodeModelMu.Unlock()
			models = nil
		}
	default:
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("unknown agent: %s", agentName))
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.ListModelsResponse{
		Agent:  agentName,
		Models: models,
	})
}

// claudeModels returns known Claude model aliases.
// Claude CLI doesn't have a model listing command, so we use known aliases.
func claudeModels() []envelope.ModelInfo {
	return []envelope.ModelInfo{
		{Name: "sonnet", Value: "sonnet"},
		{Name: "opus", Value: "opus"},
		{Name: "haiku", Value: "haiku"},
	}
}

// openCodeModels reads OpenCode's authoritative provider/model identifiers.
func openCodeModels() []envelope.ModelInfo {
	path, err := agent.FindAgent("opencode")
	if err != nil {
		log.Printf("opencode models: opencode not found: %v", err)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "models")
	cmd.Env = agent.PrependToPath(os.Environ(), filepath.Dir(path))
	out, err := cmd.Output()
	if err != nil {
		log.Printf("opencode models: command failed: %v", err)
		return nil
	}
	var models []envelope.ModelInfo
	for _, line := range strings.Fields(string(out)) {
		if !strings.Contains(line, "/") {
			continue
		}
		models = append(models, envelope.ModelInfo{Name: line, Value: line})
	}
	return models
}

// Copilot model cache (querying is slow, ~10-20s).
var (
	copilotModelMu          sync.Mutex
	copilotModelRefresh     *copilotRefresh
	opencodeModelMu         sync.Mutex
	opencodeModelRefreshing bool
	copilotModelCache       []envelope.ModelInfo
	copilotModelCacheTime   time.Time
	copilotModelCacheTTL    = 24 * time.Hour
	copilotDiscover         = discoverCopilotModels
)

type copilotRefresh struct {
	done   chan struct{}
	models []envelope.ModelInfo
	err    error
}

// copilotModels returns the cached catalog and starts discovery if it is stale.
func copilotModels() []envelope.ModelInfo {
	copilotModelMu.Lock()
	if len(copilotModelCache) > 0 && time.Since(copilotModelCacheTime) < copilotModelCacheTTL {
		models := append([]envelope.ModelInfo(nil), copilotModelCache...)
		copilotModelMu.Unlock()
		return models
	}
	if copilotModelRefresh != nil {
		models := append([]envelope.ModelInfo(nil), copilotModelCache...)
		copilotModelMu.Unlock()
		return models
	}
	stale := append([]envelope.ModelInfo(nil), copilotModelCache...)
	startCopilotRefreshLocked(context.Background())
	copilotModelMu.Unlock()
	return stale
}

func startCopilotRefreshLocked(ctx context.Context) *copilotRefresh {
	refresh := &copilotRefresh{done: make(chan struct{})}
	copilotModelRefresh = refresh
	go func() {
		models, err := copilotDiscover(ctx)
		if err != nil {
			log.Printf("copilot models: %v", err)
		}
		copilotModelMu.Lock()
		refresh.models = append([]envelope.ModelInfo(nil), models...)
		refresh.err = err
		if err == nil && len(models) > 0 {
			copilotModelCache = append([]envelope.ModelInfo(nil), models...)
			copilotModelCacheTime = time.Now()
		}
		copilotModelRefresh = nil
		close(refresh.done)
		copilotModelMu.Unlock()
	}()
	return refresh
}

func discoverCopilotModels(ctx context.Context) ([]envelope.ModelInfo, error) {
	path, err := agent.FindAgent("copilot")
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--headless", "--stdio")
	cmd.Env = agent.PrependToPath(os.Environ(), filepath.Dir(path))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer stdout.Close()
	stopRead := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stopRead()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting Copilot catalog query: %w", err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()

	const request = `{"jsonrpc":"2.0","id":1,"method":"models.list","params":{}}`
	if _, err := fmt.Fprintf(stdin, "Content-Length: %d\r\n\r\n%s", len(request), request); err != nil {
		return nil, fmt.Errorf("sending Copilot catalog query: %w", err)
	}
	// Older SDK servers cancel the request if stdin closes before the reply.
	models, err := readCopilotModelCatalog(stdout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return models, nil
}

func readCopilotModelCatalog(stdout io.Reader) ([]envelope.ModelInfo, error) {
	reader := bufio.NewReader(io.LimitReader(stdout, 8<<20))
	header, err := textproto.NewReader(reader).ReadMIMEHeader()
	if err != nil {
		return nil, fmt.Errorf("reading Copilot model catalog header: %w", err)
	}
	size, err := strconv.Atoi(header.Get("Content-Length"))
	if err != nil || size <= 0 || size > 8<<20 {
		return nil, fmt.Errorf("invalid Copilot model catalog response length")
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, fmt.Errorf("reading Copilot model catalog body: %w", err)
	}
	var response struct {
		ID      int
		JSONRPC string
		Error   *struct {
			Code    int
			Message string
		}
		Result struct {
			Models []struct{ ID, Name string }
		}
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("decoding Copilot model catalog: %w", err)
	}
	if response.JSONRPC != "2.0" || response.ID != 1 {
		return nil, fmt.Errorf("unexpected Copilot model catalog response")
	}
	if response.Error != nil {
		return nil, fmt.Errorf("Copilot models.list (%d): %s", response.Error.Code, response.Error.Message)
	}
	models := make([]envelope.ModelInfo, 0, len(response.Result.Models))
	seen := make(map[string]bool)
	for _, model := range response.Result.Models {
		if model.ID == "" {
			return nil, fmt.Errorf("Copilot model catalog entry has no ID")
		}
		if seen[model.ID] {
			continue
		}
		seen[model.ID] = true
		if model.Name == "" {
			model.Name = model.ID
		}
		models = append(models, envelope.ModelInfo{Name: model.Name, Value: model.ID})
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("Copilot model catalog returned no models")
	}
	return models, nil
}

func copilotModelsRefresh(ctx context.Context) ([]envelope.ModelInfo, error) {
	copilotModelMu.Lock()
	refresh := copilotModelRefresh
	if refresh == nil {
		refresh = startCopilotRefreshLocked(ctx)
	}
	copilotModelMu.Unlock()
	select {
	case <-refresh.done:
		copilotModelMu.Lock()
		models, err := append([]envelope.ModelInfo(nil), refresh.models...), refresh.err
		copilotModelMu.Unlock()
		if err == nil && len(models) == 0 {
			return nil, fmt.Errorf("no models parsed")
		}
		return models, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *Handler) stopSession(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.SessionIDData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	// Cancel publication before killing the launcher: an agent wrapper may
	// outlive its parent process long enough to return a late response.
	h.cancelActiveRun(data.SessionID)

	if err := h.runner.Stop(data.SessionID); err != nil {
		h.errorLog("failed to stop agent for session %s: %v", data.SessionID, err)
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to stop agent: %v", err))
	}

	// Drain queued prompts so they don't restart the session.
	_, _ = h.store.DrainQueue(data.SessionID)

	if err := h.store.UpdateSessionStatus(data.SessionID, store.StateIdle); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to update status: %v", err))
	}

	h.vlog("force-stopped session %s (was %s)", data.SessionID, sess.Status)
	h.notifyQueueChanged(data.SessionID)
	return envelope.SuccessResponse(cmd.RequestID, map[string]string{"session_id": data.SessionID})
}

func (h *Handler) importSession(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.ImportSessionData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.SessionID == "" || data.Name == "" || data.Agent == "" || data.Path == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id, name, agent, and path are required")
	}
	if !sessionIDPattern.MatchString(data.SessionID) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id must be a canonical UUID")
	}

	// Create session in store.
	sess := &store.Session{
		SessionID:      data.SessionID,
		Name:           data.Name,
		Agent:          data.Agent,
		SystemPrompt:   data.SystemPrompt,
		Yolo:           data.Yolo,
		Path:           data.Path,
		CompactionMode: data.CompactionMode,
	}
	if data.CompactionThresholdTokens != nil {
		if err := envelope.ValidateCompactionThresholdTokens(*data.CompactionThresholdTokens); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
		sess.CompactionThresholdTokens = *data.CompactionThresholdTokens
	}
	if err := h.store.CreateSession(sess); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionAlreadyExists, fmt.Sprintf("session already exists: %s", data.SessionID))
	}

	// Import conversation turns.
	for _, turn := range data.Conversation {
		if err := h.store.AddConversationTurn(data.SessionID, turn.Role, turn.Content); err != nil {
			h.vlog("failed to add imported conversation turn for session %s: %v", data.SessionID, err)
		}
	}

	h.vlog("imported session %s with %d conversation turns", data.SessionID, len(data.Conversation))

	return envelope.SuccessResponse(cmd.RequestID, map[string]interface{}{
		"session_id": data.SessionID,
		"turns":      len(data.Conversation),
	})
}

func (h *Handler) gitDiff(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.SessionIDData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}

	// Get session from store to find its working directory.
	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	// Run git diff (unstaged changes).
	diffCmd := exec.Command("git", "diff")
	diffCmd.Dir = sess.Path
	unstaged, err := diffCmd.Output()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to run git diff: %v", err))
	}

	// Run git diff --cached (staged changes).
	cachedCmd := exec.Command("git", "diff", "--cached")
	cachedCmd.Dir = sess.Path
	staged, err := cachedCmd.Output()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to run git diff --cached: %v", err))
	}

	// Find untracked files and generate diffs for them.
	untrackedCmd := exec.Command("git", "ls-files", "--others", "--exclude-standard")
	untrackedCmd.Dir = sess.Path
	untrackedOut, err := untrackedCmd.Output()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to list untracked files: %v", err))
	}
	var untrackedDiff string
	if len(untrackedOut) > 0 {
		files := strings.Split(strings.TrimSpace(string(untrackedOut)), "\n")
		for _, f := range files {
			if f == "" {
				continue
			}
			// git diff --no-index exits with code 1 when there are differences,
			// so we ignore the error and just use the output.
			newCmd := exec.Command("git", "diff", "--no-index", "--", "/dev/null", f)
			newCmd.Dir = sess.Path
			out, _ := newCmd.CombinedOutput()
			untrackedDiff += string(out)
		}
	}

	// Combine output.
	combined := string(unstaged) + string(staged) + untrackedDiff

	return envelope.SuccessResponse(cmd.RequestID, map[string]string{"diff": combined})
}

func (h *Handler) gitLog(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.SessionIDData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	logCmd := exec.Command("git", "log", "--oneline", "--graph", "--decorate", "-30")
	logCmd.Dir = sess.Path
	out, err := logCmd.CombinedOutput()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to run git log: %v", err))
	}

	return envelope.SuccessResponse(cmd.RequestID, map[string]string{"log": string(out)})
}

func (h *Handler) gitShow(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data struct {
		SessionID string `json:"session_id"`
		Hash      string `json:"hash"`
	}
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}
	if data.Hash == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "hash is required")
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	showCmd := exec.Command("git", "show", "--stat", "--patch", data.Hash)
	showCmd.Dir = sess.Path
	out, err := showCmd.CombinedOutput()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to run git show: %v", err))
	}

	return envelope.SuccessResponse(cmd.RequestID, map[string]string{"show": string(out)})
}

func (h *Handler) gitInfo(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.SessionIDData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	branchCmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	branchCmd.Dir = sess.Path
	out, err := branchCmd.Output()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get branch: %v", err))
	}

	return envelope.SuccessResponse(cmd.RequestID, map[string]string{"branch": strings.TrimSpace(string(out))})
}

func (h *Handler) listDirectory(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.ListDirectoryData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	path := data.Path
	if path == "" || path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			path = home
		} else {
			path = "/"
		}
	} else if len(path) > 1 && path[0] == '~' && path[1] == '/' {
		if home, err := os.UserHomeDir(); err == nil {
			path = home + path[1:]
		}
	}

	dirEntries, err := os.ReadDir(path)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidPath, fmt.Sprintf("cannot read directory: %v", err))
	}

	var entries []envelope.DirEntry
	for _, e := range dirEntries {
		// Skip hidden files/directories unless explicitly requested.
		if !data.ShowHidden && len(e.Name()) > 0 && e.Name()[0] == '.' {
			continue
		}
		entries = append(entries, envelope.DirEntry{
			Name:  e.Name(),
			IsDir: e.IsDir(),
		})
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.ListDirectoryResponse{
		Path:    path,
		Entries: entries,
	})
}

// createDirectory creates a new directory (including any missing parents) and
// returns its resolved absolute path. Used by the path browsers' "Add folder"
// action. The name is taken relative to the supplied path; absolute names and
// "~" expansion are also honoured so callers can pass a full target path.
func (h *Handler) createDirectory(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.CreateDirectoryData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	expand := func(p string) string {
		if p == "~" {
			if home, err := os.UserHomeDir(); err == nil {
				return home
			}
		} else if len(p) > 1 && p[0] == '~' && p[1] == '/' {
			if home, err := os.UserHomeDir(); err == nil {
				return home + p[1:]
			}
		}
		return p
	}

	base := expand(data.Path)
	name := strings.TrimSpace(data.Name)

	var target string
	if name != "" {
		// Reject path traversal / separators in the new folder name so a single
		// browser action can't escape the chosen directory.
		if strings.ContainsAny(name, "/\\") || name == ".." || name == "." {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "invalid folder name")
		}
		if base == "" {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "path is required")
		}
		target = filepath.Join(base, name)
	} else {
		// No name given: treat Path itself as the directory to create.
		target = expand(data.Path)
		if target == "" {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "path is required")
		}
	}

	if err := os.MkdirAll(target, 0o755); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("cannot create directory: %v", err))
	}

	if abs, err := filepath.Abs(target); err == nil {
		target = abs
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.CreateDirectoryResponse{Path: target})
}

func (h *Handler) transferFile(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.TransferFileData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.Path == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "path is required")
	}

	// Expand ~ prefix.
	path := data.Path
	if len(path) > 1 && path[0] == '~' && path[1] == '/' {
		if home, err := os.UserHomeDir(); err == nil {
			path = home + path[1:]
		}
	}

	info, err := os.Stat(path)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidPath, fmt.Sprintf("cannot stat file: %v", err))
	}
	if info.IsDir() {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidPath, "path is a directory, not a file")
	}

	// Limit file size to 50MB.
	const maxSize = 50 * 1024 * 1024
	if info.Size() > maxSize {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("file too large: %d bytes (max %d)", info.Size(), maxSize))
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("cannot read file: %v", err))
	}

	encoded := base64.StdEncoding.EncodeToString(content)

	return envelope.SuccessResponse(cmd.RequestID, envelope.TransferFileResponse{
		Path:    path,
		Name:    filepath.Base(path),
		Size:    info.Size(),
		Content: encoded,
	})
}

// attachmentMaxSize is the per-file cap for uploaded attachments (10MB raw).
const attachmentMaxSize = 10 * 1024 * 1024

// sanitizeAttachmentName reduces an arbitrary client-supplied filename to a safe
// basename with no path separators or traversal components. Returns "" if the
// result would be empty or unsafe.
func sanitizeAttachmentName(name string) string {
	// Strip any directory components the client may have included.
	name = filepath.Base(filepath.FromSlash(strings.ReplaceAll(name, "\\", "/")))
	name = strings.TrimSpace(name)
	// Reject traversal/edge cases.
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return ""
	}
	return name
}

// saveAttachment writes a base64-encoded uploaded file into the session's
// attachments directory and returns its resolved absolute path. The agent later
// reads the file from this path via native attachment or directory access.
func (h *Handler) saveAttachment(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.SaveAttachmentData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.SessionID == "" || data.Name == "" || data.Content == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id, name, and content are required")
	}

	// Verify session exists.
	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	name := sanitizeAttachmentName(data.Name)
	if name == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "invalid attachment name")
	}

	content, err := base64.StdEncoding.DecodeString(data.Content)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid base64 content: %v", err))
	}
	if len(content) > attachmentMaxSize {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("attachment too large: %d bytes (max %d)", len(content), attachmentMaxSize))
	}

	dir := h.attachmentsDir(data.SessionID)
	if dir == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "no attachments directory available")
	}

	// Prefix with a short unique id to avoid collisions between same-named uploads.
	fname := newAgentSessionID() + "-" + name
	dest := filepath.Join(dir, fname)
	if err := os.WriteFile(dest, content, 0600); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("cannot write attachment: %v", err))
	}

	h.vlog("saved attachment %s (%d bytes) for session %s", dest, len(content), data.SessionID)

	return envelope.SuccessResponse(cmd.RequestID, envelope.SaveAttachmentResponse{
		Path: dest,
		Name: name,
		Size: int64(len(content)),
	})
}

// attachmentPromptAddendum builds a human-readable trailer listing attachment
// absolute paths, appended to the user prompt so the persisted turn reflects
// what was sent and so the agent knows where to find the files.
func attachmentPromptAddendum(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n[Attached files: ")
	for i, p := range paths {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(p)
	}
	b.WriteString("]")
	return b.String()
}

func (h *Handler) schedule(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.ScheduleData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.SessionID == "" || data.Prompt == "" || data.ScheduledAt == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id, prompt, and scheduled_at are required")
	}

	// Verify session exists.
	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	scheduledAt, err := time.Parse(time.RFC3339, data.ScheduledAt)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid scheduled_at (expected RFC3339): %v", err))
	}

	// Validate cron expression if provided.
	if data.CronExpr != "" {
		if _, err := nextCronTime(data.CronExpr, time.Now()); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid cron expression: %v", err))
		}
	}

	id, err := h.store.CreateScheduleFull(data.SessionID, data.Prompt, scheduledAt, data.CronExpr, data.ReplyChannelID, data.MarkReady)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to create schedule: %v", err))
	}

	h.vlog("created schedule %d for session %s at %s", id, data.SessionID, scheduledAt.Format(time.RFC3339))

	// Notify about new schedule.
	if h.notifyWriter != nil {
		_ = h.notifyWriter.SendAsync(envelope.EventChatSchedule, data.SessionID, map[string]interface{}{
			"schedule_id": id,
			"prompt":      data.Prompt,
			"schedule_at": scheduledAt.UTC().Format(time.RFC3339),
			"action":      "created",
		})
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.ScheduleResponse{
		ScheduleID:  id,
		SessionID:   data.SessionID,
		ScheduledAt: scheduledAt.UTC().Format(time.RFC3339),
	})
}

func (h *Handler) listSchedules(ctx context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.ListSchedulesData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}

	status := data.Status
	if status == "" {
		status = store.SchedulePending
	}
	schedules, total, err := h.store.ListSchedulesPage(ctx, data.SessionID, status, data.Limit, data.Offset)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to list schedules: %v", err))
	}

	var infos []envelope.ScheduleInfo
	for _, s := range schedules {
		infos = append(infos, envelope.ScheduleInfo{
			ID:             s.ID,
			SessionID:      s.SessionID,
			Prompt:         s.Prompt,
			ScheduledAt:    s.ScheduledAt.UTC().Format(time.RFC3339),
			Status:         s.Status,
			CronExpr:       s.CronExpr,
			ReplyChannelID: s.ReplyChannelID,
			MarkReady:      s.MarkReady,
			CreatedAt:      s.CreatedAt.UTC().Format(time.RFC3339),
		})
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.ListSchedulesResponse{Schedules: infos, Total: total, HasMore: data.Offset+len(infos) < total})
}

func (h *Handler) getSchedule(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.CancelScheduleData
	if err := json.Unmarshal(cmd.Data, &data); err != nil || data.ScheduleID == 0 {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "schedule_id is required")
	}
	s, err := h.store.GetSchedule(data.ScheduleID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get schedule: %v", err))
	}
	if s == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("schedule %d not found", data.ScheduleID))
	}
	return envelope.SuccessResponse(cmd.RequestID, envelope.ScheduleInfo{
		ID: s.ID, SessionID: s.SessionID, Prompt: s.Prompt,
		ScheduledAt: s.ScheduledAt.UTC().Format(time.RFC3339), Status: s.Status,
		CronExpr: s.CronExpr, ReplyChannelID: s.ReplyChannelID, MarkReady: s.MarkReady,
		CreatedAt: s.CreatedAt.UTC().Format(time.RFC3339),
	})
}

func (h *Handler) cancelSchedule(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.CancelScheduleData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.ScheduleID == 0 {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "schedule_id is required")
	}

	// Get schedule details before canceling for notification.
	schedule, err := h.store.GetSchedule(data.ScheduleID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get schedule: %v", err))
	}

	if err := h.store.CancelSchedule(data.ScheduleID); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to cancel schedule: %v", err))
	}

	h.vlog("cancelled schedule %d", data.ScheduleID)

	// Notify about cancelled schedule.
	if h.notifyWriter != nil && schedule != nil {
		_ = h.notifyWriter.SendAsync(envelope.EventChatSchedule, schedule.SessionID, map[string]interface{}{
			"schedule_id": data.ScheduleID,
			"action":      "deleted",
		})
	}

	return envelope.SuccessResponse(cmd.RequestID, map[string]interface{}{"schedule_id": data.ScheduleID, "cancelled": true})
}

func (h *Handler) updateSchedule(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.UpdateScheduleData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}

	if data.ScheduleID == 0 || data.Prompt == "" || data.ScheduledAt == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "schedule_id, prompt, and scheduled_at are required")
	}

	// Verify the schedule exists and is pending before editing.
	schedule, err := h.store.GetSchedule(data.ScheduleID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get schedule: %v", err))
	}
	if schedule == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("schedule %d not found", data.ScheduleID))
	}
	if schedule.Status != store.SchedulePending {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("schedule %d is not pending (status: %s)", data.ScheduleID, schedule.Status))
	}

	scheduledAt, err := time.Parse(time.RFC3339, data.ScheduledAt)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid scheduled_at (expected RFC3339): %v", err))
	}

	// Validate cron expression if provided.
	if data.CronExpr != "" {
		if _, err := nextCronTime(data.CronExpr, time.Now()); err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid cron expression: %v", err))
		}
	}

	if err := h.store.UpdateSchedule(data.ScheduleID, data.Prompt, scheduledAt, data.CronExpr, data.ReplyChannelID, data.MarkReady); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to update schedule: %v", err))
	}

	h.vlog("updated schedule %d for session %s at %s", data.ScheduleID, schedule.SessionID, scheduledAt.Format(time.RFC3339))

	// Notify about the updated schedule so live views refresh.
	if h.notifyWriter != nil {
		_ = h.notifyWriter.SendAsync(envelope.EventChatSchedule, schedule.SessionID, map[string]interface{}{
			"schedule_id": data.ScheduleID,
			"prompt":      data.Prompt,
			"schedule_at": scheduledAt.UTC().Format(time.RFC3339),
			"action":      "updated",
		})
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.UpdateScheduleResponse{
		ScheduleID:  data.ScheduleID,
		SessionID:   schedule.SessionID,
		ScheduledAt: scheduledAt.UTC().Format(time.RFC3339),
	})
}

// scheduleTagRe matches <schedule at="...">...</schedule> tags in agent output.
var scheduleTagRe = regexp.MustCompile(`<schedule\s+at="([^"]+)">([\s\S]*?)</schedule>`)

// parseAndCreateSchedules extracts <schedule> tags from agent output, creates schedule entries,
// and returns the cleaned output with tags replaced by human-readable notes.
func (h *Handler) parseAndCreateSchedules(sessionID, output string) string {
	capabilities, err := h.gadgetCapabilities(sessionID)
	if err != nil || !capabilities.Scheduling {
		return output
	}
	return scheduleTagRe.ReplaceAllStringFunc(output, func(match string) string {
		sub := scheduleTagRe.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		atStr := sub[1]
		prompt := strings.TrimSpace(sub[2])

		scheduledAt, err := parseScheduleTime(atStr)
		if err != nil {
			h.vlog("invalid schedule time %q in agent output for session %s: %v", atStr, sessionID, err)
			return match
		}

		id, err := h.store.CreateSchedule(sessionID, prompt, scheduledAt)
		if err != nil {
			h.vlog("failed to create schedule from agent output for session %s: %v", sessionID, err)
			return match
		}

		h.vlog("agent self-scheduled %d for session %s at %s", id, sessionID, scheduledAt.Format(time.RFC3339))
		return fmt.Sprintf("\n[Scheduled follow-up for %s]\n", scheduledAt.Local().Format("Jan 2, 3:04 PM"))
	})
}

// parseScheduleTime parses a time string that can be RFC3339 or a relative duration like "+2h", "+30m".
func parseScheduleTime(s string) (time.Time, error) {
	// Try RFC3339 first.
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}

	// Try relative time: +Nh, +Nm, +Ns, or combinations.
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "+") {
		d, err := parseRelativeDuration(s[1:])
		if err == nil {
			return time.Now().UTC().Add(d), nil
		}
	}

	return time.Time{}, fmt.Errorf("cannot parse time %q", s)
}

// parseRelativeDuration parses duration strings like "2h", "30m", "2h30m", "1h30m15s".
func parseRelativeDuration(s string) (time.Duration, error) {
	// Go's time.ParseDuration handles "2h30m" etc.
	return time.ParseDuration(s)
}

// StartScheduler starts the background scheduler that checks for due schedules.
// It runs an immediate check, then ticks every 30 seconds.
// Cancel the context to stop the scheduler.
func (h *Handler) StartScheduler(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			h.processDueSchedules(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (h *Handler) processDueSchedules(ctx context.Context) {
	ids, err := h.store.IdleQueuedSessions(ctx)
	if err != nil {
		h.vlog("scheduler: failed to find idle queues: %v", err)
		return
	}
	for _, id := range ids {
		claimed, err := h.store.ClaimIdleSession(ctx, id)
		if err != nil {
			h.vlog("scheduler: failed to claim idle session %s: %v", id, err)
		} else if claimed {
			go h.continueQueuedPrompts(id)
		}
	}
	schedules, err := h.store.DueSchedules(ctx)
	if err != nil {
		h.vlog("scheduler: failed to query due schedules: %v", err)
		return
	}

	delivered, coalesced, deferred := 0, 0, 0
	for _, sch := range schedules {
		if ctx.Err() != nil {
			return
		}
		sess, err := h.store.GetSession(sch.SessionID)
		if err != nil || sess == nil {
			h.vlog("scheduler: cannot load session %s for schedule %d: %v", sch.SessionID, sch.ID, err)
			continue
		}
		var next time.Time
		if sch.CronExpr != "" {
			next, err = nextCronTime(sch.CronExpr, time.Now())
			if err != nil {
				h.vlog("scheduler: invalid recurrence for schedule %d: %v", sch.ID, err)
				continue
			}
		}
		result, err := h.store.DispatchSchedule(ctx, sch, next)
		if err != nil {
			h.vlog("scheduler: failed to dispatch schedule %d: %v", sch.ID, err)
			continue
		}
		if result.Deferred {
			deferred++
		}
		if result.Coalesced {
			coalesced++
		}
		if !result.Delivered {
			continue
		}
		delivered++
		if h.notifyWriter != nil {
			_ = h.notifyWriter.SendAsync(envelope.EventChatSchedule, sch.SessionID, map[string]interface{}{
				"schedule_id": sch.ID,
				"prompt":      sch.Prompt,
				"schedule_at": sch.ScheduledAt.Format(time.RFC3339),
				"action":      "executed",
			})
		}
		if result.Start {
			h.startAgent(sch.SessionID, agent.RunParams{
				SessionID:           sch.SessionID,
				Agent:               sess.Agent,
				Prompt:              sch.Prompt,
				SystemPrompt:        sess.SystemPrompt,
				Model:               sess.Model,
				Effort:              sess.Effort,
				ContextTier:         sess.ContextTier,
				Yolo:                sess.Yolo,
				Path:                sess.Path,
				Resume:              true,
				ReplyChannelID:      sch.ReplyChannelID,
				MarkReady:           sch.MarkReady,
				SuppressResultReady: !sch.MarkReady,
			})
		}
	}
	if len(schedules) > 0 {
		h.vlog("scheduler: batch=%d delivered=%d coalesced=%d deferred_queue_full=%d", len(schedules), delivered, coalesced, deferred)
	}
	if err := h.store.PruneScheduleHistory(ctx); err != nil {
		h.vlog("scheduler: failed to prune schedule history: %v", err)
	}
}

// nextCronTime computes the next occurrence after `after` for a cron expression.
// Supports standard 5-field cron: minute hour day-of-month month day-of-week.
// Also supports simple interval shorthands: @every 1h, @every 30m, @daily, @hourly.
func nextCronTime(expr string, after time.Time) (time.Time, error) {
	expr = strings.TrimSpace(expr)

	// Handle shorthands.
	switch {
	case expr == "@hourly":
		return after.Truncate(time.Hour).Add(time.Hour), nil
	case expr == "@daily":
		next := time.Date(after.Year(), after.Month(), after.Day()+1, 0, 0, 0, 0, after.Location())
		return next, nil
	case strings.HasPrefix(expr, "@every "):
		durStr := strings.TrimPrefix(expr, "@every ")
		d, err := time.ParseDuration(durStr)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid interval: %w", err)
		}
		if d < 30*time.Second {
			return time.Time{}, fmt.Errorf("recurring interval must be at least 30s")
		}
		return after.Add(d), nil
	}

	// Parse standard 5-field cron: min hour dom month dow
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return time.Time{}, fmt.Errorf("expected 5 fields in cron expression, got %d", len(fields))
	}

	minutes, err := parseCronField(fields[0], 0, 59)
	if err != nil {
		return time.Time{}, err
	}
	hours, err := parseCronField(fields[1], 0, 23)
	if err != nil {
		return time.Time{}, err
	}
	doms, err := parseCronField(fields[2], 1, 31)
	if err != nil {
		return time.Time{}, err
	}
	months, err := parseCronField(fields[3], 1, 12)
	if err != nil {
		return time.Time{}, err
	}
	// Day-of-week accepts 0-7 where both 0 and 7 mean Sunday.
	dows, err := parseCronField(fields[4], 0, 7)
	if err != nil {
		return time.Time{}, err
	}

	domSet := make(map[int]bool)
	for _, v := range doms {
		domSet[v] = true
	}
	monSet := make(map[int]bool)
	for _, v := range months {
		monSet[v] = true
	}
	dowSet := make(map[int]bool)
	for _, v := range dows {
		dowSet[v%7] = true // normalize 7 -> 0 (Sunday)
	}

	// Iterate minute by minute from after+1min, up to 1 year.
	t := after.Truncate(time.Minute).Add(time.Minute)
	limit := after.Add(366 * 24 * time.Hour)
	for t.Before(limit) {
		if monSet[int(t.Month())] && domSet[t.Day()] && dowSet[int(t.Weekday())] {
			for _, h := range hours {
				for _, m := range minutes {
					candidate := time.Date(t.Year(), t.Month(), t.Day(), h, m, 0, 0, t.Location())
					if candidate.After(after) {
						return candidate, nil
					}
				}
			}
		}
		t = t.Add(24 * time.Hour)
		t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	}

	return time.Time{}, fmt.Errorf("no matching time found within 1 year for cron %q", expr)
}

// parseCronField parses a single cron field into the sorted, de-duplicated set
// of matching integers in [min,max]. It supports standard cron syntax:
//
//   - every value
//     */n          every nth value across the whole range
//     a            a single value
//     a-b          an inclusive range
//     a-b/n        an inclusive range with a step
//     a/n          from a to max with a step
//     a,b,c-d,...  a comma-separated list of any of the above terms
func parseCronField(s string, min, max int) ([]int, error) {
	set := make(map[int]bool)
	add := func(v int) error {
		if v < min || v > max {
			return fmt.Errorf("cron field value %d out of range [%d-%d]", v, min, max)
		}
		set[v] = true
		return nil
	}

	for _, term := range strings.Split(s, ",") {
		term = strings.TrimSpace(term)
		if term == "" {
			return nil, fmt.Errorf("invalid empty cron term in %q", s)
		}

		// Split off an optional step (e.g. "*/2", "1-5/2", "10/3").
		rangePart := term
		step := 1
		if slash := strings.Index(term, "/"); slash >= 0 {
			rangePart = term[:slash]
			stepStr := term[slash+1:]
			st, err := strconv.Atoi(stepStr)
			if err != nil || st <= 0 {
				return nil, fmt.Errorf("invalid cron step %q", term)
			}
			step = st
		}

		lo, hi := min, max
		if rangePart != "*" {
			if dash := strings.Index(rangePart, "-"); dash >= 0 {
				a, errA := strconv.Atoi(strings.TrimSpace(rangePart[:dash]))
				b, errB := strconv.Atoi(strings.TrimSpace(rangePart[dash+1:]))
				if errA != nil || errB != nil {
					return nil, fmt.Errorf("invalid cron range %q", term)
				}
				lo, hi = a, b
			} else {
				v, err := strconv.Atoi(rangePart)
				if err != nil {
					return nil, fmt.Errorf("invalid cron field %q", term)
				}
				// A bare number with no step is a single value; with a step it
				// means "from v to max" stepping by step.
				if strings.Contains(term, "/") {
					lo, hi = v, max
				} else {
					lo, hi = v, v
				}
			}
		}
		if lo > hi {
			return nil, fmt.Errorf("invalid cron range %q: start greater than end", term)
		}
		for v := lo; v <= hi; v += step {
			if err := add(v); err != nil {
				return nil, err
			}
		}
	}

	vals := make([]int, 0, len(set))
	for v := range set {
		vals = append(vals, v)
	}
	sort.Ints(vals)
	return vals, nil
}

// Git operation handlers.

func (h *Handler) gitCommit(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.GitCommitData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	// A no-edit amend reuses the previous commit message, so no message is
	// required; every other commit (including a message-changing amend) needs one.
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}
	if data.Message == "" && !(data.Amend && data.NoEdit) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "message is required")
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	// Stage changes. When specific files are given, stage only those so the
	// commit is restricted to the reviewed paths; otherwise stage everything.
	var addArgs []string
	if len(data.Files) > 0 {
		addArgs = append([]string{"add", "--"}, data.Files...)
	} else {
		addArgs = []string{"add", "-A"}
	}
	addCmd := exec.Command("git", addArgs...)
	addCmd.Dir = sess.Path
	if out, err := addCmd.CombinedOutput(); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("git add failed: %s", string(out)))
	}

	// Commit (or amend).
	var commitArgs []string
	if data.Amend {
		if data.NoEdit {
			commitArgs = []string{"commit", "--amend", "--no-edit"}
		} else {
			commitArgs = []string{"commit", "--amend", "-m", data.Message}
		}
	} else {
		commitArgs = []string{"commit", "-m", data.Message}
	}
	// Restrict the commit to the given files (partial commit) so unrelated
	// already-staged changes are not included.
	if len(data.Files) > 0 {
		commitArgs = append(commitArgs, "--")
		commitArgs = append(commitArgs, data.Files...)
	}
	commitCmd := exec.Command("git", commitArgs...)
	commitCmd.Dir = sess.Path
	out, err := commitCmd.CombinedOutput()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("git commit failed: %s", string(out)))
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.GitResponse{Output: string(out)})
}

func (h *Handler) gitBranch(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.GitBranchData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" || data.BranchName == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id and branch_name are required")
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	// Create and switch to new branch.
	branchCmd := exec.Command("git", "checkout", "-b", data.BranchName)
	branchCmd.Dir = sess.Path
	out, err := branchCmd.CombinedOutput()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("git checkout -b failed: %s", string(out)))
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.GitResponse{Output: string(out)})
}

func (h *Handler) gitPush(_ context.Context, cmd *envelope.Command) *envelope.Response {
	var data envelope.GitPushData
	if err := json.Unmarshal(cmd.Data, &data); err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, fmt.Sprintf("invalid data: %v", err))
	}
	if data.SessionID == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session_id is required")
	}

	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get session: %v", err))
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, fmt.Sprintf("session not found: %s", data.SessionID))
	}

	// Get current branch name.
	branchCmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	branchCmd.Dir = sess.Path
	branchOut, err := branchCmd.Output()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("failed to get branch name: %v", err))
	}
	branch := strings.TrimSpace(string(branchOut))

	// Push with -u to set upstream.
	pushArgs := []string{"push", "-u", "origin", branch}
	if data.Force {
		pushArgs = []string{"push", "--force-with-lease", "-u", "origin", branch}
	}
	pushCmd := exec.Command("git", pushArgs...)
	pushCmd.Dir = sess.Path
	out, err := pushCmd.CombinedOutput()
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, fmt.Sprintf("git push failed: %s", string(out)))
	}

	return envelope.SuccessResponse(cmd.RequestID, envelope.GitResponse{Output: string(out)})
}
