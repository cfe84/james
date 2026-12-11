package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"james/hem/pkg/cli"
	"james/hem/pkg/protocol"
	"james/hem/pkg/store"
	"james/moneypenny/pkg/envelope"
)

func decodeGadgetData(data []byte, target any) error {
	if len(bytes.TrimSpace(data)) == 0 || bytes.TrimSpace(data)[0] != '{' {
		return fmt.Errorf("gadget data must be a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("gadget data must contain one JSON object")
	}
	return nil
}

// GadgetRoute is an internal daemon-to-Hem operation, not an agent CLI surface.
// Agents reach it only via their authenticated, capability-checked daemon.
func (e *Executor) GadgetRoute(args []string) *protocol.Response {
	if len(args) != 1 {
		return protocol.ErrResponse("gadget route requires one JSON payload")
	}
	var route protocol.GadgetRoute
	if err := decodeGadgetData([]byte(args[0]), &route); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	source, err := e.store.GetSession(route.SourceSessionID)
	if err != nil || source == nil {
		return protocol.ErrResponse("gadget source session is not tracked by this Hem")
	}
	switch route.Method {
	case "conversation.read", "conversation.search":
		var query envelope.ConversationQuery
		if err := decodeGadgetData(route.Data, &query); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if query.SessionID == "" || query.SessionID == source.SessionID {
			return protocol.ErrResponse("peer conversation route requires a different session ID")
		}
		caps, err := e.currentGadgetCapabilities(source)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if !caps.PeerConversations {
			return protocol.ErrResponse("reading other agents' conversations is disabled")
		}
		target, err := e.store.GetSession(query.SessionID)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if target == nil {
			return protocol.ErrResponse("conversation session is not tracked by this Hem")
		}
		mp, err := e.store.GetMoneypenny(target.MoneypennyName)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if mp == nil {
			return protocol.ErrResponse("conversation host is no longer registered")
		}
		resp, err := e.sendCommand(context.Background(), mp, "query_conversation", envelope.RoutedConversationQuery{
			Caller: source.SessionID, Search: route.Method == "conversation.search", Query: query,
		})
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		return protocol.OKResponse(resp.Data)
	case "moneypenny.list":
		if err := decodeGadgetData(route.Data, &struct{}{}); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		mps, err := e.store.ListMoneypennies()
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		result := TableResult{Headers: []string{"Name", "Default", "Enabled"}}
		for _, mp := range mps {
			result.Rows = append(result.Rows, []string{mp.Name, fmt.Sprint(mp.IsDefault), fmt.Sprint(mp.Enabled)})
		}
		return protocol.OKResponse(result)
	case "channels.providers", "channels.search", "channels.list", "channels.create", "channels.set", "channels.enable", "channels.disable", "channels.delete":
		return e.channelsGadget(source, route.Method, route.Data)
	case "ponsonby.list", "ponsonby.ask", "ponsonby.result", "ponsonby.ingest":
		return e.ponsonbyGadget(source, route.Method, route.Data)
	case "hem.command":
		var request struct {
			Args []string `json:"args"`
		}
		if err := decodeGadgetData(route.Data, &request); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		caps, err := e.currentGadgetCapabilities(source)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if !caps.Hem {
			return protocol.ErrResponse("Hem administrative proxy capability is disabled")
		}
		command, err := cli.Parse(request.Args)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		switch command.Verb {
		case "gadget", "ui", "chat", "show-public-key":
			return protocol.ErrResponse("Hem proxy accepts server commands, not internal or interactive/local commands")
		}
		if strings.HasPrefix(command.Verb, "-") {
			return protocol.ErrResponse("Hem proxy does not accept global transport or process flags")
		}
		return e.dispatch(command.Verb, command.Noun, command.Args, source.SessionID)
	case "moneypenny.logs":
		var request struct {
			Name  string `json:"name"`
			Lines *int   `json:"lines"`
		}
		if err := decodeGadgetData(route.Data, &request); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		caps, err := e.currentGadgetCapabilities(source)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if !caps.MoneypennyLogs {
			return protocol.ErrResponse("moneypenny logs capability is disabled")
		}
		if request.Name == "" {
			request.Name = source.MoneypennyName
		}
		args := []string{"--name=" + request.Name}
		if request.Lines != nil {
			if *request.Lines < 1 {
				return protocol.ErrResponse("lines must be positive")
			}
			args = append(args, fmt.Sprintf("--lines=%d", *request.Lines))
		}
		return e.GetMoneypennyLogs(args)
	case "traits.list", "traits.get", "traits.edit":
		return e.traitsGadget(source, route.Method, route.Data)
	case "artifacts.list", "artifacts.download", "artifacts.publish", "artifacts.update", "artifacts.delete":
		return e.artifactGadget(source, route.Method, route.Data)
	case "agents.list", "subagents.list":
		if err := decodeGadgetData(route.Data, &struct{}{}); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		return e.listGadgetAgents(source, route.Method == "subagents.list")
	case "agents.message", "subagents.message":
		var message struct {
			ID   string `json:"id"`
			Body string `json:"body"`
		}
		if err := decodeGadgetData(route.Data, &message); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if route.Method == "subagents.message" && message.ID == "parent" {
			if source.ParentSessionID == "" {
				return protocol.ErrResponse("this session has no parent; use the invoking session ID for an invocation callback")
			}
			message.ID = source.ParentSessionID
		}
		target, err := e.store.GetSession(message.ID)
		if err != nil || target == nil {
			return protocol.ErrResponse("gadget target session is not tracked by this Hem")
		}
		if route.Method == "subagents.message" {
			invocationReply := false
			if source.ParentSessionID == target.SessionID {
				// Replying to the parent is an unconditional capability.
			} else if target.ParentSessionID != source.SessionID {
				var err error
				invocationReply, err = e.store.HasInvocationReplyLease(source.SessionID, target.SessionID)
				if err != nil {
					return protocol.ErrResponse(err.Error())
				}
				if !invocationReply {
					return protocol.ErrResponse("subagents may message only direct children, their parent, or the invoker of their current task")
				}
			} else {
				caps, err := e.currentGadgetCapabilities(source)
				if err != nil {
					return protocol.ErrResponse(err.Error())
				}
				if !caps.Subagents {
					return protocol.ErrResponse("subagents may message only direct children or their parent")
				}
			}
			response := e.messageGadgetAgent(source, target, message.Body, source.ParentSessionID == target.SessionID || invocationReply)
			if response.Status == "ok" && invocationReply {
				if err := e.store.ConsumeInvocationReplyLease(source.SessionID, target.SessionID); err != nil {
					return protocol.ErrResponse(err.Error())
				}
			}
			return response
		}
		response := e.messageGadgetAgent(source, target, message.Body, false)
		if response.Status != "ok" {
			return response
		}
		if err := e.store.GrantInvocationReplyLease(target.SessionID, source.SessionID); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		return response
	case "subagents.complete", "subagents.stop", "subagents.delete":
		var request struct {
			ID string `json:"session_id"`
		}
		if err := decodeGadgetData(route.Data, &request); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		target, err := e.store.GetSession(request.ID)
		if err != nil || target == nil {
			return protocol.ErrResponse("gadget target session is not tracked by this Hem")
		}
		if target.ParentSessionID != source.SessionID {
			return protocol.ErrResponse("subagent management is restricted to direct children")
		}
		switch route.Method {
		case "subagents.complete":
			if err := e.store.SetSessionHemStatus(target.SessionID, "completed"); err != nil {
				return protocol.ErrResponse(err.Error())
			}
			return protocol.OKResponse(TextResult{Message: fmt.Sprintf("Subagent %s marked as completed.", target.SessionID)})
		case "subagents.stop":
			return e.StopSession([]string{target.SessionID})
		case "subagents.delete":
			return e.DeleteSession([]string{target.SessionID})
		}
		return protocol.ErrResponse("unsupported subagent management method")
	case "sessions.edit", "subagents.edit":
		return e.editGadgetSession(source, route.Data, route.Method == "subagents.edit")
	case "subagents.create", "agents.create":
		create, err := envelope.DecodeCreateAgentGadget(route.Data)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		mp, err := e.store.GetMoneypenny(source.MoneypennyName)
		if err != nil || mp == nil {
			return protocol.ErrResponse("gadget source moneypenny is not registered")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		detail, err := e.sendCommand(ctx, mp, "get_session", map[string]interface{}{"session_id": source.SessionID})
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("getting parent permissions: %v", err))
		}
		if detail.Status != envelope.StatusSuccess {
			return protocol.ErrResponse("invalid response while getting creation permissions")
		}
		var sourceDetail struct {
			GadgetCapabilities *envelope.GadgetCapabilities `json:"gadget_capabilities"`
			Yolo               bool                         `json:"yolo"`
		}
		if err := json.Unmarshal(detail.Data, &sourceDetail); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		capabilities, err := sessionGadgetCapabilities(detail.Data)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if route.Method == "subagents.create" && !capabilities.Subagents {
			return protocol.ErrResponse("parent subagents capability is disabled")
		}
		if route.Method == "agents.create" && !capabilities.CreateAgents {
			return protocol.ErrResponse("create agents capability is disabled")
		}
		if create.Yolo != nil && *create.Yolo && !sourceDetail.Yolo {
			return protocol.ErrResponse("License to Kill may be requested only by an agent that already has it")
		}
		createArgs := []string{
			"--from=" + source.SessionID, "--async",
			fmt.Sprintf("--gadget-memory=%t", capabilities.Memory),
			fmt.Sprintf("--gadget-subagents=%t", capabilities.Subagents),
			fmt.Sprintf("--gadget-agents=%t", capabilities.Agents),
			fmt.Sprintf("--gadget-create-agents=%t", capabilities.CreateAgents),
			fmt.Sprintf("--gadget-edit-sessions=%t", capabilities.EditSessions),
			fmt.Sprintf("--gadget-edit-own-session=%t", capabilities.EditOwnSession),
			fmt.Sprintf("--gadget-edit-own-subagents=%t", capabilities.EditOwnSubagents),
			fmt.Sprintf("--gadget-moneypenny-logs=%t", capabilities.MoneypennyLogs),
			fmt.Sprintf("--gadget-peer-conversations=%t", capabilities.PeerConversations),
			fmt.Sprintf("--gadget-channels=%t", capabilities.Channels),
			fmt.Sprintf("--gadget-hem=%t", capabilities.Hem),
			fmt.Sprintf("--gadget-traits=%t", capabilities.Traits),
			fmt.Sprintf("--gadget-scheduling=%t", capabilities.Scheduling),
		}
		if route.Method == "agents.create" {
			target := create.Moneypenny
			if target == "" {
				target = source.MoneypennyName
			}
			createArgs = append(createArgs, "--moneypenny="+target)
		} else {
			createArgs = append(createArgs, "--session-id="+source.SessionID)
			if create.Moneypenny != "" {
				createArgs = append(createArgs, "--moneypenny="+create.Moneypenny)
			}
		}
		for key, value := range map[string]string{"name": create.Name, "nick": create.Nick, "agent": create.Agent, "model": create.Model, "path": create.Path} {
			if value != "" {
				createArgs = append(createArgs, "--"+key+"="+value)
			}
		}
		if create.Traits != nil {
			createArgs = append(createArgs, "--traits="+*create.Traits)
		}
		if create.NoFolder {
			createArgs = append(createArgs, "--no-folder")
		}
		if create.Yolo != nil && *create.Yolo {
			createArgs = append(createArgs, "--yolo")
		}
		// Delimit user-controlled text so it cannot become an operator flag.
		if route.Method == "agents.create" {
			return e.CreateSession(append(createArgs, "--", create.Prompt))
		}
		return e.CreateSubSession(append(createArgs, "--", create.Prompt))
	default:
		return protocol.ErrResponse("unsupported gadget routing method")
	}
}

func gadgetRelated(source, target *store.Session) bool {
	return source.SessionID != target.SessionID &&
		(target.ParentSessionID == source.SessionID || source.ParentSessionID == target.SessionID)
}

func (e *Executor) editGadgetSession(source *store.Session, raw json.RawMessage, childOnly bool) *protocol.Response {
	var update envelope.UpdateSessionData
	if err := decodeGadgetData(raw, &update); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	targetID := update.SessionID
	if targetID == "" {
		targetID = source.SessionID
	}
	target, err := e.store.GetSession(targetID)
	if err != nil || target == nil {
		return protocol.ErrResponse("gadget target session is not tracked by this Hem")
	}
	if childOnly && target.ParentSessionID != source.SessionID {
		return protocol.ErrResponse("subagent management is restricted to direct children")
	}
	if targetID != source.SessionID {
		caps, err := e.currentGadgetCapabilities(source)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if !caps.EditSessions && !(caps.EditOwnSubagents && target.ParentSessionID == source.SessionID) {
			return protocol.ErrResponse("edit sessions capability is disabled")
		}
	} else {
		caps, err := e.currentGadgetCapabilities(source)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}

		if !caps.EditOwnSession && !caps.EditSessions {
			return protocol.ErrResponse("edit own session capability is disabled")
		}
	}
	if update.GadgetCapabilities != nil || update.GadgetRoute != nil {
		return protocol.ErrResponse("session editing cannot change gadget permissions or routing")
	}
	args := []string{targetID}
	appendString := func(flag string, value *string) {
		if value != nil {
			args = append(args, "--"+flag+"="+*value)
		}
	}
	appendString("name", update.Name)
	appendString("system-prompt", update.SystemPrompt)
	appendString("model", update.Model)
	appendString("effort", update.Effort)
	appendString("context", update.ContextTier)
	appendString("path", update.Path)
	appendString("compaction", update.CompactionMode)
	if update.CompactionThresholdTokens != nil {
		args = append(args, fmt.Sprintf("--compaction-threshold-tokens=%d", *update.CompactionThresholdTokens))
	}
	if update.Yolo != nil {
		args = append(args, fmt.Sprintf("--yolo=%t", *update.Yolo))
	}
	if update.Environment != nil {
		for name, value := range *update.Environment {
			args = append(args, "--env="+name+"="+value)
		}
	}
	if len(args) == 1 {
		return protocol.ErrResponse("session edit requires at least one editable field")
	}
	return e.UpdateSession(args)
}

func (e *Executor) currentGadgetCapabilities(source *store.Session) (envelope.GadgetCapabilities, error) {
	mp, err := e.store.GetMoneypenny(source.MoneypennyName)
	if err != nil || mp == nil {
		return envelope.GadgetCapabilities{}, fmt.Errorf("gadget source moneypenny is not registered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	detail, err := e.sendCommand(ctx, mp, "get_session", map[string]interface{}{"session_id": source.SessionID})
	if err != nil {
		return envelope.GadgetCapabilities{}, fmt.Errorf("getting session permissions: %w", err)
	}
	if detail.Status != envelope.StatusSuccess {
		return envelope.GadgetCapabilities{}, fmt.Errorf("invalid response while getting session permissions")
	}
	return sessionGadgetCapabilities(detail.Data)
}

type gadgetAgent struct {
	SessionID       string `json:"session_id"`
	Name            string `json:"name,omitempty"`
	Nick            string `json:"nick,omitempty"`
	Agent           string `json:"agent,omitempty"`
	Status          string `json:"status"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
}

func (e *Executor) listGadgetAgents(source *store.Session, scoped bool) *protocol.Response {
	sessions, err := e.store.ListTrackedSessions("")
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	cached := e.getMPData()
	result := make([]gadgetAgent, 0)
	for _, session := range sessions {
		if scoped && !gadgetRelated(source, session) {
			continue
		}
		info := cached[session.MoneypennyName][session.SessionID]
		status := info.Status
		if status == "" {
			status = session.HemStatus
		}
		result = append(result, gadgetAgent{session.SessionID, info.Name, session.Nick, info.Agent, status, session.ParentSessionID})
	}
	return protocol.OKResponse(map[string]any{"agents": result})
}

func (e *Executor) messageGadgetAgent(source, target *store.Session, body string, callback bool) *protocol.Response {
	if strings.TrimSpace(body) == "" {
		return protocol.ErrResponse("agent message body is required")
	}
	mp, err := e.store.GetMoneypenny(target.MoneypennyName)
	if err != nil || mp == nil {
		return protocol.ErrResponse("target moneypenny is not registered")
	}
	data := map[string]interface{}{
		"session_id": target.SessionID, "prompt": body,
		"source_session_id": source.SessionID, "source_name": e.agentOriginLabel(source.SessionID),
	}
	if callback {
		data["source"] = "callback"
	}
	if target.HemStatus == "completed" {
		_ = e.store.SetSessionHemStatus(target.SessionID, "active")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err = e.sendCommand(ctx, mp, "continue_session", data)
	queued := false
	if isSessionNotIdle(err) {
		_, err = e.sendCommand(ctx, mp, "queue_prompt", data)
		queued = true
	}
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	e.invalidateMPCache(mp.Name)
	return protocol.OKResponse(SessionContinuedResult{SessionID: target.SessionID, Async: !queued, Queued: queued, Accepted: true})
}
