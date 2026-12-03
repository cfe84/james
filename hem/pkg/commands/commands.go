package commands

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"james/hem/pkg/protocol"
	"james/hem/pkg/store"
	"james/hem/pkg/transport"
	"james/moneypenny/pkg/envelope"
	"james/moneypenny/pkg/questionnaire"
)

// mpSessionInfo holds cached session data from a moneypenny's list_sessions response.
type mpSessionInfo struct {
	envelope.SessionReport
	Revision        int64  `json:"revision"`
	Generation      int64  `json:"generation"`
	ResultRevision  int64  `json:"result_revision"`
	Status          string `json:"status"`
	Name            string `json:"name"`
	Agent           string `json:"agent"`
	Model           string `json:"model"`
	SessionID       string `json:"session_id"`
	CreatedAt       string `json:"created_at"`
	LastAccessed    string `json:"last_accessed"`
	ScheduleReadyAt string `json:"schedule_ready_at"`
}

// Executor runs commands using the store and transport layer.
// It coordinates between the store, client manager, cache manager, and watch manager.
type Executor struct {
	store                 *store.Store
	clientManager         *ClientManager
	cacheManager          *CacheManager
	watchManager          *WatchManager
	Version               string
	MI6Control            string                        // MI6 control address (host/session_id) for hem server
	MI6ServerFingerprint  string                        // expected MI6 server fingerprint for gadget commands
	HemSocket             string                        // local daemon-to-Hem routing endpoint
	BroadcastFunc         func(resp *protocol.Response) // optional: push broadcasts to connected MI6 clients
	eventBroker           *EventBroker
	projectArtifactUpload sync.Mutex
}

func New(s *store.Store, mi6KeyPath string) *Executor {
	e := &Executor{
		store:         s,
		clientManager: NewClientManager(mi6KeyPath),
		cacheManager:  NewCacheManager(),
		watchManager:  NewWatchManager(),
		eventBroker:   NewEventBroker(),
	}

	e.watchManager.SetExpireCallback(e.expireWatchLease)
	e.clientManager.SetEventHandler(e.handleMoneypennyEvent)
	return e
}

// Close stops background executor resources.
func (e *Executor) Close() {
	if e.watchManager != nil {
		e.watchManager.Close()
	}
}

func (e *Executor) expireWatchLease(upstream WatchLease) {
	if e.store == nil {
		return
	}
	sess, err := e.store.GetSession(upstream.SessionID)
	if err != nil || sess == nil {
		return
	}
	mp, err := e.store.GetMoneypenny(sess.MoneypennyName)
	if err != nil || mp == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = e.sendCommand(ctx, mp, "unwatch_session", map[string]interface{}{
		"watch_id": upstream.WatchID, "connection_id": upstream.ConnectionID, "epoch": upstream.Epoch, "session_id": upstream.SessionID,
	})
}

// Subscribe exposes bounded invalidation hints to local Hem clients.
func (e *Executor) Subscribe() (<-chan *protocol.Response, func()) {
	return e.eventBroker.Subscribe()
}

func (e *Executor) handleMoneypennyEvent(mpName string, event *transport.Response) {
	if event == nil || event.Type != "notification" {
		return
	}
	if event.Event == envelope.EventSessionAttention {
		var report struct {
			envelope.SessionReport
			Revision int64 `json:"revision"`
		}
		if err := json.Unmarshal(event.Data, &report); err != nil {
			log.Printf("invalid attention event: moneypenny=%s session=%s error=%v", mpName, event.SessionID, err)
			return
		}
		e.cacheManager.UpdateReport(mpName, event.SessionID, report.SessionReport, report.Revision)
		e.emitDashboardRefresh()
	}
	e.publishEvent(&protocol.Response{
		Status:    protocol.StatusOK,
		Event:     event.Event,
		SessionID: event.SessionID,
		Data:      event.Data,
	})
}

// getMPData returns a snapshot of cached moneypenny session data.
func (e *Executor) getMPData() map[string]map[string]mpSessionInfo {
	data := e.cacheManager.GetSnapshot()
	for mpName, sessions := range data {
		if e.clientManager.IsUnavailable(mpName) {
			for id, info := range sessions {
				info.Status = "offline"
				sessions[id] = info
			}
		}
	}
	return data
}

func (e *Executor) markMPUnavailable(mpName string) {
	wasUnavailable := e.clientManager.IsUnavailable(mpName)
	e.clientManager.SetCooldown(mpName)
	if !wasUnavailable {
		e.emitDashboardRefresh()
	}
}

func (e *Executor) processSessionReadiness(mpName string, sessions map[string]mpSessionInfo) {
	for sessionID, session := range sessions {
		if _, err := e.store.ProcessSessionResult(sessionID, mpName, session.ResultRevision, session.Generation); err != nil {
			log.Printf("process completed result: moneypenny=%s session=%s error=%v", mpName, sessionID, err)
		}
		if session.ScheduleReadyAt == "" {
			continue
		}
		readyAt, err := time.Parse(time.RFC3339, session.ScheduleReadyAt)
		if err != nil {
			continue
		}
		if surfaced, err := e.store.ProcessScheduleReady(sessionID, readyAt); err != nil {
			continue
		} else if surfaced {
			e.emitDashboardRefresh()
		}
	}
}

// emitDashboardRefresh sends a broadcast to connected clients indicating that
// cached MP data has been updated and the dashboard should be refreshed.
func (e *Executor) emitDashboardRefresh() {
	resp := &protocol.Response{Status: "ok", Verb: "refresh", Noun: "dashboard"}
	e.publishEvent(resp)
}

func (e *Executor) publishEvent(resp *protocol.Response) {
	if e.eventBroker != nil {
		e.eventBroker.Publish(resp)
	}
	if e.BroadcastFunc != nil {
		e.BroadcastFunc(resp)
	}
}

// refreshMPSessions queries the given moneypennies for their session lists and
// updates the cache. Meant to be called in a goroutine.
func (e *Executor) refreshMPSessions(mpNames []string) {
	e.cacheManager.SetRefreshing(true)
	defer e.cacheManager.SetRefreshing(false)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type result struct {
		mpName   string
		sessions map[string]mpSessionInfo
	}

	ch := make(chan result, len(mpNames))
	var wg sync.WaitGroup

	for _, mpName := range mpNames {
		if e.clientManager.IsInCooldown(mpName) {
			continue
		}
		mp, err := e.store.GetMoneypenny(mpName)
		if err != nil || mp == nil {
			continue
		}
		wg.Add(1)
		go func(mp *store.Moneypenny) {
			defer wg.Done()
			resp, err := e.sendCommand(ctx, mp, "list_sessions", nil)
			if err != nil {
				e.markMPUnavailable(mp.Name)
				return
			}
			var sessions []mpSessionInfo
			if err := json.Unmarshal(resp.Data, &sessions); err != nil {
				e.markMPUnavailable(mp.Name)
				return
			}
			m := make(map[string]mpSessionInfo, len(sessions))
			for _, s := range sessions {
				m[s.SessionID] = s
			}
			ch <- result{mpName: mp.Name, sessions: m}
		}(mp)
	}

	go func() {
		wg.Wait()
		close(ch)
	}()

	// Update cache incrementally as results arrive so fast moneypennies
	// don't wait for slow/unreachable ones. Emit a broadcast after each
	// update so connected TUI clients can refresh incrementally.
	for res := range ch {
		e.processSessionReadiness(res.mpName, res.sessions)
		e.cacheManager.UpdateMP(res.mpName, res.sessions)
		e.clientManager.ClearCooldown(res.mpName)
		e.emitDashboardRefresh()
	}
}

// refreshMPSessionsQuick does a synchronous fetch with a short wait (3s).
// Used on the first ever dashboard/list-sessions call when the cache is empty.
// Returns after 3s with whatever results arrived. Remaining goroutines continue
// in the background and update the cache when they finish (10s total timeout).
func (e *Executor) refreshMPSessionsQuick(mpNames []string) {
	e.cacheManager.SetRefreshing(true)

	// Use 10s timeout for the actual network calls (same as full refresh).
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)

	type result struct {
		mpName   string
		sessions map[string]mpSessionInfo
	}

	ch := make(chan result, len(mpNames))
	var wg sync.WaitGroup

	for _, mpName := range mpNames {
		if e.clientManager.IsInCooldown(mpName) {
			continue
		}
		mp, err := e.store.GetMoneypenny(mpName)
		if err != nil || mp == nil {
			continue
		}
		wg.Add(1)
		go func(mp *store.Moneypenny) {
			defer wg.Done()
			resp, err := e.sendCommand(ctx, mp, "list_sessions", nil)
			if err != nil {
				e.markMPUnavailable(mp.Name)
				return
			}
			var sessions []mpSessionInfo
			if err := json.Unmarshal(resp.Data, &sessions); err != nil {
				e.markMPUnavailable(mp.Name)
				return
			}
			m := make(map[string]mpSessionInfo, len(sessions))
			for _, s := range sessions {
				m[s.SessionID] = s
			}
			ch <- result{mpName: mp.Name, sessions: m}
		}(mp)
	}

	// Signal channel: closed when the foreground is done reading from ch.
	// The background goroutine takes over draining remaining results.
	fgDone := make(chan struct{})

	// Background: wait for all goroutines, then drain any results the
	// foreground didn't consume, emitting broadcasts for each.
	go func() {
		wg.Wait()
		close(ch)
		// Wait for foreground to finish reading.
		<-fgDone
		// Drain any remaining results that arrived after foreground returned.
		for res := range ch {
			e.cacheManager.UpdateMP(res.mpName, res.sessions)
			e.clientManager.ClearCooldown(res.mpName)
			e.processSessionReadiness(res.mpName, res.sessions)
			e.emitDashboardRefresh()
		}
		cancel()
		e.cacheManager.SetRefreshing(false)
	}()

	// Wait up to 3s for results, then return with whatever we have.
	// Remaining goroutines continue updating the cache in the background.
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	defer close(fgDone)
	for {
		select {
		case res, ok := <-ch:
			if !ok {
				return // all done within 3s
			}
			e.cacheManager.UpdateMP(res.mpName, res.sessions)
			e.clientManager.ClearCooldown(res.mpName)
			e.processSessionReadiness(res.mpName, res.sessions)
		case <-timer.C:
			// Drain any results that arrived just now.
			for {
				select {
				case res, ok := <-ch:
					if !ok {
						return
					}
					e.cacheManager.UpdateMP(res.mpName, res.sessions)
					e.clientManager.ClearCooldown(res.mpName)
					e.processSessionReadiness(res.mpName, res.sessions)
				default:
					return
				}
			}
		}
	}
}

// ensureMPRefresh kicks off a background cache refresh if one isn't already running.
func (e *Executor) ensureMPRefresh(mpNames []string) {
	if e.cacheManager.IsRefreshing() {
		return
	}
	go e.refreshMPSessions(mpNames)
}

// invalidateMPCache refreshes a moneypenny while retaining last-known metadata
// in case the refresh fails.
func (e *Executor) invalidateMPCache(mpName string) {
	e.ensureMPRefresh([]string{mpName})
}

// CheckConnectivity pings all registered moneypennies in parallel and logs
// warnings for any that are unreachable. Non-blocking: returns after 5s max.
func (e *Executor) CheckConnectivity(logger *log.Logger) {
	mps, err := e.store.ListMoneypennies()
	if err != nil {
		logger.Printf("WARNING: failed to list moneypennies: %v", err)
		return
	}
	if len(mps) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type result struct {
		name string
		addr string
		err  error
	}
	ch := make(chan result, len(mps))

	for _, mp := range mps {
		go func(mp *store.Moneypenny) {
			_, err := e.sendCommand(ctx, mp, "get_version", nil)
			ch <- result{name: mp.Name, addr: moneypennyAddress(mp), err: err}
		}(mp)
	}

	// Collect results up to context deadline.
	for range mps {
		select {
		case r := <-ch:
			if r.err != nil {
				logger.Printf("WARNING: moneypenny %q (%s) is unreachable: %v", r.name, r.addr, r.err)
				e.markMPUnavailable(r.name)
			} else {
				logger.Printf("moneypenny %q (%s) OK", r.name, r.addr)
			}
		case <-ctx.Done():
			logger.Printf("WARNING: connectivity check timed out, some moneypennies may be unreachable")
			return
		}
	}
}

// SyncSessions queries all moneypennies in parallel for their sessions and
// tracks any that hem doesn't know about yet. Respects cooldowns to avoid
// blocking on unreachable moneypennies.
func (e *Executor) SyncSessions(logger *log.Logger) {
	mps, err := e.store.ListMoneypennies()
	if err != nil {
		logger.Printf("sync: failed to list moneypennies: %v", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type syncResult struct {
		mpName   string
		sessions []mpSessionInfo
	}
	ch := make(chan *syncResult, len(mps))
	var wg sync.WaitGroup

	for _, mp := range mps {
		if e.clientManager.IsInCooldown(mp.Name) {
			continue
		}
		wg.Add(1)
		go func(mp *store.Moneypenny) {
			defer wg.Done()
			resp, err := e.sendCommand(ctx, mp, "list_sessions", nil)
			if err != nil {
				e.markMPUnavailable(mp.Name)
				return
			}
			r := &syncResult{mpName: mp.Name}
			if err := json.Unmarshal(resp.Data, &r.sessions); err != nil {
				e.markMPUnavailable(mp.Name)
				return
			}
			ch <- r
		}(mp)
	}

	go func() {
		wg.Wait()
		close(ch)
	}()

	for r := range ch {
		adopted := 0
		sessions := make(map[string]mpSessionInfo, len(r.sessions))
		for _, s := range r.sessions {
			sessions[s.SessionID] = s
			isNew, err := e.store.TrackSessionIfNew(s.SessionID, r.mpName)
			if err != nil {
				logger.Printf("sync: failed to track session %s: %v", s.SessionID, err)
			} else if isNew {
				adopted++
			}
		}
		if adopted > 0 {
			logger.Printf("sync: adopted %d new sessions from moneypenny %q", adopted, r.mpName)
		}
		e.cacheManager.UpdateMP(r.mpName, sessions)
		e.clientManager.ClearCooldown(r.mpName)
		e.processSessionReadiness(r.mpName, sessions)
		e.emitDashboardRefresh()
	}
}

// StartPeriodicSync runs SyncSessions on a regular interval in the background.
func (e *Executor) StartPeriodicSync(logger *log.Logger, interval time.Duration) {
	go func() {
		for {
			time.Sleep(interval)
			e.SyncSessions(logger)
		}
	}()
}

// CommandHelp maps verb+noun to help text.

// Dispatch routes a verb+noun+args to the appropriate handler.
func (e *Executor) Dispatch(verb, noun string, args []string) *protocol.Response {
	return e.dispatch(verb, noun, args, "")
}

func (e *Executor) dispatch(verb, noun string, args []string, callerID string) *protocol.Response {
	// Check for help flag in args.
	for _, a := range args {
		if a == "-h" || a == "--help" {
			key := strings.TrimSpace(verb + " " + noun)
			if help, ok := CommandHelp[key]; ok {
				return protocol.OKResponse(TextResult{Message: help})
			}
			return protocol.ErrResponse(fmt.Sprintf("no help available for: %s %s", verb, noun))
		}
	}

	// Resolve a --nick selector to --session-id for session-targeting commands.
	// Nicknames are a hem-level alias; the assignment commands (create/update
	// session) use --nick as a value to write, so they are excluded here.
	cmdKey := verb + " " + noun
	if cmdKey != "create session" && cmdKey != "update session" {
		if newArgs, err, handled := e.resolveNickArg(args); handled {
			if err != nil {
				return protocol.ErrResponse(err.Error())
			}
			args = newArgs
		}
	}

	if verb == "dashboard" {
		return e.Dashboard(args)
	}
	if verb == "run" {
		return e.RunCommand(noun, args)
	}

	if verb == "get-version" {
		return protocol.OKResponse(map[string]string{"version": e.Version})
	}

	if verb == "enable" {
		return e.EnableSetting(noun)
	}
	if verb == "disable" {
		return e.DisableSetting(noun)
	}
	if verb == "diagnose" {
		return e.Diagnose(args)
	}
	if verb == "list-directory" {
		return e.ListDirectory(noun, args)
	}
	if verb == "create-directory" {
		return e.CreateDirectory(noun, args)
	}
	if verb == "list-models" {
		return e.ListModels(args)
	}
	if verb == "refresh-models" {
		return e.RefreshModels(args)
	}
	if verb == "transfer-file" {
		return e.TransferFile(noun, args)
	}

	if verb == "upload" && noun == "attachment" {
		return e.UploadAttachment(args)
	}

	switch verb + " " + noun {
	case "read artifact":
		return e.ReadArtifact(args)
	case "list artifact":
		return e.ListArtifacts(args)
	case "delete artifact":
		return e.DeleteArtifact(args)
	case "resolve questionnaire":
		return e.resolveQuestionnaire(args)
	case "create ponsonby", "list ponsonby", "show ponsonby", "update ponsonby", "retry ponsonby", "delete ponsonby":
		return e.PonsonbyCommand(verb, args)
	case "gadget route":
		return e.GadgetRoute(args)
	// Moneypenny commands
	case "add moneypenny":
		return e.AddMoneypenny(args)
	case "list moneypenny":
		return e.ListMoneypennies(args)
	case "ping moneypenny":
		return e.PingMoneypenny(args)
	case "logs moneypenny":
		return e.GetMoneypennyLogs(args)
	case "check update":
		return e.CheckUpdate(args)
	case "force update":
		return e.ForceUpdate(args)
	case "delete moneypenny":
		return e.DeleteMoneypenny(args)
	case "rename moneypenny":
		return e.RenameMoneypenny(args)
	case "enable moneypenny":
		return e.EnableMoneypenny(args, true)
	case "disable moneypenny":
		return e.EnableMoneypenny(args, false)
	case "set-default moneypenny":
		return e.SetDefaultMoneypenny(args)
	case "set-default agent":
		return e.SetDefaultValue("agent", args)
	case "set-default path":
		return e.SetDefaultValue("path", args)
	case "set-default mi6":
		return e.SetDefaultValue("mi6", args)
	case "set-default download-path":
		return e.SetDefaultValue("download-path", args)
	case "set-default sound":
		return e.SetDefaultValue("sound", args)
	case "get-default moneypenny", "get-default agent", "get-default path", "get-default mi6", "get-default download-path", "get-default sound":
		return e.GetDefaultValue(noun)
	case "list default":
		return e.ListDefaults(args)

	// Session commands
	case "create session":
		return e.CreateSession(args)
	case "continue session":
		return e.ContinueSession(args)
	case "callback session":
		return e.CallbackSession(args)
	case "stop session":
		return e.StopSession(args)
	case "delete session":
		return e.DeleteSession(args)
	case "state session":
		return e.StateSession(args)
	case "last session":
		return e.LastSession(args)
	case "show session":
		return e.ShowSession(args)
	case "history session", "log session":
		return e.HistorySession(args)
	case "ack session", "acknowledge session":
		return e.AcknowledgeSession(args)
	case "reconcile session":
		return e.ReconcileSession(args)
	case "resolve attention":
		return e.ResolveAttention(args)
	case "update session":
		return e.UpdateSession(args)
	case "list session":
		return e.ListSessions(args)
	case "test mi6":
		return e.TestMI6(args)
	case "list mi6-key":
		return e.MI6ListKeys(args)
	case "add mi6-key":
		return e.MI6AddKey(args)
	case "setup moneypenny":
		return e.MoneypennySetup(args)
	case "delete mi6-key":
		return e.MI6DeleteKey(args)

	// Project commands
	case "create project":
		return e.CreateProject(args)
	case "list project":
		return e.ListProjects(args)
	case "show project":
		return e.ShowProject(args)
	case "update project":
		return e.UpdateProject(args)
	case "update category":
		return e.UpdateCategory(args)
	case "reorder project", "reorder category":
		return e.ReorderProjects(noun, args)
	case "delete project":
		return e.DeleteProject(args)

	// Trait commands
	case "create trait":
		return e.CreateTrait(args)
	case "list trait":
		return e.ListTraits(args)
	case "show trait":
		return e.ShowTrait(args)
	case "update trait":
		return e.UpdateTrait(args)
	case "delete trait":
		return e.DeleteTrait(args)

	case "complete session":
		return e.CompleteSession(args)
	case "mark session":
		return e.MarkSession(args)
	case "diff session":
		return e.DiffSession(args)
	case "git-log session":
		return e.GitLogSession(args)
	case "git-info session":
		return e.GitInfoSession(args)
	case "git-show session":
		return e.GitShowSession(args)
	case "commit session":
		return e.CommitSession(args)
	case "branch session":
		return e.BranchSession(args)
	case "push session":
		return e.PushSession(args)
	case "import session":
		return e.ImportSession(args)
	case "summarize session":
		return e.SummarizeSession(args)
	case "compact session":
		return e.CompactSession(args)
	case "distillate session":
		return e.DistillateSession(args)
	case "copy session":
		return e.copySession(args, callerID)
	case "activity session":
		return e.ActivitySession(args)
	case "edit queued-message", "cancel queued-message":
		return e.mutateQueuedMessage(verb, args)
	case "list skill":
		return e.listSessionSkills(args)
	case "schedule session":
		return e.ScheduleSession(args)
	case "list schedule":
		return e.ListSchedules(args)
	case "cancel schedule":
		return e.CancelSchedule(args)
	case "edit schedule":
		return e.EditSchedule(args)

	// Channel commands (external communication: Teams, ...)
	case "list channel":
		return e.ListChannels(args)
	case "create channel":
		return e.CreateChannel(args)
	case "delete channel":
		return e.DeleteChannel(args)
	case "enable channel":
		return e.SetChannelEnabled(args, true)
	case "disable channel":
		return e.SetChannelEnabled(args, false)
	case "set channel":
		return e.UpdateChannel(args)
	case "search channel":
		return e.SearchChannelTargets(args)
	case "list channel-provider":
		return e.ListChannelProviders(args)

	// Subsession commands
	case "create subsession":
		return e.CreateSubSession(args)
	case "list subsession":
		return e.ListSubSessions(args)
	case "show subsession":
		return e.ShowSubSession(args)
	case "stop subsession":
		return e.StopSubSession(args)
	case "delete subsession":
		return e.DeleteSubSession(args)
	case "adopt session":
		return e.AdoptSession(args)
	case "promote session":
		return e.PromoteSession(args)
	case "watch session":
		return e.WatchSession(args)
	case "watch lease":
		return e.OpenWatchLease(args)
	case "renew watch":
		return e.RenewWatchLease(args)
	case "unwatch watch":
		return e.CloseWatchLease(args)

	// Memory commands
	case "show memory":
		return e.ShowMemory(args)
	case "list memory":
		return e.ListMemory(args)
	case "search memory":
		return e.SearchMemory(args)
	case "update memory":
		return e.UpdateMemory(args)
	case "delete memory":
		return e.DeleteMemory(args)
	default:
		return protocol.ErrResponse(fmt.Sprintf("unknown command: %s %s", verb, noun))
	}
}

// generateSessionID creates a UUID v4.
func generateSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("failed to generate session ID: %v", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 1
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// clientForMoneypenny returns a (cached) transport.Client for the given moneypenny.
// Caching is important for FIFO clients: they hold a mutex that serialises
// concurrent writes to the same named pipe.
func (e *Executor) clientForMoneypenny(mp *store.Moneypenny) *transport.Client {
	return e.clientManager.GetClient(mp)
}

// sendCommand sends a command to a moneypenny and returns the response.
// The transport layer handles timeout policy and envelope creation.
func (e *Executor) sendCommand(ctx context.Context, mp *store.Moneypenny, method string, data interface{}) (*transport.Response, error) {
	client := e.clientForMoneypenny(mp)
	if client == nil {
		return nil, fmt.Errorf("unsupported transport type %q for moneypenny %q", mp.TransportType, mp.Name)
	}
	creating := method == "create_session" || method == "create_session_with_history" || method == "create_session_with_memory" || method == "create_session_with_artifacts"
	switch method {
	case "create_session", "create_session_with_history", "create_session_with_memory", "create_session_with_artifacts", "get_session", "continue_session", "queue_prompt", "compact_session", "distill_session", "update_session":
		if fields, ok := data.(map[string]interface{}); ok {
			copy := make(map[string]interface{}, len(fields)+1)
			for key, value := range fields {
				copy[key] = value
			}
			copy["gadget_route"] = e.gadgetRoute()
			id, _ := fields["session_id"].(string)
			attachments, err := e.store.SessionPonsonbies(id)
			if err != nil {
				return nil, err
			}
			if spec, explicit := fields["ponsonby_selection"].(string); explicit || creating {
				attachments, err = e.resolvePonsonbies(spec, !explicit)
				if err != nil {
					return nil, err
				}
				if err := e.store.SetPonsonbies(id, attachments); err != nil {
					return nil, err
				}
			}
			// Refresh declared introductions/purpose from the registry on every
			// invocation without making remote curator calls on the critical path.
			stores, err := e.store.ListPonsonbies()
			if err != nil {
				return nil, err
			}
			for i := range attachments {
				for _, p := range stores {
					if p.ID == attachments[i].ID {
						attachments[i].Name = p.Name
						attachments[i].Purpose = p.Purpose
						attachments[i].Introduction = p.Introduction
					}
				}
			}
			delete(copy, "ponsonby_selection")
			copy["ponsonbies"] = attachments
			data = copy
		}
	}

	resp, err := client.SendCommand(ctx, method, data)
	if err != nil {
		return nil, fmt.Errorf("sending %s to %q: %w", method, mp.Name, err)
	}
	if resp.Status == "error" {
		return resp, fmt.Errorf("moneypenny %q returned error: %s (code: %s)", mp.Name, string(resp.Data), resp.ErrorCode)
	}
	return resp, nil
}

// disabledMPs returns the set of disabled moneypenny names. Cached per call.
func (e *Executor) disabledMPs() map[string]bool {
	disabled, err := e.store.DisabledMoneypennyNames()
	if err != nil {
		return nil
	}
	return disabled
}

// isAgentResponseRole reports whether a turn role represents user-facing agent
// output that can serve as the session's "last response". An agent that ends
// its run on a tool call stores no final "assistant" turn (moneypenny keeps the
// trailing narration as an "agent_text" train-of-thought turn instead), so we
// accept "agent_text" too. Without this, scanning for "assistant" alone would
// skip the agent's actual last message and surface a stale earlier assistant
// turn (e.g. the prompt that asked a sub-agent to perform a review).
func isAgentResponseRole(role string) bool {
	return role == "assistant" || role == "agent_text"
}

// pollUntilIdle polls a moneypenny session until it transitions from working to idle.
// Returns the last assistant response.
func (e *Executor) pollUntilIdle(ctx context.Context, mp *store.Moneypenny, sessionID string) (string, error) {
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}

		resp, err := e.sendCommand(ctx, mp, "get_session", map[string]interface{}{"session_id": sessionID})
		if err != nil {
			return "", fmt.Errorf("polling session: %w", err)
		}

		var detail struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(resp.Data, &detail); err != nil {
			return "", fmt.Errorf("parsing poll response: %w", err)
		}

		if detail.Status != "working" {
			// Fetch conversation to get the last assistant response.
			convResp, err := e.sendCommand(ctx, mp, "get_session_conversation", map[string]interface{}{"session_id": sessionID})
			if err != nil {
				return "", fmt.Errorf("fetching conversation: %w", err)
			}
			type turnInfo struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			}
			var turns []turnInfo
			if len(convResp.Data) > 0 && convResp.Data[0] == '[' {
				if err := json.Unmarshal(convResp.Data, &turns); err != nil {
					return "", fmt.Errorf("parsing conversation: %w", err)
				}
			} else {
				var convData struct {
					Conversation []turnInfo `json:"conversation"`
					Revision     int64      `json:"revision"`
					Generation   int64      `json:"generation"`
				}
				if err := json.Unmarshal(convResp.Data, &convData); err != nil {
					return "", fmt.Errorf("parsing conversation: %w", err)
				}
				turns = convData.Conversation
				if err := e.store.ObserveVisible(sessionID, convData.Revision, convData.Generation); err != nil {
					return "", fmt.Errorf("observe synchronous result: %w", err)
				}
				if _, err := e.store.AcknowledgeVisible(sessionID, convData.Revision, convData.Generation); err != nil {
					return "", fmt.Errorf("acknowledge synchronous result: %w", err)
				}
			}
			for i := len(turns) - 1; i >= 0; i-- {
				if isAgentResponseRole(turns[i].Role) {
					return turns[i].Content, nil
				}
			}
			return "", nil
		}
	}
}

// resolveNickArg looks for a --nick/-nick selector in args. When present it
// resolves the nick to a session ID and returns args with the nick flag replaced
// by --session-id <id>. The third return is true when a nick flag was found (so
// the caller applies the result), false when there was nothing to do.
func (e *Executor) resolveNickArg(args []string) ([]string, error, bool) {
	nick := ""
	found := false
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--nick" || a == "-nick":
			found = true
			if i+1 < len(args) {
				nick = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--nick="):
			found = true
			nick = strings.TrimPrefix(a, "--nick=")
		case strings.HasPrefix(a, "-nick="):
			found = true
			nick = strings.TrimPrefix(a, "-nick=")
		default:
			rest = append(rest, a)
		}
	}
	if !found {
		return args, nil, false
	}
	nick = strings.TrimSpace(nick)
	if nick == "" {
		return nil, fmt.Errorf("--nick requires a value"), true
	}
	sess, err := e.store.GetSessionByNick(nick)
	if err != nil {
		return nil, err, true
	}
	if sess == nil {
		return nil, fmt.Errorf("no session with nick %q", nick), true
	}
	// Prepend --session-id so commands that parse positionals in order (e.g.
	// update memory) still receive their positional args intact; parseFlagsFromArgs
	// reorders flags ahead of positionals anyway, so front placement is safe there too.
	rest = append([]string{"--session-id", sess.SessionID}, rest...)
	return rest, nil, true
}

// resolveSessionMoneypenny looks up which moneypenny a session belongs to.
// First checks local tracking, then scans all moneypennies as fallback.
func (e *Executor) resolveSessionMoneypenny(sessionID string) (*store.Moneypenny, error) {
	// Try local tracking first.
	mpName, err := e.store.GetSessionMoneypenny(sessionID)
	if err != nil {
		return nil, fmt.Errorf("looking up session %q: %w", sessionID, err)
	}
	if mpName != "" {
		mp, err := e.store.GetMoneypenny(mpName)
		if err != nil {
			return nil, fmt.Errorf("getting moneypenny %q: %w", mpName, err)
		}
		if mp != nil {
			return mp, nil
		}
	}

	// Fallback: scan all moneypennies for the session.
	mps, err := e.store.ListMoneypennies()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, candidate := range mps {
		resp, err := e.sendCommand(ctx, candidate, "get_session", map[string]interface{}{"session_id": sessionID})
		if err == nil && resp != nil {
			// Track it locally for next time.
			e.store.TrackSession(sessionID, candidate.Name)
			return candidate, nil
		}
	}

	return nil, fmt.Errorf("session %q not found on any moneypenny", sessionID)
}

// stringListFlag is a flag.Value that accumulates repeated string flags into a
// slice, e.g. --attachment a --attachment b → ["a", "b"].
type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// parseFlagsFromArgs creates a new FlagSet, applies the setup function to register flags,
// parses the args, and returns remaining non-flag args.
// It reorders args so flags come before positional args, since Go's flag package
// stops parsing at the first non-flag argument.
func parseFlagsFromArgs(name string, args []string, setup func(fs *flag.FlagSet)) ([]string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard) // suppress flag's built-in usage output on the server
	setup(fs)

	// Separate flags from positional args so flags can appear after positional args.
	// E.g., "SESSION_ID --yolo true" → "--yolo true SESSION_ID"
	var flagArgs, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			// Check if this flag takes a value (next arg is not a flag).
			if !strings.Contains(a, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				// Check if the flag is a boolean flag (no value needed).
				isBool := false
				fs.VisitAll(func(f *flag.Flag) {
					if f.Name == strings.TrimLeft(a, "-") {
						if _, ok := f.Value.(interface{ IsBoolFlag() bool }); ok {
							isBool = true
						}
					}
				})
				if !isBool {
					i++
					flagArgs = append(flagArgs, args[i])
				}
			}
		} else {
			positional = append(positional, a)
		}
	}

	reordered := append(append(flagArgs, "--"), positional...)
	if err := fs.Parse(reordered); err != nil {
		return nil, err
	}
	return fs.Args(), nil
}

// versionLessThan compares two semver strings (e.g. "0.14.1" < "0.14.2").
// Compares integer components left-to-right. Returns false on parse errors.
func versionLessThan(a, b string) bool {
	partsA := strings.Split(a, ".")
	partsB := strings.Split(b, ".")
	maxLen := len(partsA)
	if len(partsB) > maxLen {
		maxLen = len(partsB)
	}
	for i := 0; i < maxLen; i++ {
		var va, vb int
		if i < len(partsA) {
			va, _ = strconv.Atoi(partsA[i])
		}
		if i < len(partsB) {
			vb, _ = strconv.Atoi(partsB[i])
		}
		if va < vb {
			return true
		}
		if va > vb {
			return false
		}
	}
	return false // equal
}

// timestampForClient normalizes an ISO timestamp to raw UTC RFC3339 ("...Z") for
// transmission to clients. Localization to the viewer's timezone happens at each
// display layer (CLI printer, hem TUI, qew browser) — never on the server, whose
// process timezone may differ from the user's. Returns "" if empty/unparseable.
func timestampForClient(ts string) string {
	if ts == "" {
		return ""
	}
	for _, layout := range []string{"2006-01-02T15:04:05Z", time.RFC3339} {
		if t, err := time.Parse(layout, ts); err == nil {
			return t.UTC().Format("2006-01-02T15:04:05Z")
		}
	}
	return ts
}

// moneypennyAddress returns a display address for a moneypenny.
func moneypennyAddress(mp *store.Moneypenny) string {
	switch mp.TransportType {
	case store.TransportFIFO:
		dir := filepath.Dir(mp.FIFOIn)
		if filepath.Dir(mp.FIFOOut) == dir {
			return dir
		}
		return mp.FIFOIn + " / " + mp.FIFOOut
	case store.TransportMI6:
		return mp.MI6Addr
	default:
		return "unknown"
	}
}

// ---------------------------------------------------------------------------
// Result types for structured responses
// ---------------------------------------------------------------------------

type TextResult struct {
	Message string `json:"message"`
}

// MemoryNodeView is a single memory node as exposed to TUI/Qew clients.
type MemoryNodeView struct {
	Path        string `json:"path"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Body        string `json:"body,omitempty"`
}

// MemoryResult is returned by the memory commands. Message carries the
// human/agent-facing text (CLI renders this), while the structured fields let
// the TUI and Qew render the tree, a node, search results, etc. Kind is one of
// "outline", "node", "list", "search", or "write".
type MemoryResult struct {
	Message  string           `json:"message"`
	Kind     string           `json:"kind"`
	Outline  string           `json:"outline,omitempty"`
	Nodes    []MemoryNodeView `json:"nodes,omitempty"`
	Node     *MemoryNodeView  `json:"node,omitempty"`
	Children []MemoryNodeView `json:"children,omitempty"`
	Results  []MemoryNodeView `json:"results,omitempty"`
	Path     string           `json:"path,omitempty"`
	Deleted  int              `json:"deleted,omitempty"`
}

type TableResult struct {
	Headers  []string   `json:"headers"`
	Rows     [][]string `json:"rows"`
	Warnings []string   `json:"warnings,omitempty"`
}

type SessionCreatedResult struct {
	SessionID string `json:"session_id"`
	Response  string `json:"response,omitempty"`
	Async     bool   `json:"async"`
}

type SessionContinuedResult struct {
	SessionID   string `json:"session_id"`
	Response    string `json:"response,omitempty"`
	Async       bool   `json:"async"`
	Queued      bool   `json:"queued,omitempty"`
	Accepted    bool   `json:"accepted"`
	OperationID string `json:"operation_id,omitempty"`
}

type SessionStateResult struct {
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
}

type SessionLastResult struct {
	SessionID string `json:"session_id"`
	Response  string `json:"response"`
}

type SessionShowResult struct {
	envelope.SessionReport
	Questionnaires            *[]questionnaire.Card       `json:"questionnaires,omitempty"`
	GadgetCapabilities        envelope.GadgetCapabilities `json:"gadget_capabilities"`
	SessionID                 string                      `json:"session_id"`
	Moneypenny                string                      `json:"moneypenny"`
	Name                      string                      `json:"name"`
	Agent                     string                      `json:"agent"`
	SystemPrompt              string                      `json:"system_prompt"`
	Model                     string                      `json:"model,omitempty"`
	Effort                    string                      `json:"effort,omitempty"`
	ContextTier               string                      `json:"context_tier,omitempty"`
	Yolo                      bool                        `json:"yolo"`
	Memory                    bool                        `json:"memory"`
	Path                      string                      `json:"path"`
	Status                    string                      `json:"status"`
	Project                   string                      `json:"project,omitempty"`
	Traits                    []string                    `json:"traits"`
	Ponsonbies                []envelope.Ponsonby         `json:"ponsonbies"`
	Nick                      string                      `json:"nick,omitempty"`
	CompactionMode            string                      `json:"compaction_mode,omitempty"`
	CompactionThresholdTokens int                         `json:"compaction_threshold_tokens"`
	ContextTokens             int                         `json:"context_tokens,omitempty"`
	ContextWindow             int                         `json:"context_window,omitempty"`
	OpenCodeCost              float64                     `json:"opencode_cost,omitempty"`
	Environment               map[string]string           `json:"environment,omitempty"`
}

const gadgetsMarker = "\nYou have access to agent orchestration using the"
const memoryMarker = "\nYou have a persistent session memory managed by hem."
const memoryMarkerLegacy = "\nYou have a persistent memory for this session."

// findMemoryMarker returns the index of the memory marker in s, checking both
// current and legacy markers. Returns -1 if not found. Retained so legacy
// hem-injected memory blocks are stripped from inherited system prompts; memory
// instructions are now injected by moneypenny at runtime.
func findMemoryMarker(s string) int {
	if idx := strings.Index(s, memoryMarker); idx >= 0 {
		return idx
	}
	return strings.Index(s, memoryMarkerLegacy)
}

// Nickname block: a short identity line composed at the very top of the system
// prompt (before the base prompt), wrapped in sentinel markers so it can be
// stripped and recomposed independently. Canonical order becomes:
// nick → base → traits → gadgets → memory.
const nickBeginMarker = "<!--james:nick:begin-->"
const nickEndMarker = "<!--james:nick:end-->"

// nickTitle title-cases the nick for display in the identity line (e.g. "ian" →
// "Ian"). Multi-word nicks capitalize each word.
func nickTitle(nick string) string {
	nick = strings.TrimSpace(nick)
	if nick == "" {
		return ""
	}
	parts := strings.Fields(nick)
	for i, p := range parts {
		r := []rune(p)
		r[0] = []rune(strings.ToUpper(string(r[0])))[0]
		parts[i] = string(r)
	}
	return strings.Join(parts, " ")
}

// nickSystemPrompt renders the identity block for a nick. Returns "" when empty.
func nickSystemPrompt(nick string) string {
	title := nickTitle(nick)
	if title == "" {
		return ""
	}
	// Sanitize so a nick containing our markers can't corrupt later strips.
	title = strings.ReplaceAll(title, nickBeginMarker, "")
	title = strings.ReplaceAll(title, nickEndMarker, "")
	return fmt.Sprintf("%s\nYour name is %s, you may refer to yourself as such.\n%s\n\n", nickBeginMarker, title, nickEndMarker)
}

// stripNickBlock removes the nick block (markers inclusive) from a system prompt.
// Returns the prompt unchanged if no complete block is present.
func stripNickBlock(sp string) string {
	bi := strings.Index(sp, nickBeginMarker)
	if bi < 0 {
		return sp
	}
	ei := strings.Index(sp[bi:], nickEndMarker)
	if ei < 0 {
		return sp
	}
	end := bi + ei + len(nickEndMarker)
	// Also consume the trailing newlines we append after the end marker.
	for end < len(sp) && sp[end] == '\n' {
		end++
	}
	return sp[:bi] + sp[end:]
}

// applyNickBlock strips any existing nick block and, when nick is non-empty,
// prepends a fresh one at the very top of the system prompt.
func applyNickBlock(sp, nick string) string {
	sp = stripNickBlock(sp)
	block := nickSystemPrompt(nick)
	if block == "" {
		return sp
	}
	return block + sp
}

// Traits are reusable, hem-level system-prompt snippets composed into the
// agent's system prompt. The block is wrapped in sentinel markers so it can be
// stripped and recomposed regardless of the (arbitrary) trait content. The
// canonical system-prompt order is: base → traits → gadgets → memory.
const traitsBeginMarker = "\n<!--james:traits:begin-->"
const traitsEndMarker = "\n<!--james:traits:end-->"

// traitsSystemPrompt renders the traits block for the given traits. Returns ""
// when no traits are supplied.
func traitsSystemPrompt(traits []*store.Trait) string {
	if len(traits) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(traitsBeginMarker)
	b.WriteString("\n\nThe following traits describe how you should approach your work:\n")
	// Strip our sentinel markers from arbitrary trait content so a trait whose
	// text happens to contain a marker can't truncate the block on later strips.
	sanitize := func(s string) string {
		s = strings.ReplaceAll(s, traitsBeginMarker, "")
		s = strings.ReplaceAll(s, traitsEndMarker, "")
		return s
	}
	for _, t := range traits {
		b.WriteString("\n## ")
		b.WriteString(sanitize(t.Name))
		b.WriteString("\n")
		b.WriteString(sanitize(t.Prompt))
		b.WriteString("\n")
	}
	b.WriteString(traitsEndMarker)
	return b.String()
}

// stripTraitsBlock removes the traits block (markers inclusive) from a system
// prompt. Returns the prompt unchanged if no complete block is present.
func stripTraitsBlock(sp string) string {
	bi := strings.Index(sp, strings.TrimPrefix(traitsBeginMarker, "\n"))
	if bi < 0 {
		return sp
	}
	endMarker := strings.TrimPrefix(traitsEndMarker, "\n")
	ei := strings.Index(sp[bi:], endMarker)
	if ei < 0 {
		return sp
	}
	end := bi + ei + len(endMarker)
	if bi > 0 && sp[bi-1] == '\n' {
		bi--
	}
	return sp[:bi] + sp[end:]
}

// insertTraitsBlock inserts a traits block after the base prompt but before any
// gadgets or memory blocks, preserving the canonical ordering.
func insertTraitsBlock(sp, block string) string {
	if block == "" {
		return sp
	}
	insertAt := len(sp)
	if gi := strings.Index(sp, gadgetsMarker); gi >= 0 && gi < insertAt {
		insertAt = gi
	}
	if mi := findMemoryMarker(sp); mi >= 0 && mi < insertAt {
		insertAt = mi
	}
	return sp[:insertAt] + block + sp[insertAt:]
}

// resolveTraits resolves a comma-separated list of trait IDs or names into
// Trait records, preserving order and de-duplicating. Unknown traits error.
func (e *Executor) resolveTraits(spec string) ([]*store.Trait, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	var out []*store.Trait
	seen := map[string]bool{}
	for _, part := range strings.Split(spec, ",") {
		ref := strings.TrimSpace(part)
		if ref == "" {
			continue
		}
		t, err := e.store.GetTrait(ref)
		if err != nil {
			return nil, err
		}
		if t == nil {
			return nil, fmt.Errorf("trait %q not found", ref)
		}
		if seen[t.ID] {
			continue
		}
		seen[t.ID] = true
		out = append(out, t)
	}
	return out, nil
}

type ConversationTurn struct {
	ID              int64  `json:"id"`
	Role            string `json:"role"`
	Content         string `json:"content"`
	SourceSessionID string `json:"source_session_id,omitempty"`
	SourceName      string `json:"source_name,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
}

type HistoryResult struct {
	envelope.SessionReport
	SessionID    string             `json:"session_id"`
	Conversation []ConversationTurn `json:"conversation"`
	Total        int                `json:"total"` // total turns in the session
	Revision     int64              `json:"revision"`
	Generation   int64              `json:"generation"`
	NextCursor   string             `json:"next_cursor,omitempty"`
	HasMore      bool               `json:"has_more,omitempty"`
}

type ProjectResult struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Status              string `json:"status"`
	Category            string `json:"category"`
	Moneypenny          string `json:"moneypenny"`
	Paths               string `json:"paths"`
	DefaultAgent        string `json:"default_agent"`
	DefaultSystemPrompt string `json:"default_system_prompt"`
}

type TraitResult struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Prompt           string `json:"prompt"`
	EnabledByDefault bool   `json:"enabled_by_default"`
}

// CommandResult is returned by the run command.
type CommandResult struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
}

// ---------------------------------------------------------------------------
// Moneypenny commands
// ---------------------------------------------------------------------------

func (e *Executor) AddMoneypenny(args []string) *protocol.Response {
	var name, fifoFolder, fifoIn, fifoOut, mi6Addr, mi6ServerFingerprint, sessionID string
	var local bool

	remaining, err := parseFlagsFromArgs("add-moneypenny", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "n", "", "moneypenny name")
		fs.StringVar(&name, "name", "", "moneypenny name")
		fs.BoolVar(&local, "local", false, "use default local FIFO path (~/.config/james/moneypenny/fifo)")
		fs.StringVar(&fifoFolder, "fifo-folder", "", "folder containing moneypenny-in and moneypenny-out FIFOs")
		fs.StringVar(&fifoIn, "fifo-in", "", "path to moneypenny input FIFO")
		fs.StringVar(&fifoOut, "fifo-out", "", "path to moneypenny output FIFO")
		fs.StringVar(&mi6Addr, "mi6", "", "MI6 address (host or host/session_id)")
		fs.StringVar(&mi6ServerFingerprint, "mi6-server-fingerprint", "", "required SHA256 fingerprint of the MI6 server")
		fs.StringVar(&sessionID, "session-id", "", "MI6 session ID (combined with --mi6 host)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	_ = remaining

	// --local resolves to the default moneypenny FIFO path.
	if local && fifoFolder == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("cannot determine home directory: %v", err))
		}
		fifoFolder = filepath.Join(home, ".config", "james", "moneypenny", "fifo")
	}

	if name == "" {
		return protocol.ErrResponse("--name / -n is required")
	}

	// If --session-id is provided without --mi6, use default mi6.
	if sessionID != "" && mi6Addr == "" {
		if v, _ := e.store.GetDefault("mi6"); v != "" {
			mi6Addr = v
		}
	}

	// Combine mi6 host + session-id if both provided separately.
	if mi6Addr != "" && sessionID != "" {
		// If mi6Addr already contains a session (has /), replace it.
		if strings.Contains(mi6Addr, "/") {
			mi6Addr = mi6Addr[:strings.Index(mi6Addr, "/")] + "/" + sessionID
		} else {
			mi6Addr = mi6Addr + "/" + sessionID
		}
	}

	hasFIFOFolder := fifoFolder != ""
	hasFIFOPaths := fifoIn != "" || fifoOut != ""
	hasMI6 := mi6Addr != ""

	specCount := 0
	if hasFIFOFolder {
		specCount++
	}
	if hasFIFOPaths {
		specCount++
	}
	if hasMI6 {
		specCount++
	}
	if specCount != 1 {
		return protocol.ErrResponse("exactly one transport must be specified: --fifo-folder, --fifo-in/--fifo-out, or --mi6")
	}

	// MI6 address must contain a session ID (host/session_id).
	if hasMI6 && !strings.Contains(mi6Addr, "/") {
		return protocol.ErrResponse("MI6 address must include a session ID (host/session_id) — use --session-id or include it in --mi6")
	}
	if hasMI6 && mi6ServerFingerprint == "" {
		return protocol.ErrResponse("--mi6-server-fingerprint is required with --mi6")
	}

	mp := &store.Moneypenny{
		Name:      name,
		Enabled:   true,
		CreatedAt: time.Now(),
	}

	switch {
	case hasFIFOFolder:
		mp.TransportType = store.TransportFIFO
		mp.FIFOIn = filepath.Join(fifoFolder, "moneypenny-in")
		mp.FIFOOut = filepath.Join(fifoFolder, "moneypenny-out")
	case hasFIFOPaths:
		if fifoIn == "" || fifoOut == "" {
			return protocol.ErrResponse("both --fifo-in and --fifo-out are required when specifying FIFO paths directly")
		}
		mp.TransportType = store.TransportFIFO
		mp.FIFOIn = fifoIn
		mp.FIFOOut = fifoOut
	case hasMI6:
		mp.TransportType = store.TransportMI6
		mp.MI6Addr = mi6Addr
		mp.MI6ServerFingerprint = mi6ServerFingerprint
	}

	if err := e.store.AddMoneypenny(mp); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("storing moneypenny: %v", err))
	}

	// Validate connectivity by sending get_version.
	client := e.clientForMoneypenny(mp)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := client.SendCommand(ctx, "get_version", nil)
	if err != nil {
		_ = e.store.DeleteMoneypenny(name)
		return protocol.ErrResponse(fmt.Sprintf("connectivity check failed for %q: %v", name, err))
	}
	if resp.Status == "error" {
		_ = e.store.DeleteMoneypenny(name)
		return protocol.ErrResponse(fmt.Sprintf("connectivity check failed for %q: moneypenny returned error: %s", name, string(resp.Data)))
	}

	var versionData struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(resp.Data, &versionData); err != nil {
		versionData.Version = string(resp.Data)
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Added moneypenny %q (%s). Version: %s", name, mp.TransportType, versionData.Version),
	})
}

func (e *Executor) ListMoneypennies(args []string) *protocol.Response {
	mps, err := e.store.ListMoneypennies()
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	result := TableResult{
		Headers: []string{"Name", "Type", "Address", "Default", "Enabled"},
	}
	for _, mp := range mps {
		def := ""
		if mp.IsDefault {
			def = "*"
		}
		enabled := "true"
		if !mp.Enabled {
			enabled = "false"
		}
		result.Rows = append(result.Rows, []string{
			mp.Name,
			mp.TransportType,
			moneypennyAddress(mp),
			def,
			enabled,
		})
	}

	return protocol.OKResponse(result)
}

func (e *Executor) PingMoneypenny(args []string) *protocol.Response {
	var name string
	_, err := parseFlagsFromArgs("ping-moneypenny", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "n", "", "moneypenny name")
		fs.StringVar(&name, "name", "", "moneypenny name")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if name == "" {
		return protocol.ErrResponse("--name / -n is required")
	}

	mp, err := e.store.GetMoneypenny(name)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", name))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := e.sendCommand(ctx, mp, "get_version", nil)
	if err != nil {
		e.markMPUnavailable(name)
		return protocol.ErrResponse(fmt.Sprintf("ping failed: %v", err))
	}

	// Successful ping clears any cooldown.
	e.clientManager.ClearCooldown(name)

	var versionData struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(resp.Data, &versionData); err != nil {
		versionData.Version = string(resp.Data)
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Moneypenny %q is reachable. Version: %s", name, versionData.Version),
	})
}

// GetMoneypennyLogs retrieves the newest daemon log lines through the configured transport.
func (e *Executor) GetMoneypennyLogs(args []string) *protocol.Response {
	var name string
	var lines int
	_, err := parseFlagsFromArgs("logs-moneypenny", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "n", "", "moneypenny name")
		fs.StringVar(&name, "name", "", "moneypenny name")
		fs.IntVar(&lines, "lines", 100, "number of final log lines to retrieve")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if name == "" {
		return protocol.ErrResponse("--name / -n is required")
	}

	mp, err := e.store.GetMoneypenny(name)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", name))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := e.sendCommand(ctx, mp, "get_logs", map[string]int{"lines": lines})
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("get_logs failed: %v", err))
	}

	var result struct {
		Content   string `json:"content"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("decode moneypenny logs: %v", err))
	}
	if result.Content == "" {
		return protocol.OKResponse(TextResult{Message: "No log lines available."})
	}
	if result.Truncated {
		result.Content = "[earlier log output omitted because the final 2 MiB limit was reached]\n" + result.Content
	}
	return protocol.OKResponse(TextResult{Message: result.Content})
}

// CheckUpdate triggers an immediate update check on a moneypenny. The check
// runs asynchronously on the moneypenny side; this command returns as soon as
// the trigger is queued.
func (e *Executor) CheckUpdate(args []string) *protocol.Response {
	var name string
	_, err := parseFlagsFromArgs("check-update", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "n", "", "moneypenny name (defaults to default moneypenny)")
		fs.StringVar(&name, "name", "", "moneypenny name")
		fs.StringVar(&name, "m", "", "moneypenny name")
		fs.StringVar(&name, "moneypenny", "", "moneypenny name")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if name == "" {
		name, _ = e.store.GetDefault("moneypenny")
	}
	if name == "" {
		return protocol.ErrResponse("--name / -n is required (or set a default with 'hem set-default moneypenny')")
	}

	mp, err := e.store.GetMoneypenny(name)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", name))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := e.sendCommand(ctx, mp, "check_update", nil)
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("check_update failed: %v", err))
	}

	var result struct {
		Queued bool `json:"queued"`
	}
	_ = json.Unmarshal(resp.Data, &result)

	msg := fmt.Sprintf("Update check queued on moneypenny %q.", name)
	if !result.Queued {
		msg = fmt.Sprintf("Update check already pending on moneypenny %q.", name)
	}
	return protocol.OKResponse(TextResult{Message: msg})
}

// ForceUpdate queues a remote update that bypasses the moneypenny idle gate.
// The moneypenny restarts after it has downloaded and verified the release.
func (e *Executor) ForceUpdate(args []string) *protocol.Response {
	var name string
	_, err := parseFlagsFromArgs("force-update", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "n", "", "moneypenny name (defaults to default moneypenny)")
		fs.StringVar(&name, "name", "", "moneypenny name")
		fs.StringVar(&name, "m", "", "moneypenny name")
		fs.StringVar(&name, "moneypenny", "", "moneypenny name")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if name == "" {
		name, _ = e.store.GetDefault("moneypenny")
	}
	if name == "" {
		return protocol.ErrResponse("--name / -n is required (or set a default with 'hem set-default moneypenny')")
	}
	mp, err := e.store.GetMoneypenny(name)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", name))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := e.sendCommand(ctx, mp, "force_update", nil)
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("force_update failed: %v", err))
	}
	var result struct {
		Queued bool `json:"queued"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("decode force_update response: %v", err))
	}
	if !result.Queued {
		return protocol.OKResponse(TextResult{Message: fmt.Sprintf("Force update already pending or running on moneypenny %q.", name)})
	}
	return protocol.OKResponse(TextResult{Message: fmt.Sprintf("Force update requested on moneypenny %q; a newer verified release will restart the daemon and may interrupt active sessions.", name)})
}

func (e *Executor) DeleteMoneypenny(args []string) *protocol.Response {
	var name string
	_, err := parseFlagsFromArgs("delete-moneypenny", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "n", "", "moneypenny name")
		fs.StringVar(&name, "name", "", "moneypenny name")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if name == "" {
		return protocol.ErrResponse("--name / -n is required")
	}

	mp, err := e.store.GetMoneypenny(name)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", name))
	}

	if err := e.store.DeleteMoneypenny(name); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Deleted moneypenny %q (and its tracked sessions).", name),
	})
}

func (e *Executor) RenameMoneypenny(args []string) *protocol.Response {
	var oldName, newName string
	_, err := parseFlagsFromArgs("rename-moneypenny", args, func(fs *flag.FlagSet) {
		fs.StringVar(&oldName, "n", "", "current moneypenny name")
		fs.StringVar(&oldName, "name", "", "current moneypenny name")
		fs.StringVar(&newName, "new-name", "", "new moneypenny name")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if oldName == "" || strings.TrimSpace(newName) == "" {
		return protocol.ErrResponse("--name and --new-name are required")
	}
	if err := e.store.RenameMoneypenny(oldName, newName); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	e.clientManager.Rename(oldName, newName)
	e.cacheManager.Rename(oldName, newName)
	return protocol.OKResponse(TextResult{Message: fmt.Sprintf("Renamed moneypenny %q to %q.", oldName, newName)})
}

func (e *Executor) EnableMoneypenny(args []string, enabled bool) *protocol.Response {
	var name string
	verb := "enable"
	if !enabled {
		verb = "disable"
	}
	_, err := parseFlagsFromArgs(verb+"-moneypenny", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "n", "", "moneypenny name")
		fs.StringVar(&name, "name", "", "moneypenny name")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if name == "" {
		return protocol.ErrResponse("--name / -n is required")
	}

	if err := e.store.SetMoneypennyEnabled(name, enabled); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Clear cooldown when re-enabling so the MP is queried immediately.
	if enabled {
		e.clientManager.ClearCooldown(name)
	}

	action := "enabled"
	if !enabled {
		action = "disabled"
	}
	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Moneypenny %q %s.", name, action),
	})
}

func (e *Executor) SetDefaultMoneypenny(args []string) *protocol.Response {
	var name string
	_, err := parseFlagsFromArgs("set-default-moneypenny", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "n", "", "moneypenny name")
		fs.StringVar(&name, "name", "", "moneypenny name")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if name == "" {
		return protocol.ErrResponse("--name / -n is required")
	}

	if err := e.store.SetDefaultMoneypenny(name); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Default moneypenny set to %q.", name),
	})
}

// SetDefaultValue sets a default value (agent, path).
func (e *Executor) SetDefaultValue(key string, args []string) *protocol.Response {
	if len(args) == 0 {
		return protocol.ErrResponse(fmt.Sprintf("value is required: hem set-default %s VALUE", key))
	}
	value := args[0]

	if err := e.store.SetDefault(key, value); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Default %s set to %q.", key, value),
	})
}

// GetDefaultValue returns a default value.
func (e *Executor) GetDefaultValue(key string) *protocol.Response {
	var value string
	var err error
	if key == "moneypenny" {
		var mp *store.Moneypenny
		mp, err = e.store.GetDefaultMoneypenny()
		if mp != nil {
			value = mp.Name
		}
	} else {
		value, err = e.store.GetDefault(key)
	}
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if value == "" {
		return protocol.OKResponse(TextResult{
			Message: fmt.Sprintf("No default %s set.", key),
		})
	}
	return protocol.OKResponse(TextResult{
		Message: value,
	})
}

// ListDefaults lists all defaults.
func (e *Executor) ListDefaults(args []string) *protocol.Response {
	defaults, err := e.store.ListDefaults()
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Also include the moneypenny default from its own table.
	mp, err := e.store.GetDefaultMoneypenny()
	if err == nil && mp != nil {
		defaults["moneypenny"] = mp.Name
	}

	result := TableResult{
		Headers: []string{"Key", "Value"},
	}
	for k, v := range defaults {
		result.Rows = append(result.Rows, []string{k, v})
	}

	return protocol.OKResponse(result)
}

// validSettings lists the settings that can be toggled with enable/disable.
// validSettings lists the settings that can be toggled with enable/disable.
var validSettings = map[string]bool{
	"schedule-system-prompt":  true,
	"schedule-system-prompts": true,
}

// normalizeSetting maps aliases to canonical setting names.
func normalizeSetting(name string) string {
	if name == "schedule-system-prompts" {
		return "schedule-system-prompt"
	}
	return name
}

// EnableSetting enables a boolean setting.
func (e *Executor) EnableSetting(name string) *protocol.Response {
	if !validSettings[name] {
		return protocol.ErrResponse(fmt.Sprintf("unknown setting: %q", name))
	}
	name = normalizeSetting(name)
	if err := e.store.SetDefault(name, "true"); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(TextResult{Message: fmt.Sprintf("%s enabled.", name)})
}

// DisableSetting disables a boolean setting.
func (e *Executor) DisableSetting(name string) *protocol.Response {
	if !validSettings[name] {
		return protocol.ErrResponse(fmt.Sprintf("unknown setting: %q", name))
	}
	name = normalizeSetting(name)
	if err := e.store.SetDefault(name, "false"); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(TextResult{Message: fmt.Sprintf("%s disabled.", name)})
}

// ---------------------------------------------------------------------------
// Session commands
// ---------------------------------------------------------------------------

func (e *Executor) CreateSession(args []string) *protocol.Response {
	var projectNameOrID, fromID string
	var compactionThresholdTokens int
	params := &sessionParams{}
	var capabilityFlags gadgetCapabilityFlags

	// Detect whether --traits was explicitly provided. When absent, default-enabled
	// traits are applied; when present (even empty), the given selection is used verbatim.
	traitsExplicit := false
	for _, a := range args {
		if a == "--traits" || a == "-traits" || strings.HasPrefix(a, "--traits=") || strings.HasPrefix(a, "-traits=") {
			traitsExplicit = true
			break
		}
	}

	remaining, err := parseFlagsFromArgs("create-session", args, func(fs *flag.FlagSet) {
		capabilityFlags.register(fs)
		fs.StringVar(&fromID, "from", "", "originating agent session ID (set automatically by gadgets)")
		fs.StringVar(&params.MoneypennyName, "m", "", "moneypenny name")
		fs.StringVar(&params.MoneypennyName, "moneypenny", "", "moneypenny name")
		fs.StringVar(&params.Agent, "agent", "", "agent to use")
		fs.StringVar(&params.Model, "model", "", "model to use (e.g. sonnet, opus)")
		fs.StringVar(&params.Effort, "effort", "", "reasoning effort level (e.g. low, medium, high)")
		fs.StringVar(&params.ContextTier, "context", "", "copilot context-window tier: default or long_context (copilot only)")
		fs.StringVar(&params.SessionName, "name", "", "session name")
		fs.StringVar(&params.SystemPrompt, "system-prompt", "", "system prompt")
		fs.BoolVar(&params.Yolo, "yolo", false, "enable yolo mode")
		fs.StringVar(&params.Path, "path", "", "working directory path")
		params.workspaceFlags(fs)
		fs.StringVar(&params.CompactionMode, "compaction", "", "compaction mode: agent or custom")
		fs.IntVar(&compactionThresholdTokens, "compaction-threshold-tokens", 0, "custom compaction threshold in tokens (10000-900000)")
		fs.BoolVar(&params.Async, "async", false, "return immediately without waiting for response")
		fs.StringVar(&projectNameOrID, "project", "", "project name or ID")
		fs.StringVar(&params.TraitsSpec, "traits", "", "comma-separated trait IDs/names to apply")
		fs.StringVar(&params.PonsonbiesSpec, "ponsonbies", "", "shared memory stores (comma-separated names/IDs; :read for read-only; empty opts out)")
		fs.StringVar(&params.Nick, "nick", "", "optional short nickname/alias for the session")
		fs.Var(&params.Environment, "env", "agent environment variable NAME=VALUE (repeatable)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if err := params.validateWorkspace(args); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if flagSeenIn(args, "compaction-threshold-tokens") {
		if err := envelope.ValidateCompactionThresholdTokens(compactionThresholdTokens); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		params.CompactionThresholdTokens = &compactionThresholdTokens
	}

	params.GadgetCapabilities = capabilityFlags.apply(nil)
	params.PonsonbiesExplicit = flagSeenIn(args, "ponsonbies")

	// Apply project defaults if specified.
	if err := e.applyProjectDefaults(params, projectNameOrID); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	e.applyDefaultPath(params)

	// Resolve moneypenny.
	mp, err := e.resolveMoneypennyForSession(params.MoneypennyName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Validate and extract prompt.
	prompt, err := validatePrompt(remaining)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	params.Agent, err = e.resolveSessionAgent(mp, params.Agent)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	sessionID := generateSessionID()
	params.SessionName = generateSessionName(prompt, params.SessionName)

	// Resolve and append traits (reusable system-prompt snippets) first, so the
	// canonical order is base → traits → gadgets → memory. When --traits was not
	// provided at all, apply the default-enabled traits.
	if !traitsExplicit && params.TraitsSpec == "" {
		defaultTraits, derr := e.store.ListTraits()
		if derr != nil {
			return protocol.ErrResponse(derr.Error())
		}
		var ids []string
		for _, t := range defaultTraits {
			if t.EnabledByDefault {
				ids = append(ids, t.ID)
			}
		}
		params.TraitsSpec = strings.Join(ids, ",")
	}

	traits, err := e.resolveTraits(params.TraitsSpec)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	for _, t := range traits {
		params.TraitIDs = append(params.TraitIDs, t.ID)
	}
	params.SystemPrompt += traitsSystemPrompt(traits)

	e.addGadgetEnvironmentValues(&params.Environment)

	// Memory instructions are injected by the moneypenny at runtime; clients
	// access the memory tree through daemon commands.

	// Prepend the nickname block at the very top so ordering is
	// nick → base → traits → gadgets → memory.
	if err := e.prepareSessionNick(params); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Build command data.
	if _, err := e.resolvePonsonbies(params.PonsonbiesSpec, !params.PonsonbiesExplicit); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	cmdData, err := buildCreateSessionData(params, sessionID, prompt)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if fromID != "" {
		cmdData["source_session_id"] = fromID
		cmdData["source_name"] = e.agentOriginLabel(fromID)
	}

	// Track session locally.
	if params.ProjectID != "" {
		if err := e.store.TrackSession(sessionID, mp.Name, params.ProjectID); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("tracking session: %v", err))
		}
	} else {
		if err := e.store.TrackSession(sessionID, mp.Name); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("tracking session: %v", err))
		}
	}

	// Send create_session command to moneypenny.
	ctx := context.Background()
	_, err = e.sendCommand(ctx, mp, "create_session", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	// Persist the selected traits mapping after the create succeeds, so a
	// failed create doesn't leave an orphaned mapping.
	if len(params.TraitIDs) > 0 {
		if err := e.store.SetSessionTraits(sessionID, params.TraitIDs); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("persisting session traits: %v", err))
		}
	}
	// Persist the nickname after the create succeeds.
	if params.Nick != "" {
		if err := e.store.SetSessionNick(sessionID, params.Nick); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("persisting session nick: %v", err))
		}
	}
	e.invalidateMPCache(mp.Name)
	// Warm the model cache for this (mp, agent) so the next wizard open is
	// instant. Honors the refresh floor so back-to-back creates don't
	// hammer the slow copilot model query.
	e.asyncRefreshModelCache(mp, params.Agent)

	if params.Async {
		return protocol.OKResponse(SessionCreatedResult{
			SessionID: sessionID,
			Async:     true,
		})
	}

	// Poll until agent completes.
	response, err := e.pollUntilIdle(ctx, mp, sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	e.invalidateMPCache(mp.Name)

	// Sync mode: the caller will see the response, mark as reviewed.
	_ = e.store.SetSessionReviewed(sessionID, true)

	return protocol.OKResponse(SessionCreatedResult{
		SessionID: sessionID,
		Response:  response,
	})
}

func (e *Executor) ContinueSession(args []string) *protocol.Response {
	var sessionID, callbackPrompt, model, effort, contextTier, fromID string
	var operationID string
	var async bool
	var attachments stringListFlag

	remaining, err := parseFlagsFromArgs("continue-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.BoolVar(&async, "async", false, "return immediately without waiting for response")
		fs.StringVar(&callbackPrompt, "callback", "", "prompt to queue to parent when session completes (use with --async on sub-sessions)")
		fs.StringVar(&model, "model", "", "temporary model override for this prompt (empty = session default)")
		fs.StringVar(&effort, "effort", "", "temporary effort/complexity override for this prompt (empty = session default)")
		fs.StringVar(&contextTier, "context", "", "temporary copilot context-tier override for this prompt: default or long_context (empty = session default)")
		fs.StringVar(&fromID, "from", "", "originating agent session ID (set automatically by gadgets)")
		fs.StringVar(&operationID, "operation-id", "", "durable client operation id (safe to retry)")
		fs.Var(&attachments, "attachment", "absolute path of an attachment saved on the moneypenny (repeatable)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
		remaining = remaining[1:]
	}

	prompt := strings.TrimSpace(strings.Join(remaining, " "))
	if prompt == "" {
		return protocol.ErrResponse("prompt is required")
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// If session was completed, reactivate it.
	if hemStatus, _ := e.store.GetSessionHemStatus(sessionID); hemStatus == "completed" {
		_ = e.store.SetSessionHemStatus(sessionID, "active")
	}

	if fromID == "" {
		_ = e.store.SetSessionReviewed(sessionID, false)
	}

	cmdData := map[string]interface{}{
		"session_id": sessionID,
		"prompt":     prompt,
	}
	if operationID != "" {
		cmdData["operation_id"] = operationID
	}
	if fromID != "" {
		cmdData["source_session_id"] = fromID
		cmdData["source_name"] = e.agentOriginLabel(fromID)
	}
	if model != "" {
		cmdData["model"] = model
	}
	if effort != "" {
		cmdData["effort"] = effort
	}
	if contextTier != "" {
		cmdData["context_tier"] = contextTier
	}
	if len(attachments) > 0 {
		cmdData["attachments"] = []string(attachments)
	}

	ctx := context.Background()
	_, err = e.sendCommand(ctx, mp, "continue_session", cmdData)
	if err != nil {
		// If session is busy, queue the prompt instead.
		if isSessionNotIdle(err) {
			_, queueErr := e.sendCommand(ctx, mp, "queue_prompt", cmdData)
			if queueErr != nil {
				return protocol.ErrResponse(fmt.Sprintf("queueing prompt: %v", queueErr))
			}
			return protocol.OKResponse(SessionContinuedResult{
				SessionID:   sessionID,
				Queued:      true,
				Accepted:    true,
				OperationID: operationID,
			})
		}
		return protocol.ErrResponse(err.Error())
	}
	e.invalidateMPCache(mp.Name)

	// Store callback prompt if provided (for sub-sessions with async).
	if callbackPrompt != "" {
		_ = e.store.SetSessionCallback(sessionID, callbackPrompt)
	}

	if async {
		return protocol.OKResponse(SessionContinuedResult{
			SessionID:   sessionID,
			Async:       true,
			Accepted:    true,
			OperationID: operationID,
		})
	}

	// Poll until agent completes.
	response, err := e.pollUntilIdle(ctx, mp, sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	e.invalidateMPCache(mp.Name)

	// Sync mode: the caller will see the response, mark as reviewed.
	_ = e.store.SetSessionReviewed(sessionID, true)

	return protocol.OKResponse(SessionContinuedResult{
		SessionID:   sessionID,
		Response:    response,
		Accepted:    true,
		OperationID: operationID,
	})
}

// CallbackSession delivers a callback message from a subagent (--from) to a
// parent session. Unlike a normal continue, the message is recorded with the
// "callback" role so it renders as a highlighted subagent callback rather than a
// user message. The origin session is resolved to a friendly label (nick/name)
// and prefixed to the message so the parent agent knows which subagent reported.
func (e *Executor) CallbackSession(args []string) *protocol.Response {
	var parentID, fromID string

	remaining, err := parseFlagsFromArgs("callback-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&parentID, "session-id", "", "parent session ID to deliver the callback to")
		fs.StringVar(&fromID, "from", "", "origin session ID (the subagent reporting back)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if parentID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("parent session_id is required")
		}
		parentID = remaining[0]
		remaining = remaining[1:]
	}

	message := strings.TrimSpace(strings.Join(remaining, " "))
	if message == "" {
		return protocol.ErrResponse("callback message is required")
	}

	mp, err := e.resolveSessionMoneypenny(parentID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Build a friendly origin label (nick · name, falling back to name / nick /
	// short id) so the parent knows which subagent reported.
	origin := e.callbackOriginLabel(fromID)

	content := fmt.Sprintf("↩️ Callback from %s:\n\n%s", origin, message)

	cmdData := map[string]interface{}{
		"session_id": parentID,
		"prompt":     content,
		"source":     "callback",
	}
	if fromID != "" {
		cmdData["source_session_id"] = fromID
		cmdData["source_name"] = origin
	}

	ctx := context.Background()

	// If the parent is completed, reactivate it so the callback is processed.
	if hemStatus, _ := e.store.GetSessionHemStatus(parentID); hemStatus == "completed" {
		_ = e.store.SetSessionHemStatus(parentID, "active")
	}
	// Try to deliver immediately; if the parent is busy, queue it (still tagged
	// as a callback so it drains with the callback role).
	_, err = e.sendCommand(ctx, mp, "continue_session", cmdData)
	if err != nil {
		if isSessionNotIdle(err) {
			if _, queueErr := e.sendCommand(ctx, mp, "queue_prompt", cmdData); queueErr != nil {
				return protocol.ErrResponse(fmt.Sprintf("queueing callback: %v", queueErr))
			}
			e.invalidateMPCache(mp.Name)
			return protocol.OKResponse(SessionContinuedResult{
				SessionID: parentID,
				Queued:    true,
			})
		}
		return protocol.ErrResponse(err.Error())
	}
	e.invalidateMPCache(mp.Name)

	return protocol.OKResponse(SessionContinuedResult{
		SessionID: parentID,
		Async:     true,
	})
}

// agentOriginLabel resolves the preferred label for an agent-originated
// conversation turn: its nick when present, otherwise its session name.
func (e *Executor) agentOriginLabel(sessionID string) string {
	if sess, err := e.store.GetSession(sessionID); err == nil && sess != nil && sess.Nick != "" {
		return sess.Nick
	}
	return e.callbackOriginLabel(sessionID)
}

// callbackOriginLabel resolves a session ID to a human-friendly label for a
// callback header: "nick · name" when both are known, else name, else nick,
// else the short session id.
func (e *Executor) callbackOriginLabel(fromID string) string {
	if fromID == "" {
		return "subagent"
	}
	var nick, name string
	if sess, err := e.store.GetSession(fromID); err == nil && sess != nil {
		nick = sess.Nick
	}
	// Fetch the name from the origin's moneypenny (best-effort).
	if mp, err := e.resolveSessionMoneypenny(fromID); err == nil {
		resp, cerr := e.sendCommand(context.Background(), mp, "get_session", map[string]interface{}{"session_id": fromID})
		if cerr == nil {
			var detail struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(resp.Data, &detail) == nil {
				name = detail.Name
			}
		}
	}
	switch {
	case nick != "" && name != "":
		return fmt.Sprintf("%s · %s", nick, name)
	case name != "":
		return name
	case nick != "":
		return nick
	default:
		if len(fromID) > 12 {
			return fromID[:12]
		}
		return fromID
	}
}

// isSessionNotIdle checks if an error is a SESSION_NOT_IDLE error from moneypenny.
func isSessionNotIdle(err error) bool {
	return err != nil && strings.Contains(err.Error(), "SESSION_NOT_IDLE")
}

func (e *Executor) StopSession(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("stop-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{
		"session_id": sessionID,
	}

	ctx := context.Background()
	if _, err := e.sendCommand(ctx, mp, "stop_session", cmdData); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	e.invalidateMPCache(mp.Name)

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Session %s stopped.", sessionID),
	})
}

func (e *Executor) DeleteSession(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("delete-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{
		"session_id": sessionID,
	}

	ctx := context.Background()
	var warnings []string
	if _, err := e.sendCommand(ctx, mp, "delete_session", cmdData); err != nil {
		// Remote delete failed (moneypenny offline or session doesn't exist remotely).
		// Still clean up local tracking.
		warnings = append(warnings, fmt.Sprintf("remote delete failed: %v", err))
	}
	e.invalidateMPCache(mp.Name)

	if err := e.store.DeleteTrackedSession(sessionID); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("removing local session tracking: %v", err))
	}

	msg := fmt.Sprintf("Session %s deleted.", sessionID)
	if len(warnings) > 0 {
		msg += " (warning: " + warnings[0] + ")"
	}
	return protocol.OKResponse(TextResult{
		Message: msg,
	})
}

func (e *Executor) StateSession(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("state-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{
		"session_id": sessionID,
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "get_session", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var sessionData struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(resp.Data, &sessionData); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing session state: %v", err))
	}

	return protocol.OKResponse(SessionStateResult{
		SessionID: sessionID,
		Status:    sessionData.Status,
	})
}

func (e *Executor) LastSession(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("last-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{
		"session_id": sessionID,
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "get_session_conversation", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	type turnInfo struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	var turns []turnInfo
	if len(resp.Data) > 0 && resp.Data[0] == '[' {
		if err := json.Unmarshal(resp.Data, &turns); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("parsing session data: %v", err))
		}
	} else {
		var sessionData struct {
			Conversation []turnInfo `json:"conversation"`
		}
		if err := json.Unmarshal(resp.Data, &sessionData); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("parsing session data: %v", err))
		}
		turns = sessionData.Conversation
	}

	for i := len(turns) - 1; i >= 0; i-- {
		if isAgentResponseRole(turns[i].Role) {
			return protocol.OKResponse(SessionLastResult{
				SessionID: sessionID,
				Response:  turns[i].Content,
			})
		}
	}

	return protocol.OKResponse(SessionLastResult{
		SessionID: sessionID,
		Response:  "(no assistant response found)",
	})
}

func (e *Executor) ShowSession(args []string) *protocol.Response {
	var sessionID string
	var questionnaires bool

	remaining, err := parseFlagsFromArgs("show-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.BoolVar(&questionnaires, "questionnaires", false, "include pending questionnaires")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{
		"session_id": sessionID,
	}
	if questionnaires {
		cmdData["questionnaires"] = true
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "get_session", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(resp.Data, &raw); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing session data: %v", err))
	}

	result := SessionShowResult{
		SessionID:  sessionID,
		Moneypenny: mp.Name,
	}
	detail := struct {
		*envelope.SessionReport
		Questionnaires *[]questionnaire.Card `json:"questionnaires,omitempty"`
	}{SessionReport: &result.SessionReport}
	if err := json.Unmarshal(resp.Data, &detail); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing session report: %v", err))
	}
	result.Questionnaires = detail.Questionnaires
	result.GadgetCapabilities, err = sessionGadgetCapabilities(resp.Data)
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing session capabilities: %v", err))
	}
	result.Memory = result.GadgetCapabilities.Memory
	if v, ok := raw["name"].(string); ok {
		result.Name = v
	}
	if v, ok := raw["agent"].(string); ok {
		result.Agent = v
	}
	if v, ok := raw["system_prompt"].(string); ok {
		sp := v
		sp = stripNickBlock(sp)
		sp = stripTraitsBlock(sp)
		if idx := strings.Index(sp, gadgetsMarker); idx >= 0 {
			sp = sp[:idx]
		}
		if idx := findMemoryMarker(sp); idx >= 0 {
			sp = sp[:idx]
		}
		result.SystemPrompt = sp
	}
	if v, ok := raw["yolo"].(bool); ok {
		result.Yolo = v
	}
	if v, ok := raw["path"].(string); ok {
		result.Path = v
	}
	if v, ok := raw["status"].(string); ok {
		result.Status = v
	}
	if v, ok := raw["model"].(string); ok {
		result.Model = v
	}
	if v, ok := raw["effort"].(string); ok {
		result.Effort = v
	}
	if v, ok := raw["context_tier"].(string); ok {
		result.ContextTier = v
	}
	if v, ok := raw["compaction_mode"].(string); ok {
		result.CompactionMode = v
	}
	if value, present := raw["compaction_threshold_tokens"]; present {
		threshold, err := parseCompactionThresholdTokensResponse(value)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		result.CompactionThresholdTokens = threshold
	} else {
		result.CompactionThresholdTokens = envelope.DefaultCompactionThresholdTokensForContext(result.ContextTier)
	}
	if v, ok := raw["context_tokens"].(float64); ok {
		result.ContextTokens = int(v)
	}
	if v, ok := raw["context_window"].(float64); ok {
		result.ContextWindow = int(v)
	}
	if v, ok := raw["opencode_cost"].(float64); ok {
		result.OpenCodeCost = v
	}
	if v, ok := raw["environment"].(map[string]interface{}); ok {
		result.Environment = make(map[string]string, len(v))
		for name, value := range v {
			if value, ok := value.(string); ok {
				result.Environment[name] = value
			}
		}
	}

	// Look up project name from hem's local store.
	if hemSess, err := e.store.GetSession(sessionID); err == nil && hemSess != nil && hemSess.ProjectID != "" {
		if proj, err := e.store.GetProject(hemSess.ProjectID); err == nil && proj != nil {
			result.Project = proj.Name
		}
	}

	// Look up the traits mapped to this session from hem's local store.
	if ids, err := e.store.GetSessionTraits(sessionID); err == nil {
		result.Traits = ids
	}
	result.Ponsonbies, err = e.store.SessionPonsonbies(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Look up the nickname from hem's local store.
	if hemSess, err := e.store.GetSession(sessionID); err == nil && hemSess != nil {
		result.Nick = hemSess.Nick
	}

	return protocol.OKResponse(result)
}

func parseCompactionThresholdTokensResponse(value interface{}) (int, error) {
	number, ok := value.(float64)
	if !ok || number != number ||
		number < envelope.MinCompactionThresholdTokens ||
		number > envelope.MaxCompactionThresholdTokens ||
		number != float64(int(number)) {
		return 0, fmt.Errorf("invalid compaction threshold tokens in session details")
	}
	threshold := int(number)
	if err := envelope.ValidateCompactionThresholdTokens(threshold); err != nil {
		return 0, fmt.Errorf("invalid compaction threshold tokens in session details: %w", err)
	}
	return threshold, nil
}

func (e *Executor) UpdateSession(args []string) *protocol.Response {
	var sessionID, name, systemPrompt, pathArg, modelStr, effortStr, contextStr string
	var yoloStr, projectNameOrID, traitsStr, compactionStr, nickStr string
	var ponsonbiesStr string
	var compactionThresholdTokens int
	var environment environmentValues
	var capabilityFlags gadgetCapabilityFlags

	// Detect whether --traits was explicitly provided so an empty value can
	// clear all traits (vs. "not specified" which leaves them untouched).
	traitsExplicit := false
	nickExplicit := false
	environmentExplicit := false
	for _, a := range args {
		if a == "--traits" || a == "-traits" || strings.HasPrefix(a, "--traits=") || strings.HasPrefix(a, "-traits=") {
			traitsExplicit = true
		}
		if a == "--nick" || a == "-nick" || strings.HasPrefix(a, "--nick=") || strings.HasPrefix(a, "-nick=") {
			nickExplicit = true
		}
		if a == "--env" || a == "-env" || strings.HasPrefix(a, "--env=") || strings.HasPrefix(a, "-env=") {
			environmentExplicit = true
		}
	}

	remaining, err := parseFlagsFromArgs("update-session", args, func(fs *flag.FlagSet) {
		capabilityFlags.register(fs)
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.StringVar(&name, "name", "", "session name")
		fs.StringVar(&systemPrompt, "system-prompt", "", "system prompt")
		fs.StringVar(&modelStr, "model", "", "model (e.g. sonnet, opus)")
		fs.StringVar(&effortStr, "effort", "", "reasoning effort level (e.g. low, medium, high)")
		fs.StringVar(&contextStr, "context", "", "copilot context tier: default/long_context (or 'none' to clear)")
		fs.StringVar(&yoloStr, "yolo", "", "yolo mode (true/false)")
		fs.StringVar(&pathArg, "path", "", "working directory path")
		fs.StringVar(&projectNameOrID, "project", "", "move to project (name or ID)")
		fs.StringVar(&traitsStr, "traits", "", "comma-separated trait IDs/names (empty clears all)")
		fs.StringVar(&ponsonbiesStr, "ponsonbies", "", "shared stores (empty clears; :read disables publication)")
		fs.StringVar(&compactionStr, "compaction", "", "compaction mode: agent or custom")
		fs.IntVar(&compactionThresholdTokens, "compaction-threshold-tokens", 0, "custom compaction threshold in tokens (10000-900000)")
		fs.StringVar(&nickStr, "nick", "", "short nickname/alias (empty clears)")
		fs.Var(&environment, "env", "replace agent environment with NAME=VALUE entries (repeatable)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	compactionThresholdExplicit := flagSeenIn(args, "compaction-threshold-tokens")
	if compactionThresholdExplicit {
		if err := envelope.ValidateCompactionThresholdTokens(compactionThresholdTokens); err != nil {
			return protocol.ErrResponse(err.Error())
		}
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Build update data with only specified fields.
	cmdData := map[string]interface{}{
		"session_id": sessionID,
	}

	hasUpdate := false
	if len(capabilityFlags) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		detail, err := e.sendCommand(ctx, mp, "get_session", map[string]interface{}{"session_id": sessionID})
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("getting gadget permissions: %v", err))
		}
		current, err := sessionGadgetCapabilities(detail.Data)
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("parsing gadget permissions: %v", err))
		}
		patched := capabilityFlags.apply(&current)
		cmdData["gadget_capabilities"] = patched
		if current.PeerConversations && !patched.PeerConversations {
			// Omit the new default-off field for old daemons, but send an explicit revocation.
			cmdData["gadget_capabilities"] = struct {
				*envelope.GadgetCapabilities
				PeerConversations bool `json:"peer_conversations"`
			}{GadgetCapabilities: patched}
		}
		hasUpdate = true
	}
	if name != "" {
		cmdData["name"] = name
		hasUpdate = true
	}
	if systemPrompt != "" {
		cmdData["system_prompt"] = systemPrompt
		hasUpdate = true
	}
	if modelStr != "" {
		cmdData["model"] = modelStr
		hasUpdate = true
	}
	if effortStr != "" {
		if effortStr == "none" {
			cmdData["effort"] = "" // clear effort
		} else {
			cmdData["effort"] = effortStr
		}
		hasUpdate = true
	}
	if contextStr != "" {
		if contextStr == "none" || contextStr == "default" {
			cmdData["context_tier"] = "" // clear (use default tier)
		} else {
			cmdData["context_tier"] = contextStr
		}
		hasUpdate = true
	}
	if pathArg != "" {
		cmdData["path"] = pathArg
		hasUpdate = true
	}
	if yoloStr != "" {
		cmdData["yolo"] = yoloStr == "true"
		hasUpdate = true
	}
	if compactionStr != "" {
		cmdData["compaction_mode"] = compactionStr
		hasUpdate = true
	}
	if compactionThresholdExplicit {
		cmdData["compaction_threshold_tokens"] = compactionThresholdTokens
		hasUpdate = true
	}
	if environmentExplicit {
		parsed, err := environment.Map()
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		cmdData["environment"] = e.addGadgetEnvironment(parsed)
		hasUpdate = true
	}

	// Lazily fetch the current system prompt for traits and nickname updates.
	var fetchedSP string
	var spFetched bool
	getCurrentSP := func() (string, error) {
		if spFetched {
			return fetchedSP, nil
		}
		// If the caller supplied an explicit --system-prompt in this same
		// update, recompose traits on top of it rather than the stale
		// prompt stored on the moneypenny.
		if systemPrompt != "" {
			fetchedSP = systemPrompt
			spFetched = true
			return fetchedSP, nil
		}
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		sessResp, err := e.sendCommand(ctx2, mp, "get_session", map[string]interface{}{"session_id": sessionID})
		if err != nil {
			return "", err
		}
		var sd struct {
			SystemPrompt string `json:"system_prompt"`
		}
		if err := json.Unmarshal(sessResp.Data, &sd); err != nil {
			return "", err
		}
		fetchedSP = sd.SystemPrompt
		spFetched = true
		return fetchedSP, nil
	}

	// Handle traits change — strip the old traits block and insert the new one,
	// preserving gadgets/memory. The mapping is persisted only after the
	// moneypenny accepts the prompt update (below), so a failed remote update
	// doesn't leave hem reporting traits that aren't actually applied.
	var pendingTraitIDs []string
	traitsChanged := false
	if traitsExplicit {
		cur, err := getCurrentSP()
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("failed to get session for traits update: %v", err))
		}
		traits, err := e.resolveTraits(traitsStr)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		cur = stripTraitsBlock(cur)
		cur = insertTraitsBlock(cur, traitsSystemPrompt(traits))
		fetchedSP = cur
		systemPrompt = cur
		cmdData["system_prompt"] = systemPrompt
		hasUpdate = true

		for _, t := range traits {
			pendingTraitIDs = append(pendingTraitIDs, t.ID)
		}
		traitsChanged = true
	}

	// Handle nickname change — strip the old nick block and prepend the new one
	// at the very top. The mapping is persisted only after the moneypenny accepts
	// the prompt update (below).
	nickChanged := false
	pendingNick := ""
	if nickExplicit {
		newNick := strings.TrimSpace(nickStr)
		if newNick != "" {
			if existing, nerr := e.store.GetSessionByNick(newNick); nerr != nil {
				return protocol.ErrResponse(nerr.Error())
			} else if existing != nil && existing.SessionID != sessionID {
				return protocol.ErrResponse(fmt.Sprintf("nick %q is already used by another session", newNick))
			}
		}
		cur, err := getCurrentSP()
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("failed to get session for nick update: %v", err))
		}
		cur = applyNickBlock(cur, newNick)
		fetchedSP = cur
		systemPrompt = cur
		cmdData["system_prompt"] = systemPrompt
		hasUpdate = true
		nickChanged = true
		pendingNick = newNick
	}

	// Handle project assignment (local to hem, not sent to moneypenny).
	if projectNameOrID != "" {
		proj, err := e.store.GetProject(projectNameOrID)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if proj == nil {
			return protocol.ErrResponse(fmt.Sprintf("project %q not found", projectNameOrID))
		}
		if err := e.store.SetSessionProject(sessionID, proj.ID); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		hasUpdate = true
	}

	if flagSeenIn(args, "ponsonbies") {
		cmdData["ponsonby_selection"] = ponsonbiesStr
		hasUpdate = true
	}
	if !hasUpdate {
		return protocol.ErrResponse("no fields to update (use --name, --system-prompt, --yolo, --path, --project, --traits, --ponsonbies, --nick)")
	}

	// Only send to moneypenny if there are moneypenny-level fields to update.
	if len(cmdData) > 1 {
		ctx := context.Background()
		if _, present := cmdData["environment"]; !present {
			detail, err := e.sendCommand(ctx, mp, "get_session", map[string]interface{}{"session_id": sessionID})
			if err != nil {
				return protocol.ErrResponse(fmt.Sprintf("refreshing gadget route: %v", err))
			}
			var current struct {
				Environment map[string]string `json:"environment"`
			}
			if err := json.Unmarshal(detail.Data, &current); err != nil {
				return protocol.ErrResponse(fmt.Sprintf("parsing gadget route environment: %v", err))
			}
			cmdData["environment"] = e.addGadgetEnvironment(current.Environment)
		}
		if _, err := e.sendCommand(ctx, mp, "update_session", cmdData); err != nil {
			return protocol.ErrResponse(err.Error())
		}
	}

	// Persist the trait mapping only after the moneypenny prompt update landed.
	if traitsChanged {
		if err := e.store.SetSessionTraits(sessionID, pendingTraitIDs); err != nil {
			return protocol.ErrResponse(err.Error())
		}
	}
	// Persist the nickname only after the moneypenny prompt update landed.
	if nickChanged {
		if err := e.store.SetSessionNick(sessionID, pendingNick); err != nil {
			return protocol.ErrResponse(err.Error())
		}
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Session %s updated.", sessionID),
	})
}

// ---------------------------------------------------------------------------
// Memory commands
// ---------------------------------------------------------------------------

// memoryNodePayload mirrors envelope.MemoryNodePayload for decoding moneypenny
// responses on the hem side.
type memoryNodePayload struct {
	Path        string `json:"path"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Body        string `json:"body,omitempty"`
}

// ShowMemory: show memory SESSION_ID [PATH]
// With no PATH, prints the body-less outline of the whole tree. With a PATH,
// prints that node's title/description/body plus its immediate children.
func (e *Executor) ShowMemory(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("show-memory", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required: show memory SESSION_ID [PATH]")
		}
		sessionID = remaining[0]
		remaining = remaining[1:]
	}
	path := ""
	if len(remaining) > 0 {
		path = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{"session_id": sessionID}
	if path != "" {
		cmdData["path"] = path
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "show_memory", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var out struct {
		Path     string              `json:"path"`
		Outline  string              `json:"outline"`
		Nodes    []memoryNodePayload `json:"nodes"`
		Node     *memoryNodePayload  `json:"node"`
		Children []memoryNodePayload `json:"children"`
	}
	if err := json.Unmarshal(resp.Data, &out); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing memory response: %v", err))
	}

	// Outline view (no path requested). The overview response now also carries
	// the root README as out.Node, so show its body beneath the outline.
	if strings.TrimSpace(path) == "" {
		result := MemoryResult{Kind: "outline", Outline: out.Outline}
		for _, n := range out.Nodes {
			result.Nodes = append(result.Nodes, MemoryNodeView{
				Path: n.Path, Title: n.Title, Description: n.Description,
			})
		}
		var b strings.Builder
		if strings.TrimSpace(out.Outline) == "" {
			b.WriteString("(memory is empty)")
		} else {
			b.WriteString("Memory outline:\n" + out.Outline)
		}
		if out.Node != nil && strings.TrimSpace(out.Node.Body) != "" {
			b.WriteString("\n\nRoot memory note:\n" + out.Node.Body)
			result.Node = &MemoryNodeView{Path: "", Body: out.Node.Body, Description: out.Node.Description}
		}
		result.Message = strings.TrimRight(b.String(), "\n")
		return protocol.OKResponse(result)
	}

	// Single-node view.
	var b strings.Builder
	fmt.Fprintf(&b, "path: %s\n", out.Node.Path)
	if out.Node.Title != "" {
		fmt.Fprintf(&b, "title: %s\n", out.Node.Title)
	}
	if out.Node.Description != "" {
		fmt.Fprintf(&b, "description: %s\n", out.Node.Description)
	}
	b.WriteString("\n")
	if out.Node.Body != "" {
		b.WriteString(out.Node.Body)
		b.WriteString("\n")
	} else {
		b.WriteString("(no body)\n")
	}
	if len(out.Children) > 0 {
		b.WriteString("\nChildren:\n")
		for _, c := range out.Children {
			if c.Description != "" {
				fmt.Fprintf(&b, "  %s — %s\n", c.Path, c.Description)
			} else if c.Title != "" {
				fmt.Fprintf(&b, "  %s — %s\n", c.Path, c.Title)
			} else {
				fmt.Fprintf(&b, "  %s\n", c.Path)
			}
		}
	}
	result := MemoryResult{
		Message: strings.TrimRight(b.String(), "\n"),
		Kind:    "node",
		Path:    out.Node.Path,
		Node: &MemoryNodeView{
			Path:        out.Node.Path,
			Title:       out.Node.Title,
			Description: out.Node.Description,
			Body:        out.Node.Body,
		},
	}
	for _, c := range out.Children {
		result.Children = append(result.Children, MemoryNodeView{
			Path: c.Path, Title: c.Title, Description: c.Description,
		})
	}
	return protocol.OKResponse(result)
}

// ListMemory: list memory SESSION_ID [PATH]
// Lists the immediate children of PATH (or the roots when PATH is omitted).
func (e *Executor) ListMemory(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("list-memory", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required: list memory SESSION_ID [PATH]")
		}
		sessionID = remaining[0]
		remaining = remaining[1:]
	}
	path := ""
	if len(remaining) > 0 {
		path = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{"session_id": sessionID}
	if path != "" {
		cmdData["path"] = path
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "list_memory", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var out struct {
		Children []memoryNodePayload `json:"children"`
	}
	if err := json.Unmarshal(resp.Data, &out); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing memory response: %v", err))
	}
	if len(out.Children) == 0 {
		return protocol.OKResponse(MemoryResult{Message: "(no child nodes)", Kind: "list", Path: path})
	}
	var b strings.Builder
	result := MemoryResult{Kind: "list", Path: path}
	for _, c := range out.Children {
		if c.Description != "" {
			fmt.Fprintf(&b, "%s — %s\n", c.Path, c.Description)
		} else if c.Title != "" {
			fmt.Fprintf(&b, "%s — %s\n", c.Path, c.Title)
		} else {
			fmt.Fprintf(&b, "%s\n", c.Path)
		}
		result.Children = append(result.Children, MemoryNodeView{
			Path: c.Path, Title: c.Title, Description: c.Description,
		})
	}
	result.Message = strings.TrimRight(b.String(), "\n")
	return protocol.OKResponse(result)
}

// SearchMemory: search memory SESSION_ID QUERY
func (e *Executor) SearchMemory(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("search-memory", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required: search memory SESSION_ID QUERY")
		}
		sessionID = remaining[0]
		remaining = remaining[1:]
	}
	if len(remaining) == 0 {
		return protocol.ErrResponse("query is required: search memory SESSION_ID QUERY")
	}
	query := strings.Join(remaining, " ")

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{"session_id": sessionID, "query": query}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "search_memory", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var out struct {
		Results []memoryNodePayload `json:"results"`
	}
	if err := json.Unmarshal(resp.Data, &out); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing memory response: %v", err))
	}
	if len(out.Results) == 0 {
		return protocol.OKResponse(MemoryResult{
			Message: fmt.Sprintf("No memory nodes match %q.", query), Kind: "search",
		})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Matches for %q:\n", query)
	result := MemoryResult{Kind: "search"}
	for _, r := range out.Results {
		fmt.Fprintf(&b, "\n%s", r.Path)
		if r.Title != "" {
			fmt.Fprintf(&b, " (%s)", r.Title)
		}
		b.WriteString("\n")
		if r.Description != "" {
			fmt.Fprintf(&b, "  %s\n", r.Description)
		}
		if r.Body != "" {
			fmt.Fprintf(&b, "  %s\n", memorySnippet(r.Body))
		}
		result.Results = append(result.Results, MemoryNodeView{
			Path: r.Path, Title: r.Title, Description: r.Description, Body: r.Body,
		})
	}
	result.Message = strings.TrimRight(b.String(), "\n")
	return protocol.OKResponse(result)
}

// memorySnippet returns a one-line preview of a node body for search output.
func memorySnippet(body string) string {
	s := strings.ReplaceAll(strings.TrimSpace(body), "\n", " ")
	const max = 160
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}

// UpdateMemory: update memory SESSION_ID PATH [--title T] [--description D] BODY...
// Creates or replaces the single node at PATH. Missing ancestors are
// auto-created. Over-cap bodies are rejected by moneypenny.
//
// Args are parsed manually (not via the generic flag helper) so that a BODY
// beginning with "-" — e.g. a markdown bullet list — is not mistaken for a
// flag. Only the exact tokens --session-id/--title/--description are treated as
// flags, and only before the positional BODY begins.
func (e *Executor) UpdateMemory(args []string) *protocol.Response {
	var sessionID, title, description, path string
	sessionSet := false
	pathSet := false
	var bodyParts []string
	bodyStarted := false

	for i := 0; i < len(args); i++ {
		a := args[i]
		if bodyStarted {
			bodyParts = append(bodyParts, a)
			continue
		}
		// Recognize only the exact known flags (and their =value forms). This
		// avoids mistaking a BODY that begins with "-" (e.g. a markdown bullet
		// list) for a flag.
		switch a {
		case "--session-id", "--title", "--description":
			if i+1 >= len(args) {
				return protocol.ErrResponse(fmt.Sprintf("flag %s requires a value", a))
			}
			i++
			switch a {
			case "--session-id":
				sessionID, sessionSet = args[i], true
			case "--title":
				title = args[i]
			case "--description":
				description = args[i]
			}
			continue
		}
		if strings.HasPrefix(a, "--session-id=") {
			sessionID, sessionSet = strings.TrimPrefix(a, "--session-id="), true
			continue
		}
		if strings.HasPrefix(a, "--title=") {
			title = strings.TrimPrefix(a, "--title=")
			continue
		}
		if strings.HasPrefix(a, "--description=") {
			description = strings.TrimPrefix(a, "--description=")
			continue
		}
		// Positional: session, then path, then BODY (verbatim from here on).
		if !sessionSet {
			sessionID, sessionSet = a, true
		} else if !pathSet {
			path, pathSet = a, true
		} else {
			bodyStarted = true
			bodyParts = append(bodyParts, a)
		}
	}

	if !sessionSet {
		return protocol.ErrResponse("session_id is required: update memory SESSION_ID PATH BODY")
	}
	if !pathSet {
		return protocol.ErrResponse("path is required: update memory SESSION_ID PATH BODY")
	}
	body := strings.Join(bodyParts, " ")

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{
		"session_id":  sessionID,
		"path":        path,
		"title":       title,
		"description": description,
		"body":        body,
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "update_memory", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var out struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(resp.Data, &out)
	savedPath := out.Path
	if savedPath == "" {
		savedPath = path
	}
	return protocol.OKResponse(MemoryResult{
		Message: fmt.Sprintf("Saved memory node %s.", savedPath),
		Kind:    "write",
		Path:    savedPath,
	})
}

// DeleteMemory: delete memory SESSION_ID PATH [--recursive]
func (e *Executor) DeleteMemory(args []string) *protocol.Response {
	var sessionID string
	var recursive bool

	remaining, err := parseFlagsFromArgs("delete-memory", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.BoolVar(&recursive, "recursive", false, "also delete all descendant nodes")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required: delete memory SESSION_ID PATH")
		}
		sessionID = remaining[0]
		remaining = remaining[1:]
	}
	if len(remaining) == 0 {
		return protocol.ErrResponse("path is required: delete memory SESSION_ID PATH")
	}
	path := remaining[0]

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{
		"session_id": sessionID,
		"path":       path,
		"recursive":  recursive,
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "delete_memory", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var out struct {
		Path    string `json:"path"`
		Deleted int    `json:"deleted"`
	}
	_ = json.Unmarshal(resp.Data, &out)
	savedPath := out.Path
	if savedPath == "" {
		savedPath = path
	}
	return protocol.OKResponse(MemoryResult{
		Message: fmt.Sprintf("Deleted %d memory node(s) at %s.", out.Deleted, savedPath),
		Kind:    "write",
		Path:    savedPath,
		Deleted: out.Deleted,
	})
}

func (e *Executor) HistorySession(args []string) *protocol.Response {
	var sessionID string
	var numTurns int
	var count int
	var from int
	var cursor string

	remaining, err := parseFlagsFromArgs("history-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.IntVar(&numTurns, "n", 0, "number of turns to show (0 = all)")
		fs.IntVar(&count, "count", 0, "page size (0 = all)")
		fs.IntVar(&from, "from", 0, "offset from end")
		fs.StringVar(&cursor, "cursor", "", "opaque pagination cursor")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{
		"session_id": sessionID,
	}

	// If count is specified, use pagination; otherwise fetch all.
	if count > 0 {
		cmdData["count"] = count
		cmdData["from"] = from
	} else {
		cmdData["all"] = true
	}
	if cursor != "" {
		cmdData["cursor"] = cursor
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "get_session_conversation", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var sessionData struct {
		envelope.SessionReport
		Conversation []ConversationTurn `json:"conversation"`
		Total        int                `json:"total"`
		Revision     int64              `json:"revision"`
		Generation   int64              `json:"generation"`
		NextCursor   string             `json:"next_cursor"`
		HasMore      bool               `json:"has_more"`
	}
	// Handle both new format (object with conversation+total) and old format (bare array).
	if len(resp.Data) > 0 && resp.Data[0] == '[' {
		var conv []ConversationTurn
		if err := json.Unmarshal(resp.Data, &conv); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("parsing conversation: %v", err))
		}
		sessionData.Conversation = conv
		sessionData.Total = len(conv)
	} else if err := json.Unmarshal(resp.Data, &sessionData); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing conversation: %v", err))
	}
	_ = e.store.ObserveVisible(sessionID, sessionData.Revision, sessionData.Generation)

	conv := sessionData.Conversation
	if conv == nil {
		conv = []ConversationTurn{}
	}
	if numTurns > 0 && numTurns < len(conv) {
		conv = conv[len(conv)-numTurns:]
	}

	return protocol.OKResponse(HistoryResult{
		SessionReport: sessionData.SessionReport,
		SessionID:     sessionID,
		Conversation:  conv,
		Total:         sessionData.Total,
		Revision:      sessionData.Revision,
		Generation:    sessionData.Generation,
		NextCursor:    sessionData.NextCursor,
		HasMore:       sessionData.HasMore,
	})
}

func (e *Executor) AcknowledgeSession(args []string) *protocol.Response {
	var sessionID string
	var revision, generation int64
	remaining, err := parseFlagsFromArgs("ack-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.Int64Var(&revision, "revision", 0, "authoritative rendered revision")
		fs.Int64Var(&generation, "generation", 0, "authoritative rendered generation")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if sessionID == "" && len(remaining) > 0 {
		sessionID = remaining[0]
	}
	if sessionID == "" || revision < 0 || generation < 0 {
		return protocol.ErrResponse("session_id, revision, and generation are required")
	}
	changed, err := e.store.AcknowledgeVisible(sessionID, revision, generation)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(map[string]interface{}{"session_id": sessionID, "acknowledged": changed, "revision": revision, "generation": generation})
}

func (e *Executor) ReconcileSession(args []string) *protocol.Response {
	var sessionID string
	var revision, generation int64
	var cursor string
	remaining, err := parseFlagsFromArgs("reconcile-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.Int64Var(&revision, "revision", 0, "last authoritative revision")
		fs.Int64Var(&generation, "generation", 0, "last authoritative generation")
		fs.StringVar(&cursor, "cursor", "", "opaque pagination cursor")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}
	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	resp, err := e.sendCommand(context.Background(), mp, "reconcile_session", map[string]interface{}{
		"session_id": sessionID, "revision": revision, "generation": generation, "cursor": cursor,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	var result interface{}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing reconcile response: %v", err))
	}
	return protocol.OKResponse(result)
}

func (e *Executor) ListSessions(args []string) *protocol.Response {
	var mpName, statusFilter string
	var showAll bool

	_, err := parseFlagsFromArgs("list-sessions", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mpName, "m", "", "moneypenny name filter")
		fs.StringVar(&mpName, "moneypenny", "", "moneypenny name filter")
		fs.BoolVar(&showAll, "all", false, "show all sessions including completed")
		fs.StringVar(&statusFilter, "status", "", "filter by hem_status (active, completed)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var mps []*store.Moneypenny
	if mpName != "" {
		mp, err := e.store.GetMoneypenny(mpName)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if mp == nil {
			return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
		}
		mps = []*store.Moneypenny{mp}
	} else {
		allMPs, err := e.store.ListMoneypennies()
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		// Filter out disabled moneypennies.
		for _, mp := range allMPs {
			if mp.Enabled {
				mps = append(mps, mp)
			}
		}
	}

	// Build a set of tracked sessions with their hem_status for filtering.
	trackedSessions, _ := e.store.ListTrackedSessions("")
	hemStatusMap := make(map[string]string)
	hemCreatedAt := make(map[string]time.Time)
	nickMap := make(map[string]string)
	subSessionSet := make(map[string]bool) // hide sub-sessions from main listing
	subsByParent := make(map[string][]*store.Session)
	for _, ts := range trackedSessions {
		hemStatusMap[ts.SessionID] = ts.HemStatus
		hemCreatedAt[ts.SessionID] = ts.CreatedAt
		nickMap[ts.SessionID] = ts.Nick
		if ts.ParentSessionID != "" {
			subSessionSet[ts.SessionID] = true
			subsByParent[ts.ParentSessionID] = append(subsByParent[ts.ParentSessionID], ts)
		}
	}

	result := TableResult{
		Headers: []string{"SessionID", "Name", "Status", "Moneypenny", "Created", "Last Active", "Nick"},
	}

	// Use cached moneypenny data for instant response; refresh in background.
	mpNames := make([]string, 0, len(mps))
	for _, mp := range mps {
		mpNames = append(mpNames, mp.Name)
	}

	mpData := e.getMPData()

	// First-ever call: no cache yet — do a synchronous fetch.
	hasData := false
	for _, name := range mpNames {
		if _, ok := mpData[name]; ok {
			hasData = true
			break
		}
	}
	if !hasData && len(mpNames) > 0 {
		// First call with no cache: do a quick synchronous fetch (3s timeout).
		e.refreshMPSessionsQuick(mpNames)
		mpData = e.getMPData()
	} else {
		e.ensureMPRefresh(mpNames)
	}

	// Collect all MP session data for sub-status lookups.
	type sessionInfo struct {
		SessionID  string
		Name       string
		Status     string
		MPName     string
		Created    string
		LastActive string
	}
	mpSessionStatus := make(map[string]string) // sessionID → status from moneypenny

	var allSessions []sessionInfo
	var warnings []string
	for _, mp := range mps {
		sessions, ok := mpData[mp.Name]
		if !ok {
			warnings = append(warnings, fmt.Sprintf("moneypenny %q: no cached data", mp.Name))
			continue
		}
		for _, s := range sessions {
			mpSessionStatus[s.SessionID] = s.Status
			// Hide sub-sessions from main listing, unless showing all and the sub is completed.
			if subSessionSet[s.SessionID] {
				if !showAll || hemStatusMap[s.SessionID] != "completed" {
					continue
				}
			}

			hemStatus := hemStatusMap[s.SessionID]
			if hemStatus == "" {
				hemStatus = "active"
			}

			// Apply hem_status filtering.
			if statusFilter != "" {
				if hemStatus != statusFilter {
					continue
				}
			} else if !showAll {
				// By default, hide completed sessions.
				if hemStatus == "completed" {
					continue
				}
			}

			created := timestampForClient(s.CreatedAt)
			lastActive := timestampForClient(s.LastAccessed)
			// Fallback to hem's tracked creation time if moneypenny didn't send timestamps.
			if created == "" {
				if t, ok := hemCreatedAt[s.SessionID]; ok && !t.IsZero() {
					created = t.UTC().Format("2006-01-02T15:04:05Z")
				}
			}
			allSessions = append(allSessions, sessionInfo{
				SessionID:  s.SessionID,
				Name:       s.Name,
				Status:     s.Status,
				MPName:     mp.Name,
				Created:    created,
				LastActive: lastActive,
			})
		}
	}

	for _, s := range allSessions {
		status := s.Status
		if subs := subsByParent[s.SessionID]; len(subs) > 0 {
			subTotal := len(subs)
			subReady := 0
			subWorking := 0
			for _, sub := range subs {
				st := mpSessionStatus[sub.SessionID]
				switch st {
				case "idle":
					if sub.HemStatus != "completed" && !sub.Reviewed {
						subReady++
					}
				case "working":
					subWorking++
				}
			}
			if subReady > 0 {
				status += fmt.Sprintf(" [%d subs, %d ready]", subTotal, subReady)
			} else if subWorking > 0 {
				status += fmt.Sprintf(" [%d subs, %d working]", subTotal, subWorking)
			} else {
				status += fmt.Sprintf(" [%d subs]", subTotal)
			}
		}
		result.Rows = append(result.Rows, []string{s.SessionID, s.Name, status, s.MPName, s.Created, s.LastActive, nickMap[s.SessionID]})
	}

	if len(warnings) > 0 {
		result.Warnings = warnings
	}

	return protocol.OKResponse(result)
}

// ---------------------------------------------------------------------------
// Project commands
// ---------------------------------------------------------------------------

func (e *Executor) CreateProject(args []string) *protocol.Response {
	var name, mpName, pathArg, agentName, systemPrompt, category string

	_, err := parseFlagsFromArgs("create-project", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "name", "", "project name")
		fs.StringVar(&category, "category", "", "project category")
		fs.StringVar(&mpName, "m", "", "default moneypenny")
		fs.StringVar(&mpName, "moneypenny", "", "default moneypenny")
		fs.StringVar(&pathArg, "path", "", "working directory path")
		fs.StringVar(&agentName, "agent", "", "default agent")
		fs.StringVar(&systemPrompt, "system-prompt", "", "default system prompt")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if name == "" {
		return protocol.ErrResponse("--name is required")
	}

	paths := "[]"
	if pathArg != "" {
		pathsJSON, _ := json.Marshal([]string{pathArg})
		paths = string(pathsJSON)
	}

	now := time.Now()
	p := &store.Project{
		ID:                  generateSessionID(),
		Name:                name,
		Status:              "active",
		Category:            strings.TrimSpace(category),
		Moneypenny:          mpName,
		Paths:               paths,
		DefaultAgent:        agentName,
		DefaultSystemPrompt: systemPrompt,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	if err := e.store.CreateProject(p); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("creating project: %v", err))
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Created project %q (id: %s).", name, p.ID),
	})
}

func (e *Executor) ListProjects(args []string) *protocol.Response {
	var statusFilter string

	_, err := parseFlagsFromArgs("list-projects", args, func(fs *flag.FlagSet) {
		fs.StringVar(&statusFilter, "status", "", "filter by status")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	projects, err := e.store.ListProjects(statusFilter)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	result := TableResult{
		Headers: []string{"ID", "Name", "Status", "Moneypenny", "Agent", "Paths", "Category", "Active", "Completed", "Display Status"},
	}
	for _, p := range projects {
		displayStatus := p.Status
		if (p.Status == "active" || p.Status == "paused") && p.ActiveSessions == 0 {
			displayStatus = "stale"
		}
		result.Rows = append(result.Rows, []string{
			p.ID, p.Name, p.Status, p.Moneypenny, p.DefaultAgent, p.Paths, p.Category,
			strconv.Itoa(p.ActiveSessions), strconv.Itoa(p.CompletedSessions), displayStatus,
		})
	}

	settings, err := e.store.CategoryDefaults()
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	defaults, overrides := make(map[string]bool), make(map[string]bool)
	for name, setting := range settings {
		defaults[name], overrides[name] = setting.Display, setting.OverrideFilter
	}
	categories, err := e.store.CategoryOrder()
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(struct {
		TableResult
		CategoryDefaults        map[string]bool `json:"category_defaults"`
		CategoryFilterOverrides map[string]bool `json:"category_filter_overrides"`
		CategoryOrder           []string        `json:"category_order"`
	}{result, defaults, overrides, categories})
}

// ReorderProjects saves project IDs or category names in the supplied order.
func (e *Executor) ReorderProjects(noun string, args []string) *protocol.Response {
	var value string
	remaining, err := parseFlagsFromArgs("reorder-"+noun, args, func(fs *flag.FlagSet) {
		fs.StringVar(&value, "order", "", "complete JSON array of project IDs or category names")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	var entries []*string
	if len(remaining) != 0 || json.Unmarshal([]byte(value), &entries) != nil || entries == nil {
		return protocol.ErrResponse("use reorder " + noun + " --order='[\"first\",\"second\",...]'")
	}
	order := make([]string, len(entries))
	for i, entry := range entries {
		if entry == nil {
			return protocol.ErrResponse("order entries must be strings")
		}
		order[i] = *entry
	}
	if noun == "category" {
		err = e.store.ReorderCategories(order)
	} else {
		err = e.store.ReorderProjects(order)
	}
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(TextResult{Message: "Order saved."})
}

// UpdateCategory updates shared session-list category settings.
func (e *Executor) UpdateCategory(args []string) *protocol.Response {
	var name *string
	var display, overrideFilter *bool
	remaining, err := parseFlagsFromArgs("update-category", args, func(fs *flag.FlagSet) {
		fs.Func("name", "category name (empty is Uncategorized)", func(value string) error {
			category := strings.TrimSpace(value)
			name = &category
			return nil
		})
		fs.Func("display", "display by default (true/false)", func(value string) error {
			if value != "true" && value != "false" {
				return fmt.Errorf("--display must be true or false")
			}
			enabled := value == "true"
			display = &enabled
			return nil
		})
		fs.Func("override-filter", "show attention requests despite the project filter (true/false)", func(value string) error {
			if value != "true" && value != "false" {
				return fmt.Errorf("--override-filter must be true or false")
			}
			enabled := value == "true"
			overrideFilter = &enabled
			return nil
		})
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if len(remaining) != 0 || (display == nil && overrideFilter == nil) || name == nil {
		return protocol.ErrResponse("use update category --name NAME [--display=true|false] [--override-filter=true|false]")
	}
	if err := e.store.SetCategoryDefault(*name, display, overrideFilter); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(TextResult{Message: "Category defaults updated."})
}

func (e *Executor) ShowProject(args []string) *protocol.Response {
	var name string

	remaining, err := parseFlagsFromArgs("show-project", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "name", "", "project name")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if name == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("project name or ID is required")
		}
		name = remaining[0]
	}

	p, err := e.store.GetProject(name)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if p == nil {
		return protocol.ErrResponse(fmt.Sprintf("project %q not found", name))
	}

	return protocol.OKResponse(ProjectResult{
		ID:                  p.ID,
		Name:                p.Name,
		Status:              p.Status,
		Category:            p.Category,
		Moneypenny:          p.Moneypenny,
		Paths:               p.Paths,
		DefaultAgent:        p.DefaultAgent,
		DefaultSystemPrompt: p.DefaultSystemPrompt,
	})
}

func (e *Executor) UpdateProject(args []string) *protocol.Response {
	var nameFlag, statusFlag, mpName, pathArg, agentName, systemPrompt string
	var pCategory *string

	remaining, err := parseFlagsFromArgs("update-project", args, func(fs *flag.FlagSet) {
		fs.StringVar(&nameFlag, "name", "", "new project name")
		fs.StringVar(&statusFlag, "status", "", "new status (active, paused, done)")
		fs.Func("category", "project category (empty clears it)", func(value string) error {
			category := strings.TrimSpace(value)
			pCategory = &category
			return nil
		})
		fs.StringVar(&mpName, "m", "", "default moneypenny")
		fs.StringVar(&mpName, "moneypenny", "", "default moneypenny")
		fs.StringVar(&pathArg, "path", "", "working directory path")
		fs.StringVar(&agentName, "agent", "", "default agent")
		fs.StringVar(&systemPrompt, "system-prompt", "", "default system prompt")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if len(remaining) == 0 {
		return protocol.ErrResponse("project name or ID is required as positional argument")
	}
	nameOrID := remaining[0]

	p, err := e.store.GetProject(nameOrID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if p == nil {
		return protocol.ErrResponse(fmt.Sprintf("project %q not found", nameOrID))
	}

	// Validate status if provided.
	if statusFlag != "" {
		switch statusFlag {
		case "active", "paused", "done":
			// valid
		default:
			return protocol.ErrResponse(fmt.Sprintf("invalid status %q: must be one of active, paused, done", statusFlag))
		}
	}

	var pName, pStatus, pMoneypenny, pPaths, pAgent, pSystemPrompt *string
	if nameFlag != "" {
		pName = &nameFlag
	}
	if statusFlag != "" {
		pStatus = &statusFlag
	}
	if mpName != "" {
		pMoneypenny = &mpName
	}
	if pathArg != "" {
		pathsJSON, _ := json.Marshal([]string{pathArg})
		pathsStr := string(pathsJSON)
		pPaths = &pathsStr
	}
	if flagSeenIn(args, "agent") {
		pAgent = &agentName
	}
	if systemPrompt != "" {
		pSystemPrompt = &systemPrompt
	}

	if pName == nil && pStatus == nil && pMoneypenny == nil && pPaths == nil && pAgent == nil && pSystemPrompt == nil && pCategory == nil {
		return protocol.ErrResponse("no fields to update")
	}

	if err := e.store.UpdateProject(p.ID, pName, pStatus, pMoneypenny, pPaths, pAgent, pSystemPrompt, pCategory); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Project %q updated.", nameOrID),
	})
}

func (e *Executor) DeleteProject(args []string) *protocol.Response {
	nameOrID := ""
	if len(args) > 0 {
		nameOrID = args[0]
	}
	if nameOrID == "" {
		return protocol.ErrResponse("project name or ID is required")
	}

	p, err := e.store.GetProject(nameOrID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if p == nil {
		return protocol.ErrResponse(fmt.Sprintf("project %q not found", nameOrID))
	}

	if err := e.store.DeleteProject(p.ID); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Deleted project %q.", p.Name),
	})
}

// ---------------------------------------------------------------------------
// Trait commands
// ---------------------------------------------------------------------------

func (e *Executor) CreateTrait(args []string) *protocol.Response {
	var name, prompt string
	var enabledByDefault bool

	remaining, err := parseFlagsFromArgs("create-trait", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "name", "", "trait name")
		fs.StringVar(&prompt, "prompt", "", "trait system-prompt text")
		fs.BoolVar(&enabledByDefault, "default", false, "enable this trait by default for new agents")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if name == "" {
		return protocol.ErrResponse("--name is required")
	}
	// Allow the prompt to be provided as trailing positional args too.
	if prompt == "" {
		prompt = strings.TrimSpace(strings.Join(remaining, " "))
	}

	now := time.Now()
	t := &store.Trait{
		ID:               generateSessionID(),
		Name:             name,
		Prompt:           prompt,
		EnabledByDefault: enabledByDefault,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := e.store.CreateTrait(t); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("creating trait: %v", err))
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Created trait %q (id: %s).", name, t.ID),
	})
}

func (e *Executor) ListTraits(args []string) *protocol.Response {
	traits, err := e.store.ListTraits()
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	result := TableResult{
		Headers: []string{"ID", "Name", "Prompt", "Default"},
	}
	for _, t := range traits {
		preview := strings.ReplaceAll(t.Prompt, "\n", " ")
		if len(preview) > 60 {
			preview = preview[:60] + "…"
		}
		def := "no"
		if t.EnabledByDefault {
			def = "yes"
		}
		result.Rows = append(result.Rows, []string{t.ID, t.Name, preview, def})
	}
	return protocol.OKResponse(result)
}

func (e *Executor) ShowTrait(args []string) *protocol.Response {
	var name string
	remaining, err := parseFlagsFromArgs("show-trait", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "name", "", "trait name or ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if name == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("trait name or ID is required")
		}
		name = remaining[0]
	}

	t, err := e.store.GetTrait(name)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if t == nil {
		return protocol.ErrResponse(fmt.Sprintf("trait %q not found", name))
	}

	return protocol.OKResponse(TraitResult{
		ID:               t.ID,
		Name:             t.Name,
		Prompt:           t.Prompt,
		EnabledByDefault: t.EnabledByDefault,
	})
}

func (e *Executor) UpdateTrait(args []string) *protocol.Response {
	var nameFlag, promptFlag string
	var defaultFlag bool

	// Detect explicit --prompt so an empty value can clear the prompt text,
	// and explicit --default so it can be toggled off.
	promptExplicit := false
	defaultExplicit := false
	for _, a := range args {
		if a == "--prompt" || a == "-prompt" || strings.HasPrefix(a, "--prompt=") || strings.HasPrefix(a, "-prompt=") {
			promptExplicit = true
		}
		if a == "--default" || a == "-default" || strings.HasPrefix(a, "--default=") || strings.HasPrefix(a, "-default=") {
			defaultExplicit = true
		}
	}

	remaining, err := parseFlagsFromArgs("update-trait", args, func(fs *flag.FlagSet) {
		fs.StringVar(&nameFlag, "name", "", "new trait name")
		fs.StringVar(&promptFlag, "prompt", "", "new trait system-prompt text")
		fs.BoolVar(&defaultFlag, "default", false, "enable this trait by default for new agents")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if len(remaining) == 0 {
		return protocol.ErrResponse("trait name or ID is required as positional argument")
	}
	nameOrID := remaining[0]

	t, err := e.store.GetTrait(nameOrID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if t == nil {
		return protocol.ErrResponse(fmt.Sprintf("trait %q not found", nameOrID))
	}

	var pName, pPrompt *string
	var pDefault *bool
	if nameFlag != "" {
		pName = &nameFlag
	}
	if promptExplicit {
		pPrompt = &promptFlag
	}
	if defaultExplicit {
		pDefault = &defaultFlag
	}
	if pName == nil && pPrompt == nil && pDefault == nil {
		return protocol.ErrResponse("no fields to update (use --name, --prompt, --default)")
	}

	if err := e.store.UpdateTrait(t.ID, pName, pPrompt, pDefault); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Trait %q updated.", nameOrID),
	})
}

func (e *Executor) DeleteTrait(args []string) *protocol.Response {
	nameOrID := ""
	if len(args) > 0 {
		nameOrID = args[0]
	}
	if nameOrID == "" {
		return protocol.ErrResponse("trait name or ID is required")
	}

	t, err := e.store.GetTrait(nameOrID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if t == nil {
		return protocol.ErrResponse(fmt.Sprintf("trait %q not found", nameOrID))
	}

	if err := e.store.DeleteTrait(t.ID); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Deleted trait %q.", t.Name),
	})
}

func (e *Executor) CompleteSession(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("complete-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	current, err := e.store.GetSessionHemStatus(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	newStatus := "completed"
	if current == "completed" {
		newStatus = "active"
	}

	if err := e.store.SetSessionHemStatus(sessionID, newStatus); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Session %s marked as %s.", sessionID, newStatus),
	})
}

// MarkSession marks a session as "ready" (unread) by clearing its reviewed
// flag, or as read with --read. An idle session with reviewed=false surfaces
// in the Ready group, exactly like a fresh agent response. Pure hem-store
// state — no moneypenny/protocol interaction.
func (e *Executor) MarkSession(args []string) *protocol.Response {
	var sessionID string
	var read bool

	remaining, err := parseFlagsFromArgs("mark-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.BoolVar(&read, "read", false, "mark as read (reviewed) instead of ready")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	if err := e.store.SetSessionReviewed(sessionID, read); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	label := "ready"
	if read {
		label = "read"
	}
	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Session %s marked as %s.", sessionID, label),
	})
}

func (e *Executor) DiffSession(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("diff-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	// Find which moneypenny has this session.
	mpName, err := e.store.GetSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mpName == "" {
		return protocol.ErrResponse(fmt.Sprintf("session %q not tracked", sessionID))
	}

	mp, err := e.store.GetMoneypenny(mpName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "git_diff", map[string]interface{}{
		"session_id": sessionID,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result struct {
		Diff string `json:"diff"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing diff: %v", err))
	}

	return protocol.OKResponse(TextResult{Message: result.Diff})
}

func (e *Executor) GitLogSession(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("log-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mpName, err := e.store.GetSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mpName == "" {
		return protocol.ErrResponse(fmt.Sprintf("session %q not tracked", sessionID))
	}
	mp, err := e.store.GetMoneypenny(mpName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "git_log", map[string]interface{}{
		"session_id": sessionID,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result struct {
		Log string `json:"log"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing log: %v", err))
	}

	return protocol.OKResponse(TextResult{Message: result.Log})
}

func (e *Executor) GitShowSession(args []string) *protocol.Response {
	var sessionID string
	var hash string

	remaining, err := parseFlagsFromArgs("show-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.StringVar(&hash, "hash", "", "commit hash")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}
	if hash == "" {
		return protocol.ErrResponse("hash is required")
	}

	mpName, err := e.store.GetSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mpName == "" {
		return protocol.ErrResponse(fmt.Sprintf("session %q not tracked", sessionID))
	}
	mp, err := e.store.GetMoneypenny(mpName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "git_show", map[string]interface{}{
		"session_id": sessionID,
		"hash":       hash,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result struct {
		Show string `json:"show"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing show: %v", err))
	}

	return protocol.OKResponse(TextResult{Message: result.Show})
}

func (e *Executor) GitInfoSession(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("git-info-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mpName, err := e.store.GetSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mpName == "" {
		return protocol.ErrResponse(fmt.Sprintf("session %q not tracked", sessionID))
	}
	mp, err := e.store.GetMoneypenny(mpName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "git_info", map[string]interface{}{
		"session_id": sessionID,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result struct {
		Branch string `json:"branch"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing git info: %v", err))
	}

	return protocol.OKResponse(map[string]string{"branch": result.Branch})
}

// RunCommand executes a shell command on a remote moneypenny.
// The noun parameter captures the first word after "run" which may be part of the command.
func (e *Executor) RunCommand(noun string, args []string) *protocol.Response {
	var mpName, pathArg, sessionID string

	remaining, err := parseFlagsFromArgs("run", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mpName, "m", "", "moneypenny name")
		fs.StringVar(&mpName, "moneypenny", "", "moneypenny name")
		fs.StringVar(&pathArg, "path", "", "working directory")
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Build the command string from noun + remaining args.
	var parts []string
	if noun != "" {
		parts = append(parts, noun)
	}
	parts = append(parts, remaining...)
	command := strings.Join(parts, " ")
	if command == "" {
		return protocol.ErrResponse("command is required")
	}

	// If session-id is provided, resolve moneypenny and path from it.
	if sessionID != "" {
		mp, err := e.resolveSessionMoneypenny(sessionID)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if mpName == "" {
			mpName = mp.Name
		}
		if pathArg == "" {
			// Get session details to find path.
			ctx := context.Background()
			resp, err := e.sendCommand(ctx, mp, "get_session", map[string]interface{}{"session_id": sessionID})
			if err != nil {
				return protocol.ErrResponse(err.Error())
			}
			var detail struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(resp.Data, &detail); err == nil && detail.Path != "" {
				pathArg = detail.Path
			}
		}
	}

	// Resolve moneypenny.
	if mpName == "" {
		mpName, _ = e.store.GetDefault("moneypenny")
	}
	if mpName == "" {
		return protocol.ErrResponse("moneypenny is required (use -m or set a default)")
	}

	mp, err := e.store.GetMoneypenny(mpName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "execute_command", map[string]interface{}{
		"command": command,
		"path":    pathArg,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result CommandResult
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing result: %v", err))
	}

	return protocol.OKResponse(result)
}

// ListDirectoryResult is returned by ListDirectory.
type ListDirectoryResult struct {
	Path    string         `json:"path"`
	Entries []DirEntryInfo `json:"entries"`
}

type DirEntryInfo struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
}

func (e *Executor) ListDirectory(noun string, args []string) *protocol.Response {
	var mpName, pathArg string
	var showHidden bool

	remaining, err := parseFlagsFromArgs("list-directory", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mpName, "m", "", "moneypenny name")
		fs.StringVar(&mpName, "moneypenny", "", "moneypenny name")
		fs.StringVar(&pathArg, "path", "", "directory path")
		fs.BoolVar(&showHidden, "show-hidden", false, "show hidden files/directories")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Path can come from noun or --path flag or remaining args.
	if pathArg == "" && noun != "" {
		pathArg = noun
	}
	if pathArg == "" && len(remaining) > 0 {
		pathArg = remaining[0]
	}
	if pathArg == "" {
		pathArg = "/"
	}

	if mpName == "" {
		mpName, _ = e.store.GetDefault("moneypenny")
	}
	if mpName == "" {
		return protocol.ErrResponse("moneypenny is required (use -m or set a default)")
	}

	mp, err := e.store.GetMoneypenny(mpName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
	}

	ctx := context.Background()
	cmdData := map[string]interface{}{
		"path": pathArg,
	}
	if showHidden {
		cmdData["show_hidden"] = true
	}
	resp, err := e.sendCommand(ctx, mp, "list_directory", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result ListDirectoryResult
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing result: %v", err))
	}

	return protocol.OKResponse(result)
}

// CreateDirectoryResult is returned by CreateDirectory.
type CreateDirectoryResult struct {
	Path string `json:"path"`
}

// CreateDirectory creates a new folder on a moneypenny and returns its resolved
// absolute path. Path is the parent directory; --name is the new folder created
// inside it (if --name is omitted, Path itself is created).
func (e *Executor) CreateDirectory(noun string, args []string) *protocol.Response {
	var mpName, pathArg, nameArg string

	remaining, err := parseFlagsFromArgs("create-directory", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mpName, "m", "", "moneypenny name")
		fs.StringVar(&mpName, "moneypenny", "", "moneypenny name")
		fs.StringVar(&pathArg, "path", "", "parent directory path")
		fs.StringVar(&nameArg, "name", "", "new folder name")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if pathArg == "" && noun != "" {
		pathArg = noun
	}
	if pathArg == "" && len(remaining) > 0 {
		pathArg = remaining[0]
	}
	if pathArg == "" {
		return protocol.ErrResponse("path is required (use --path)")
	}

	if mpName == "" {
		mpName, _ = e.store.GetDefault("moneypenny")
	}
	if mpName == "" {
		return protocol.ErrResponse("moneypenny is required (use -m or set a default)")
	}

	mp, err := e.store.GetMoneypenny(mpName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
	}

	ctx := context.Background()
	cmdData := map[string]interface{}{
		"path": pathArg,
	}
	if nameArg != "" {
		cmdData["name"] = nameArg
	}
	resp, err := e.sendCommand(ctx, mp, "create_directory", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result CreateDirectoryResult
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing result: %v", err))
	}

	return protocol.OKResponse(result)
}

// ListModelsResult is returned by ListModels.
type ListModelsResult struct {
	Agent  string        `json:"agent"`
	Models []ModelOption `json:"models"`
	// CachedAt is the RFC3339 timestamp of when this list was last written.
	// Always populated on success so JSON consumers can reason about
	// freshness without checking for field presence.
	CachedAt string `json:"cached_at,omitempty"`
	// Cached is true when the list came from hem's persistent cache rather
	// than from a live moneypenny query. NOT omitempty: consumers want
	// to detect "is this fresh?" with `result.cached === false`, which
	// requires the field to always be serialized.
	Cached bool `json:"cached"`
}

type ModelOption struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
}

// fetchModelsFromMoneypenny queries a moneypenny for its agent's model list
// and persists the result in hem's model_cache table.
//
// allowEmpty controls behaviour when the moneypenny responds successfully
// with zero models:
//   - false (background warmup, cache-miss-via-list): treat as a transient
//     failure and skip the cache write so a previously good list survives.
//   - true (--refresh / refresh-models): overwrite even with an empty list,
//     so the user can recover from a permanently revoked/changed source by
//     forcing a refresh. Without this escape hatch a stale row would live
//     forever (no TTL).
func (e *Executor) fetchModelsFromMoneypenny(ctx context.Context, mp *store.Moneypenny, agentName string, allowEmpty bool) (ListModelsResult, error) {
	resp, err := e.sendCommand(ctx, mp, "list_models", map[string]interface{}{
		"agent":   agentName,
		"refresh": allowEmpty,
	})
	if err != nil {
		return ListModelsResult{}, err
	}
	var fresh ListModelsResult
	if err := json.Unmarshal(resp.Data, &fresh); err != nil {
		return ListModelsResult{}, fmt.Errorf("parsing result: %v", err)
	}
	if len(fresh.Models) > 0 || allowEmpty {
		cacheEntries := make([]store.CachedModelEntry, 0, len(fresh.Models))
		for _, m := range fresh.Models {
			cacheEntries = append(cacheEntries, store.CachedModelEntry{Name: m.Name, Value: m.Value})
		}
		if cacheErr := e.store.SetCachedModels(mp.Name, agentName, cacheEntries); cacheErr != nil {
			log.Printf("model cache: failed to persist %s/%s: %v", mp.Name, agentName, cacheErr)
		}
	}
	return fresh, nil
}

// modelCacheRefreshFloor is the minimum age a cache entry must reach before
// we'll fire an opportunistic background refresh on top of a cache hit.
// Tuned to dampen repeated wizard opens without leaving the cache stale.
const modelCacheRefreshFloor = 60 * time.Second

// modelRefreshInflight de-duplicates concurrent background refreshes for the
// same (moneypenny, agent) pair. The 60s floor on its own is TOCTOU: between
// the floor check and the cache write, N goroutines can all pass the check
// and all hit the slow copilot query. With this map, the first goroutine
// wins, subsequent calls within the same window become no-ops.
var modelRefreshInflight sync.Map

// asyncRefreshModelCache fires a non-blocking refresh of the model cache for
// the given (mp, agent). Used by the wizard "warmup" path and after every
// session-creation verb so the next wizard open sees fresh data without
// paying the slow query cost. Honors both the refresh floor (skip if cache
// is fresh) and an in-flight de-dupe (skip if another refresh is running).
func (e *Executor) asyncRefreshModelCache(mp *store.Moneypenny, agentName string) {
	if mp == nil || agentName == "" {
		return
	}
	key := mp.Name + "|" + agentName
	if _, loaded := modelRefreshInflight.LoadOrStore(key, struct{}{}); loaded {
		// Another goroutine is already refreshing this pair.
		return
	}
	go func() {
		defer modelRefreshInflight.Delete(key)
		// Skip if a refresh just happened — protects copilot from being
		// hammered when the wizard is opened repeatedly.
		if _, cachedAt, _ := e.store.GetCachedModels(mp.Name, agentName); !cachedAt.IsZero() && time.Since(cachedAt) < modelCacheRefreshFloor {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		// Background refreshes are conservative: an empty response is
		// treated as a transient failure and does NOT overwrite a previously
		// good cache row. Users can `hem refresh-models` to force.
		if _, err := e.fetchModelsFromMoneypenny(ctx, mp, agentName, false); err != nil {
			log.Printf("model cache: background refresh for %s/%s failed: %v", mp.Name, agentName, err)
		}
	}()
}

func (e *Executor) ListModels(args []string) *protocol.Response {
	var mpName, agentName string
	var refresh bool

	_, err := parseFlagsFromArgs("list-models", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mpName, "m", "", "moneypenny name")
		fs.StringVar(&mpName, "moneypenny", "", "moneypenny name")
		fs.StringVar(&agentName, "agent", "", "agent type (claude, copilot, opencode)")
		fs.BoolVar(&refresh, "refresh", false, "bypass the cache and query the moneypenny directly")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if agentName == "" {
		agentName = "copilot"
	}

	if mpName == "" {
		mpName, _ = e.store.GetDefault("moneypenny")
	}
	if mpName == "" {
		return protocol.ErrResponse("moneypenny is required (use -m or set a default)")
	}

	mp, err := e.store.GetMoneypenny(mpName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
	}

	// Cache-first path: return the persisted list immediately when present,
	// and opportunistically kick off a background refresh so the next call
	// sees fresh data. --refresh bypasses both the cache read and the
	// dampening floor.
	if !refresh {
		if entries, cachedAt, _ := e.store.GetCachedModels(mp.Name, agentName); len(entries) > 0 {
			result := ListModelsResult{
				Agent:    agentName,
				Cached:   true,
				CachedAt: cachedAt.UTC().Format(time.RFC3339),
			}
			for _, en := range entries {
				result.Models = append(result.Models, ModelOption{Name: en.Name, Value: en.Value})
			}
			// Best-effort warmup; honors the refresh floor.
			e.asyncRefreshModelCache(mp, agentName)
			return protocol.OKResponse(result)
		}
	}

	// Cache miss returns a safe empty result immediately while the cache warms
	// in the background. Explicit refresh remains synchronous so failures are
	// visible to the caller.
	if !refresh {
		e.asyncRefreshModelCache(mp, agentName)
		return protocol.OKResponse(ListModelsResult{Agent: agentName, Cached: true})
	}

	// Forced refresh: hit the moneypenny synchronously.
	// --refresh is "user explicitly asked for the current state" so we
	// honour an empty response (allows recovery from a permanently revoked
	// access state). A cache miss without --refresh stays conservative:
	// transient empties don't pollute a cold cache.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	fresh, err := e.fetchModelsFromMoneypenny(ctx, mp, agentName, refresh)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	// Surface the fresh-from-moneypenny timestamp so JSON consumers can
	// distinguish a forced refresh from a cache hit.
	fresh.CachedAt = time.Now().UTC().Format(time.RFC3339)
	fresh.Cached = false
	return protocol.OKResponse(fresh)
}

// RefreshModels forces a moneypenny model-list query, bypassing the cache,
// and updates hem's persistent cache. Equivalent to `list models --refresh`
// but exposed as its own verb so users can warm the cache without printing
// a list — the response is a short confirmation, not a model dump. JSON
// consumers needing the full list should call `list-models --refresh`.
func (e *Executor) RefreshModels(args []string) *protocol.Response {
	var mpName, agentName string

	_, err := parseFlagsFromArgs("refresh-models", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mpName, "m", "", "moneypenny name")
		fs.StringVar(&mpName, "moneypenny", "", "moneypenny name")
		fs.StringVar(&agentName, "agent", "", "agent type (claude, copilot, opencode)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if agentName == "" {
		agentName = "copilot"
	}
	if mpName == "" {
		mpName, _ = e.store.GetDefault("moneypenny")
	}
	if mpName == "" {
		return protocol.ErrResponse("moneypenny is required (use -m or set a default)")
	}

	mp, err := e.store.GetMoneypenny(mpName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
	}

	// Explicit refresh: write the result even if empty (lets users recover
	// from a permanently revoked source — without this, a stale row would
	// outlive the underlying access).
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	fresh, err := e.fetchModelsFromMoneypenny(ctx, mp, agentName, true)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Refreshed model cache for %s/%s: %d models", mp.Name, agentName, len(fresh.Models)),
	})
}

// TransferFileResult is returned by TransferFile.
// Content is base64-encoded file data so the client can write it locally
// (server and client may be on different machines).
type TransferFileResult struct {
	LocalPath string `json:"local_path,omitempty"` // deprecated, kept for backward compat
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Content   string `json:"content"` // base64-encoded file content
}

func (e *Executor) TransferFile(noun string, args []string) *protocol.Response {
	var mpName, pathArg, sessionID string

	remaining, err := parseFlagsFromArgs("transfer-file", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mpName, "m", "", "moneypenny name")
		fs.StringVar(&mpName, "moneypenny", "", "moneypenny name")
		fs.StringVar(&pathArg, "path", "", "remote file path")
		fs.StringVar(&sessionID, "session-id", "", "session ID (to resolve moneypenny)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if pathArg == "" && noun != "" {
		pathArg = noun
	}
	if pathArg == "" && len(remaining) > 0 {
		pathArg = remaining[0]
	}
	if pathArg == "" {
		return protocol.ErrResponse("file path is required")
	}

	// Resolve moneypenny from session or flag.
	if mpName == "" && sessionID != "" {
		mp, err := e.resolveSessionMoneypenny(sessionID)
		if err == nil {
			mpName = mp.Name
		}
	}
	if mpName == "" {
		mpName, _ = e.store.GetDefault("moneypenny")
	}
	if mpName == "" {
		return protocol.ErrResponse("moneypenny is required (use -m or --session-id)")
	}

	mp, err := e.store.GetMoneypenny(mpName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if mp == nil {
		return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "transfer_file", map[string]interface{}{
		"path": pathArg,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var transferResp struct {
		Path    string `json:"path"`
		Name    string `json:"name"`
		Size    int64  `json:"size"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(resp.Data, &transferResp); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing transfer response: %v", err))
	}

	// Pass the base64 content through to the client, which will write
	// the file locally. Server and client may be on different machines.
	return protocol.OKResponse(TransferFileResult{
		Name:    transferResp.Name,
		Size:    transferResp.Size,
		Content: transferResp.Content,
	})
}

// UploadAttachmentResult is returned by `upload attachment`; Path is the
// resolved absolute path on the moneypenny, to be passed to `continue session
// --attachment`.
type UploadAttachmentResult struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// UploadAttachment relays a base64-encoded file to the session's moneypenny,
// which stores it under the session's attachments directory and returns the
// resolved absolute path. The path is then handed to `continue session
// --attachment` when sending the accompanying prompt.
func (e *Executor) UploadAttachment(args []string) *protocol.Response {
	var sessionID, name, content string

	remaining, err := parseFlagsFromArgs("upload-attachment", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.StringVar(&name, "name", "", "attachment file name")
		fs.StringVar(&content, "content", "", "base64-encoded file content")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Allow positional fallback: <session-id> <name> <content>.
	if sessionID == "" && len(remaining) > 0 {
		sessionID = remaining[0]
		remaining = remaining[1:]
	}
	if name == "" && len(remaining) > 0 {
		name = remaining[0]
		remaining = remaining[1:]
	}
	if content == "" && len(remaining) > 0 {
		content = remaining[0]
		remaining = remaining[1:]
	}

	if sessionID == "" || name == "" || content == "" {
		return protocol.ErrResponse("session-id, name, and content are required")
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "save_attachment", map[string]interface{}{
		"session_id": sessionID,
		"name":       name,
		"content":    content,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var saveResp struct {
		Path string `json:"path"`
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(resp.Data, &saveResp); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing save_attachment response: %v", err))
	}

	return protocol.OKResponse(UploadAttachmentResult{
		Path: saveResp.Path,
		Name: saveResp.Name,
		Size: saveResp.Size,
	})
}

func (e *Executor) ImportSession(args []string) *protocol.Response {
	var mpName, sessionName, agentName, pathArg, projectNameOrID string

	remaining, err := parseFlagsFromArgs("import-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mpName, "m", "", "moneypenny name")
		fs.StringVar(&mpName, "moneypenny", "", "moneypenny name")
		fs.StringVar(&sessionName, "name", "", "session name")
		fs.StringVar(&agentName, "agent", "", "agent (default: copilot)")
		fs.StringVar(&pathArg, "path", "", "working directory path")
		fs.StringVar(&projectNameOrID, "project", "", "project name or ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if len(remaining) == 0 {
		return protocol.ErrResponse("JSONL file path or session ID is required")
	}

	jsonlPath := remaining[0]
	if _, err := os.Stat(jsonlPath); err != nil {
		// Not a file on disk — treat as a session ID and search ~/.claude/projects/
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("getting home directory: %v", err))
		}
		projectsDir := filepath.Join(homeDir, ".claude", "projects")
		targetName := remaining[0] + ".jsonl"
		found := ""
		_ = filepath.Walk(projectsDir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if !info.IsDir() && info.Name() == targetName {
				found = path
				return filepath.SkipAll
			}
			return nil
		})
		if found == "" {
			return protocol.ErrResponse(fmt.Sprintf("could not find Claude session file for session ID: %s", remaining[0]))
		}
		jsonlPath = found
	}

	// Read and parse the JSONL file.
	data, err := os.ReadFile(jsonlPath)
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("reading file: %v", err))
	}

	var sessionID, cwd string
	var conversation []ConversationTurn

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}

		var msgType string
		if raw, ok := entry["type"]; ok {
			json.Unmarshal(raw, &msgType)
		}

		// Extract session ID and cwd from the first user message.
		if sessionID == "" {
			if raw, ok := entry["sessionId"]; ok {
				json.Unmarshal(raw, &sessionID)
			}
		}
		if cwd == "" {
			if raw, ok := entry["cwd"]; ok {
				json.Unmarshal(raw, &cwd)
			}
		}

		switch msgType {
		case "user":
			var msg struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			}
			if raw, ok := entry["message"]; ok {
				if json.Unmarshal(raw, &msg) == nil && msg.Role == "user" {
					if text, ok := msg.Content.(string); ok {
						conversation = append(conversation, ConversationTurn{
							Role:    "user",
							Content: text,
						})
					}
				}
			}
		case "assistant":
			var msg struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			}
			if raw, ok := entry["message"]; ok {
				if json.Unmarshal(raw, &msg) == nil && msg.Role == "assistant" {
					// Content is an array of blocks; extract text blocks.
					if blocks, ok := msg.Content.([]interface{}); ok {
						var texts []string
						for _, block := range blocks {
							if bm, ok := block.(map[string]interface{}); ok {
								if bm["type"] == "text" {
									if text, ok := bm["text"].(string); ok {
										texts = append(texts, text)
									}
								}
							}
						}
						if len(texts) > 0 {
							conversation = append(conversation, ConversationTurn{
								Role:    "assistant",
								Content: strings.Join(texts, "\n"),
							})
						}
					}
				}
			}
		}
	}

	if sessionID == "" {
		return protocol.ErrResponse("could not extract session ID from JSONL file")
	}
	if len(conversation) == 0 {
		return protocol.ErrResponse("no conversation found in JSONL file")
	}

	// Apply defaults.
	if agentName == "" {
		if v, _ := e.store.GetDefault("agent"); v != "" {
			agentName = v
		} else {
			agentName = "copilot"
		}
	}
	if pathArg == "" {
		if cwd != "" {
			pathArg = cwd
		} else if v, _ := e.store.GetDefault("path"); v != "" {
			pathArg = v
		} else {
			pathArg = "."
		}
	}
	if sessionName == "" {
		// Use first user message as name.
		for _, t := range conversation {
			if t.Role == "user" {
				sessionName = t.Content
				if len(sessionName) > 40 {
					sessionName = sessionName[:40]
				}
				break
			}
		}
	}

	// Resolve moneypenny.
	var mp *store.Moneypenny
	if mpName != "" {
		mp, err = e.store.GetMoneypenny(mpName)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if mp == nil {
			return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
		}
	} else {
		mp, err = e.store.GetDefaultMoneypenny()
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if mp == nil {
			return protocol.ErrResponse("no moneypenny specified and no default set")
		}
	}

	// Build conversation turns for moneypenny.
	var turns []map[string]string
	for _, t := range conversation {
		turns = append(turns, map[string]string{
			"role":    t.Role,
			"content": t.Content,
		})
	}

	cmdData := map[string]interface{}{
		"session_id":   sessionID,
		"name":         sessionName,
		"agent":        agentName,
		"path":         pathArg,
		"conversation": turns,
	}

	ctx := context.Background()
	if _, err := e.sendCommand(ctx, mp, "import_session", cmdData); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Track session locally.
	var projectID string
	if projectNameOrID != "" {
		proj, err := e.store.GetProject(projectNameOrID)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if proj == nil {
			return protocol.ErrResponse(fmt.Sprintf("project %q not found", projectNameOrID))
		}
		projectID = proj.ID
	}

	if projectID != "" {
		if err := e.store.TrackSession(sessionID, mp.Name, projectID); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("tracking session: %v", err))
		}
	} else {
		if err := e.store.TrackSession(sessionID, mp.Name); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("tracking session: %v", err))
		}
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Imported session %s (%d turns) from %s", sessionID, len(conversation), filepath.Base(jsonlPath)),
	})
}

// SummarizeSession asks the moneypenny to run the session's agent over its
// full conversation history and return a compact, standalone summary. The
// summary is returned as a TextResult so the CLI renders it as plain text;
// when --out is set the summary is also written to a local file.
func (e *Executor) SummarizeSession(args []string) *protocol.Response {
	var sessionID, outPath string

	remaining, err := parseFlagsFromArgs("summarize-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.StringVar(&outPath, "out", "", "optional local file to also write the summary to")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Use a long-lived context: summarization spins up a one-shot agent which
	// can take a while when the transcript is large.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	resp, err := e.sendCommand(ctx, mp, "summarize_session", map[string]interface{}{
		"session_id": sessionID,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result struct {
		SessionID string `json:"session_id"`
		Summary   string `json:"summary"`
		// Pointer so we can tell an absent field (older moneypenny that doesn't
		// report it) from an explicit zero ("genuinely no turns").
		TurnCount *int `json:"turn_count"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing summary: %v", err))
	}

	if outPath != "" && result.Summary != "" {
		if err := os.WriteFile(outPath, []byte(result.Summary), 0644); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("writing summary to %s: %v", outPath, err))
		}
	}

	if result.Summary == "" {
		// Distinguish "nothing to summarize" from "the agent returned an empty
		// summary despite stored history" so a transient summarizer failure
		// isn't silently reported as an empty session.
		switch {
		case result.TurnCount != nil && *result.TurnCount == 0:
			return protocol.OKResponse(TextResult{
				Message: "(no conversation history to summarize)",
			})
		case result.TurnCount == nil:
			return protocol.ErrResponse("summarization returned an empty summary and the moneypenny did not report a turn count (it may be outdated); cannot tell whether the session is empty or the summarizer failed — upgrade the moneypenny or try again")
		default:
			return protocol.ErrResponse(fmt.Sprintf("summarization produced an empty summary despite %d stored conversation turns; the summarizer agent may have failed (e.g. a retired model) — try again", *result.TurnCount))
		}
	}
	return protocol.OKResponse(TextResult{Message: result.Summary})
}

// CompactSession asks the moneypenny to run the full custom-compaction pipeline
// for a session (in-session distillation into memory + handoff summary + fresh
// underlying-agent substitution), regardless of the session's configured mode.
func (e *Executor) CompactSession(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("compact-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	ctx := context.Background()
	_, err = e.sendCommand(ctx, mp, "compact_session", map[string]interface{}{
		"session_id": sessionID,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{Message: "🗃️ Compacting session…"})
}

// DistillateSession asks the moneypenny to run the session's agent over the
// full transcript and fold all durable knowledge into the session's
// hierarchical memory (inspecting and updating existing nodes). The underlying
// live agent session is left untouched; the work runs asynchronously.
func (e *Executor) DistillateSession(args []string) *protocol.Response {
	var sessionID string

	remaining, err := parseFlagsFromArgs("distillate-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	ctx := context.Background()
	_, err = e.sendCommand(ctx, mp, "distill_session", map[string]interface{}{
		"session_id": sessionID,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{Message: "🧪 Distilling session into memory…"})
}

// CopySession creates a new session bootstrapped from a summary of an
// existing one. Parameters default to the source session's values; any
// supplied flag overrides. Trailing args are an optional follow-up prompt
// that is appended to the summary block. The source session is preserved.
func (e *Executor) CopySession(args []string) *protocol.Response {
	return e.copySession(args, "")
}

func (e *Executor) copySession(args []string, callerID string) *protocol.Response {
	var sourceSessionID, projectNameOrID string
	var compactionThresholdTokens int
	var copyHistory, copyArtifacts bool
	params := &sessionParams{}
	var capabilityFlags gadgetCapabilityFlags
	environmentExplicit := false

	// Bool flags have no "unset" state once parsed, but we still need to know
	// whether the caller explicitly touched --yolo so that `--yolo=false`
	// genuinely overrides a yolo source. Pre-scan the args for that flag.
	yoloExplicit := false
	for _, a := range args {
		if a == "--yolo" || a == "-yolo" || strings.HasPrefix(a, "--yolo=") || strings.HasPrefix(a, "-yolo=") {
			yoloExplicit = true
			break
		}
	}

	remaining, err := parseFlagsFromArgs("copy-session", args, func(fs *flag.FlagSet) {
		capabilityFlags.register(fs)
		params.workspaceFlags(fs)
		fs.BoolVar(&copyHistory, "copy-history", false, "copy the conversation transcript to the destination Moneypenny")
		fs.BoolVar(&copyArtifacts, "copy-artifacts", false, "copy published session artifacts to the destination Moneypenny")
		fs.StringVar(&sourceSessionID, "session-id", "", "source session ID")
		fs.StringVar(&params.MoneypennyName, "m", "", "target moneypenny name")
		fs.StringVar(&params.MoneypennyName, "moneypenny", "", "target moneypenny name")
		fs.StringVar(&params.Agent, "agent", "", "agent to use")
		fs.StringVar(&params.Model, "model", "", "model to use")
		fs.StringVar(&params.Effort, "effort", "", "reasoning effort level")
		fs.StringVar(&params.ContextTier, "context", "", "copilot context tier: default or long_context (defaults to source's)")
		fs.StringVar(&params.SessionName, "name", "", "session name")
		fs.StringVar(&params.SystemPrompt, "system-prompt", "", "system prompt")
		fs.BoolVar(&params.Yolo, "yolo", false, "enable yolo mode")
		fs.StringVar(&params.Path, "path", "", "working directory path")
		fs.StringVar(&params.CompactionMode, "compaction", "", "compaction mode: agent or custom (defaults to source's)")
		fs.IntVar(&compactionThresholdTokens, "compaction-threshold-tokens", 0, "custom compaction threshold in tokens (defaults to source's; 10000-900000)")
		fs.BoolVar(&params.Async, "async", false, "return immediately without waiting for response")
		fs.StringVar(&projectNameOrID, "project", "", "project name or ID")
		fs.StringVar(&params.TraitsSpec, "traits", "", "comma-separated trait IDs/names (defaults to source session's traits)")
		fs.StringVar(&params.PonsonbiesSpec, "ponsonbies", "", "shared stores (defaults to source; empty opts out)")
		fs.Var(&params.Environment, "env", "replace agent environment with NAME=VALUE entries (repeatable)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if err := params.validateWorkspace(args); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	compactionThresholdExplicit := flagSeenIn(args, "compaction-threshold-tokens")
	if compactionThresholdExplicit {
		if err := envelope.ValidateCompactionThresholdTokens(compactionThresholdTokens); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		params.CompactionThresholdTokens = &compactionThresholdTokens
	}
	for _, arg := range args {
		if arg == "--env" || arg == "-env" || strings.HasPrefix(arg, "--env=") || strings.HasPrefix(arg, "-env=") {
			environmentExplicit = true
			break
		}
	}

	// Detect an explicit --traits (even empty) so a caller can clear traits on
	// copy (vs. omitting the flag, which inherits the source's traits).
	traitsExplicit := false
	for _, a := range args {
		if a == "--traits" || a == "-traits" || strings.HasPrefix(a, "--traits=") || strings.HasPrefix(a, "-traits=") {
			traitsExplicit = true
			break
		}
	}

	// Detect explicit --agent/--model/--effort/--context so that switching the
	// agent on copy doesn't silently inherit the source agent's model/effort/
	// context (which belong to a different model namespace and would be invalid
	// for the new agent). We only inherit those source values when the agent
	// is unchanged OR the caller explicitly provided them.
	flagSeen := func(names ...string) bool {
		return flagSeenIn(args, names...)
	}
	agentExplicit := flagSeen("agent")
	modelExplicit := flagSeen("model")
	effortExplicit := flagSeen("effort")
	contextExplicit := flagSeen("context")

	if sourceSessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("source session_id is required")
		}
		sourceSessionID = remaining[0]
		remaining = remaining[1:]
	}

	// Look up the source session details from its owning moneypenny.
	sourceMP, err := e.resolveSessionMoneypenny(sourceSessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	ctx := context.Background()
	getResp, err := e.sendCommand(ctx, sourceMP, "get_session", map[string]interface{}{
		"session_id": sourceSessionID,
	})
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("looking up source session: %v", err))
	}

	var src struct {
		Name                      string            `json:"name"`
		Agent                     string            `json:"agent"`
		SystemPrompt              string            `json:"system_prompt"`
		Model                     string            `json:"model"`
		Effort                    string            `json:"effort"`
		ContextTier               string            `json:"context_tier"`
		Yolo                      bool              `json:"yolo"`
		Path                      string            `json:"path"`
		CompactionMode            string            `json:"compaction_mode"`
		CompactionThresholdTokens int               `json:"compaction_threshold_tokens"`
		Environment               map[string]string `json:"environment"`
	}
	if err := json.Unmarshal(getResp.Data, &src); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing source session: %v", err))
	}
	sourceCapabilities, err := sessionGadgetCapabilities(getResp.Data)
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing source gadget permissions: %v", err))
	}
	params.GadgetCapabilities = capabilityFlags.apply(&sourceCapabilities)

	// Strip injected gadgets/memory markers from the inherited system prompt
	// so we don't double-inject them when the new session is created.
	sp := src.SystemPrompt
	sp = stripNickBlock(sp)
	sp = stripTraitsBlock(sp)
	if idx := strings.Index(sp, gadgetsMarker); idx >= 0 {
		sp = sp[:idx]
	}
	if idx := findMemoryMarker(sp); idx >= 0 {
		sp = sp[:idx]
	}

	// Inherit the source session's traits unless the caller specified --traits.
	params.PonsonbiesExplicit = flagSeenIn(args, "ponsonbies")
	if !params.PonsonbiesExplicit {
		attachments, err := e.store.SessionPonsonbies(sourceSessionID)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		params.PonsonbiesSpec = ponsonbySpec(attachments)
		params.PonsonbiesExplicit = true
	}
	if _, err := e.resolvePonsonbies(params.PonsonbiesSpec, false); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if !traitsExplicit {
		if ids, err := e.store.GetSessionTraits(sourceSessionID); err == nil && len(ids) > 0 {
			params.TraitsSpec = strings.Join(ids, ",")
		}
	}

	if params.MoneypennyName == "" {
		params.MoneypennyName = sourceMP.Name
	}
	if params.Agent == "" {
		params.Agent = src.Agent
	}
	// Only inherit the source's model/effort/context when the effective agent
	// matches the source agent (or the caller explicitly set the flag). When
	// the agent changed, these belong to a different model namespace, so we
	// leave them empty and let the new agent pick its own defaults rather than
	// carry over an invalid source model.
	agentChanged := agentExplicit && params.Agent != src.Agent
	if params.Model == "" && (!agentChanged || modelExplicit) {
		params.Model = src.Model
	}
	if params.Effort == "" && (!agentChanged || effortExplicit) {
		params.Effort = src.Effort
	}
	if params.ContextTier == "" && (!agentChanged || contextExplicit) {
		params.ContextTier = src.ContextTier
	}
	if params.SystemPrompt == "" {
		params.SystemPrompt = sp
	}
	if params.Path == "" && !params.NoFolder {
		params.Path = src.Path
	}
	if params.CompactionMode == "" {
		params.CompactionMode = src.CompactionMode
	}
	if params.CompactionThresholdTokens == nil {
		threshold := src.CompactionThresholdTokens
		if threshold == 0 {
			threshold = envelope.DefaultCompactionThresholdTokensForContext(src.ContextTier)
		}
		params.CompactionThresholdTokens = &threshold
	}
	if params.SessionName == "" {
		params.SessionName = "Copy of " + src.Name
	}
	if !environmentExplicit {
		for name, value := range src.Environment {
			if !strings.HasPrefix(name, "JAMES_HEM_") && !strings.HasPrefix(name, "JAMES_GADGETS_") {
				params.Environment = append(params.Environment, name+"="+value)
			}
		}
	}
	// --yolo: only inherit the source's value when the caller didn't
	// explicitly mention the flag (so `--yolo=false` actually overrides a
	// yolo source, and omitting --yolo leaves it inherited).
	if !yoloExplicit {
		params.Yolo = src.Yolo
	}

	// Inherit project if user didn't specify one (looked up via hem's local
	// tracking; the source's project lives in the hem store, not moneypenny).
	if projectNameOrID == "" {
		if hemSess, err := e.store.GetSession(sourceSessionID); err == nil && hemSess != nil && hemSess.ProjectID != "" {
			if proj, err := e.store.GetProject(hemSess.ProjectID); err == nil && proj != nil {
				projectNameOrID = proj.Name
			}
		}
	}

	// Apply project defaults (only fills empty fields, so user/source values win).
	if err := e.applyProjectDefaults(params, projectNameOrID); err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Resolve target moneypenny.
	targetMP, err := e.resolveMoneypennyForSession(params.MoneypennyName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	sameHost := sourceMP.Name == targetMP.Name
	var history, memorySnapshot json.RawMessage
	if !sameHost {
		resp, err := e.sendCommand(context.Background(), sourceMP, "export_session_memory", envelope.SessionIDData{SessionID: sourceSessionID})
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("exporting source James memory: %v", err))
		}
		memorySnapshot = resp.Data
	}
	if copyHistory && !sameHost {
		resp, err := e.sendCommand(context.Background(), sourceMP, "export_conversation", envelope.SessionIDData{SessionID: sourceSessionID})
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("exporting source conversation: %v", err))
		}
		history = bytes.TrimSpace(resp.Data)
		if len(history) == 0 || history[0] != '[' || !json.Valid(history) || len(history) > envelope.MaxTransferredHistoryBytes {
			return protocol.ErrResponse("invalid or oversized exported conversation")
		}
	}

	// Now ask the source moneypenny to summarize the prior conversation.
	// Summarization is the whole point of a copy — if it fails we surface
	// the error and abort rather than creating a session with a degraded
	// preamble, since that's almost never what the caller wants.
	//
	// Generate the summary with the *target* agent's parameters, not the
	// source's. The summary is just text-processing of the stored transcript,
	// and the target agent is the one the caller knows they want (and, when
	// duplicating away from a broken/unavailable source agent, the only one
	// that works). Falls back to source values inside the moneypenny for any
	// field we leave empty.
	sumCtx, sumCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	sumPayload := map[string]interface{}{
		"session_id":   sourceSessionID,
		"agent":        params.Agent,
		"model":        params.Model,
		"effort":       params.Effort,
		"context_tier": params.ContextTier,
		"yolo":         params.Yolo,
	}
	sumResp, err := e.sendCommand(sumCtx, sourceMP, "summarize_session", sumPayload)
	sumCancel()
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("summarizing source session: %v", err))
	}
	var sumResult struct {
		Summary string `json:"summary"`
		// Pointer so we can tell an absent field (older source moneypenny that
		// doesn't report it) from an explicit zero ("genuinely no turns").
		TurnCount *int `json:"turn_count"`
	}
	if err := json.Unmarshal(sumResp.Data, &sumResult); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing summary: %v", err))
	}

	// Guard against silently producing a degraded copy. An empty summary is
	// only legitimate when the source genuinely has zero stored turns; if it
	// has turns (or the source moneypenny is too old to report a count) the
	// empty result is a transient summarizer failure (e.g. a retired model on
	// the source's agent), so abort rather than fabricate a "no history"
	// preamble that strips the new session of its context.
	if sumResult.Summary == "" {
		switch {
		case sumResult.TurnCount == nil:
			return protocol.ErrResponse("summarizing source session returned an empty summary and the source moneypenny did not report a turn count (it may be outdated); cannot tell whether the session is empty or the summarizer failed — upgrade the moneypenny or try again")
		case *sumResult.TurnCount > 0:
			return protocol.ErrResponse(fmt.Sprintf("summarizing source session produced an empty summary despite %d stored conversation turns; the summarizer agent may have failed (e.g. a retired model) — try again", *sumResult.TurnCount))
		}
	}

	// Build the bootstrap prompt: preamble + summary, then either the user's
	// follow-up or an explicit "await further instructions" stub. Uses the
	// same <prior-session-summary> tag the agent-side recovery path uses
	// (handler.go) so anything inspecting bootstrap prompts sees one spelling.
	followup := strings.TrimSpace(strings.Join(remaining, " "))
	var promptB strings.Builder
	promptB.WriteString("You are being created as a continuation of an existing session. ")
	promptB.WriteString("Below is a summary of what was done previously; treat it as established context.\n\n")
	promptB.WriteString("<prior-session-summary>\n")
	if sumResult.Summary != "" {
		promptB.WriteString(sumResult.Summary)
	} else {
		promptB.WriteString("(the source session had no conversation history yet)")
	}
	promptB.WriteString("\n</prior-session-summary>\n\n")
	if followup != "" {
		promptB.WriteString(followup)
	} else {
		promptB.WriteString("Acknowledge the summary in one short paragraph and await further user instructions.")
	}
	prompt := promptB.String()

	// Apply the same trait composition as the regular CreateSession path.
	newSessionID := generateSessionID()
	traits, err := e.resolveTraits(params.TraitsSpec)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	for _, t := range traits {
		params.TraitIDs = append(params.TraitIDs, t.ID)
	}
	params.SystemPrompt += traitsSystemPrompt(traits)
	e.addGadgetEnvironmentValues(&params.Environment)
	cmdData, err := buildCreateSessionData(params, newSessionID, prompt)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if callerID != "" {
		cmdData["source_session_id"] = callerID
		cmdData["source_name"] = e.agentOriginLabel(callerID)
	}
	method := "create_session"
	if sameHost {
		cmdData["copy_memory_from"] = sourceSessionID
		if copyHistory {
			method = "create_session_with_history"
			cmdData["copy_history_from"] = sourceSessionID
		}
	} else {
		method = "create_session_with_memory"
		cmdData["imported_memory"] = memorySnapshot
		if copyHistory {
			cmdData["imported_history"] = history
		}
	}

	created := false
	if copyArtifacts {
		defer func() {
			if !created {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if _, err := e.sendCommand(ctx, targetMP, "discard_artifact_copy", envelope.SessionIDData{SessionID: newSessionID}); err != nil {
					log.Printf("failed to discard staged copies for session %s: %v", newSessionID, err)
				}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		ids, err := e.stageArtifactCopies(ctx, sourceMP, targetMP, sourceSessionID, newSessionID)
		cancel()
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("copying session artifacts: %v", err))
		}
		method = "create_session_with_artifacts"
		cmdData["copied_artifacts"] = ids
	}

	// Track the new session locally on the target moneypenny.
	if params.ProjectID != "" {
		if err := e.store.TrackSession(newSessionID, targetMP.Name, params.ProjectID); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("tracking session: %v", err))
		}
	} else {
		if err := e.store.TrackSession(newSessionID, targetMP.Name); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("tracking session: %v", err))
		}
	}

	// Persist the selected traits mapping after the moneypenny accepts the
	// create, so a failed create doesn't leave an orphaned mapping.
	createCtx := context.Background()
	if _, err := e.sendCommand(createCtx, targetMP, method, cmdData); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	created = true
	if len(params.TraitIDs) > 0 {
		if err := e.store.SetSessionTraits(newSessionID, params.TraitIDs); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("persisting session traits: %v", err))
		}
	}
	e.invalidateMPCache(targetMP.Name)
	e.asyncRefreshModelCache(targetMP, params.Agent)

	if params.Async {
		return protocol.OKResponse(SessionCreatedResult{
			SessionID: newSessionID,
			Async:     true,
		})
	}

	response, err := e.pollUntilIdle(createCtx, targetMP, newSessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	e.invalidateMPCache(targetMP.Name)
	_ = e.store.SetSessionReviewed(newSessionID, true)

	return protocol.OKResponse(SessionCreatedResult{
		SessionID: newSessionID,
		Response:  response,
	})
}

func (e *Executor) Dashboard(args []string) *protocol.Response {
	var projectFilter, view string
	var showAll, showSubs bool

	_, err := parseFlagsFromArgs("dashboard", args, func(fs *flag.FlagSet) {
		fs.StringVar(&projectFilter, "project", "", "filter by project name")
		fs.BoolVar(&showAll, "all", false, "include completed sessions")
		fs.BoolVar(&showSubs, "show-subs", false, "show all subagents")
		fs.StringVar(&view, "view", "", "dashboard view (workstreams or table)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if view != "" && view != "table" && view != "workstreams" {
		return protocol.ErrResponse(fmt.Sprintf("unsupported dashboard view %q", view))
	}

	// Get all tracked sessions.
	trackedSessions, err := e.store.ListTrackedSessions("")
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// If filtering by project, resolve the project and filter sessions.
	var projectIDFilter string
	if projectFilter != "" {
		proj, err := e.store.GetProject(projectFilter)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if proj == nil {
			return protocol.ErrResponse(fmt.Sprintf("project %q not found", projectFilter))
		}
		projectIDFilter = proj.ID
	}

	// Build project name cache.
	projects, err := e.store.ListProjects("")
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	projectNames := make(map[string]string)
	for _, p := range projects {
		projectNames[p.ID] = p.Name
	}
	if view == "workstreams" {
		return e.workstreamDashboard(trackedSessions, projectNames, projectNames[projectIDFilter], showAll)
	}

	type dashboardEntry struct {
		SessionID       string
		Name            string
		Project         string
		Agent           string
		Model           string
		MPStatus        string // moneypenny status (idle/working)
		HemStatus       string // active/completed
		Moneypenny      string
		CreatedAt       string
		LastActive      string
		LastActiveRaw   string // ISO timestamp for sorting (not formatted)
		CreatedAtRaw    string // ISO timestamp for sorting (not formatted)
		SortKey         int    // 0=REVIEW, 1=WORKING, 2=COMPLETED
		ParentSessionID string // non-empty for subagent entries
		Nick            string // optional short nickname/alias
	}

	// Filter tracked sessions first.
	disabled := e.disabledMPs()
	var filteredSessions []*store.Session
	for _, sess := range trackedSessions {
		// Hide sub-sessions from dashboard (they appear under their parent).
		if sess.ParentSessionID != "" {
			continue
		}
		// Hide sessions on disabled moneypennies.
		if disabled[sess.MoneypennyName] {
			continue
		}
		if projectIDFilter != "" && sess.ProjectID != projectIDFilter {
			continue
		}
		if sess.HemStatus == "completed" && !showAll {
			continue
		}
		filteredSessions = append(filteredSessions, sess)
	}

	mpData := e.dashboardMPData(filteredSessions)

	// Build subagent index: parent session ID → list of child sessions.
	// Use all tracked sessions (not filtered) so we count subs even for filtered parents.
	subsByParent := make(map[string][]*store.Session)
	for _, sess := range trackedSessions {
		if sess.ParentSessionID != "" {
			subsByParent[sess.ParentSessionID] = append(subsByParent[sess.ParentSessionID], sess)
		}
	}

	// Build dashboard entries.
	var entries []dashboardEntry

	for _, sess := range filteredSessions {
		info := e.dashboardSessionInfo(sess, mpData)
		mpStatus, sessionName, createdAt := info.Status, info.Name, info.CreatedAt
		lastAccessed, agentName, modelName := info.LastAccessed, info.Agent, info.Model
		projectName := projectNames[sess.ProjectID]

		// Determine attention category.
		// 0=READY (idle, unreviewed), 1=WORKING, 2=IDLE (idle, reviewed), 3=COMPLETED
		sortKey := 1 // WORKING
		if sess.HemStatus == "completed" {
			sortKey = 3
		} else if mpStatus == "unknown" || mpStatus == "offline" {
			// Missing or unavailable sessions cannot be confirmed ready.
			sortKey = 2
		} else if mpStatus == "idle" {
			if sess.Reviewed {
				sortKey = 2 // IDLE
			} else {
				sortKey = 0 // READY
			}
		}

		// An idle parent becomes READY when any subagent is ready (idle + unreviewed).
		// Keep WORKING (and other non-idle) parents in their own state.
		subReady := false
		if mpStatus == "idle" && sess.HemStatus != "completed" {
			for _, sub := range subsByParent[sess.SessionID] {
				if sub.HemStatus == "completed" || sub.Reviewed {
					continue
				}
				if mpSessions, ok := mpData[sub.MoneypennyName]; ok {
					if info, found := mpSessions[sub.SessionID]; found && info.Status == "idle" {
						sortKey = 0
						subReady = true
						break
					}
				}
			}
		}

		// Display "ready" instead of "idle" for unreviewed sessions or when sub is ready.
		displayStatus := mpStatus
		if subReady {
			displayStatus = "ready"
		} else if mpStatus == "idle" && !sess.Reviewed {
			displayStatus = "ready"
		}

		displayName := sessionName

		createdAtFormatted := timestampForClient(createdAt)
		lastActiveFormatted := timestampForClient(lastAccessed)

		entries = append(entries, dashboardEntry{
			SessionID:     sess.SessionID,
			Name:          displayName,
			Project:       projectName,
			Agent:         agentName,
			Model:         modelName,
			MPStatus:      displayStatus,
			HemStatus:     sess.HemStatus,
			Moneypenny:    sess.MoneypennyName,
			CreatedAt:     createdAtFormatted,
			LastActive:    lastActiveFormatted,
			LastActiveRaw: lastAccessed,
			CreatedAtRaw:  createdAt,
			SortKey:       sortKey,
			Nick:          sess.Nick,
		})

		// Add subagent entries right after parent.
		for _, sub := range subsByParent[sess.SessionID] {
			if sub.HemStatus == "completed" && !showSubs {
				continue
			}
			info := e.dashboardSessionInfo(sub, mpData)
			subMPStatus, subName, subCreated := info.Status, info.Name, info.CreatedAt
			subLastAccessed, subAgent, subModel := info.LastAccessed, info.Agent, info.Model
			subDisplayStatus := subMPStatus
			if subMPStatus == "idle" && !sub.Reviewed {
				subDisplayStatus = "ready"
			}
			entries = append(entries, dashboardEntry{
				SessionID:       sub.SessionID,
				Name:            "↳ " + subName,
				Project:         projectName,
				Agent:           subAgent,
				Model:           subModel,
				MPStatus:        subDisplayStatus,
				HemStatus:       sub.HemStatus,
				Moneypenny:      sub.MoneypennyName,
				CreatedAt:       timestampForClient(subCreated),
				LastActive:      timestampForClient(subLastAccessed),
				LastActiveRaw:   subLastAccessed,
				CreatedAtRaw:    subCreated,
				SortKey:         sortKey, // same category as parent
				ParentSessionID: sess.SessionID,
				Nick:            sub.Nick,
			})
		}
	}

	// Sort: parents by attention level, subagents stay right after their parent.
	// First, separate parents and their subs.
	type parentWithSubs struct {
		parent dashboardEntry
		subs   []dashboardEntry
	}
	var groups []parentWithSubs
	for _, e := range entries {
		if e.ParentSessionID == "" {
			groups = append(groups, parentWithSubs{parent: e})
		} else {
			if len(groups) > 0 {
				groups[len(groups)-1].subs = append(groups[len(groups)-1].subs, e)
			}
		}
	}
	// groupLastActive returns the most recent raw ISO timestamp from a parent+subs group.
	// Uses raw timestamps (ISO 8601) which sort lexicographically in chronological order.
	groupLastActive := func(g parentWithSubs) string {
		best := g.parent.LastActiveRaw
		if best == "" {
			best = g.parent.CreatedAtRaw
		}
		for _, s := range g.subs {
			la := s.LastActiveRaw
			if la == "" {
				la = s.CreatedAtRaw
			}
			if la > best {
				best = la
			}
		}
		return best
	}
	// Sort groups by sort key, then by most recent activity (max of parent + subs) descending.
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].parent.SortKey != groups[j].parent.SortKey {
			return groups[i].parent.SortKey < groups[j].parent.SortKey
		}
		return groupLastActive(groups[i]) > groupLastActive(groups[j])
	})
	// Flatten back.
	entries = entries[:0]
	for _, g := range groups {
		entries = append(entries, g.parent)
		entries = append(entries, g.subs...)
	}

	// Update state cache (clients detect working→ready transitions).
	for _, entry := range entries {
		e.watchManager.SetLastState(entry.SessionID, entry.MPStatus)
	}

	result := TableResult{
		Headers: []string{"SessionID", "Name", "Project", "Status", "Moneypenny", "Created", "Last Activity", "ParentSessionID", "Agent", "Nick", "Model"},
	}
	for _, entry := range entries {
		status := entry.MPStatus + " (" + entry.HemStatus + ")"

		// Enrich parent status with subagent summary (only for parents).
		if entry.ParentSessionID == "" {
			if subs := subsByParent[entry.SessionID]; len(subs) > 0 {
				subTotal := len(subs)
				subReady := 0
				subWorking := 0
				for _, sub := range subs {
					if mpSessions, ok := mpData[sub.MoneypennyName]; ok {
						if info, found := mpSessions[sub.SessionID]; found {
							switch info.Status {
							case "idle":
								if sub.HemStatus != "completed" && !sub.Reviewed {
									subReady++
								}
							case "working":
								subWorking++
							}
						}
					}
				}
				if subReady > 0 {
					status += fmt.Sprintf(" [%d subs, %d ready]", subTotal, subReady)
				} else if subWorking > 0 {
					status += fmt.Sprintf(" [%d subs, %d working]", subTotal, subWorking)
				} else {
					status += fmt.Sprintf(" [%d subs]", subTotal)
				}
			}
		}

		result.Rows = append(result.Rows, []string{
			entry.SessionID, entry.Name, entry.Project, status, entry.Moneypenny, entry.CreatedAt, entry.LastActive, entry.ParentSessionID, entry.Agent, entry.Nick, entry.Model,
		})
	}

	return protocol.OKResponse(result)
}

// ---------------------------------------------------------------------------
// MI6 commands
// ---------------------------------------------------------------------------

func (e *Executor) TestMI6(args []string) *protocol.Response {
	var mi6Addr, serverFingerprint, sessionID string

	_, err := parseFlagsFromArgs("test-mi6", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mi6Addr, "mi6", "", "MI6 server address")
		fs.StringVar(&serverFingerprint, "mi6-server-fingerprint", "", "required SHA256 fingerprint of the MI6 server")
		fs.StringVar(&sessionID, "session", "", "session ID to join")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Fall back to default mi6.
	if mi6Addr == "" {
		if v, _ := e.store.GetDefault("mi6"); v != "" {
			mi6Addr = v
		}
	}

	if mi6Addr == "" {
		return protocol.ErrResponse("--mi6 is required (or set a default with 'hem set-default mi6 HOST')")
	}
	if sessionID == "" {
		return protocol.ErrResponse("--session is required")
	}
	if serverFingerprint == "" {
		return protocol.ErrResponse("--mi6-server-fingerprint is required")
	}

	addr := mi6Addr + "/" + sessionID

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := transport.TestMI6(ctx, addr, e.clientManager.MI6KeyPath(), serverFingerprint); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("MI6 connectivity test failed: %v", err))
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("MI6 connectivity OK. Connected to %s, session %s.", mi6Addr, sessionID),
	})
}

// MI6ListKeys lists authorized keys on the MI6 server.
func (e *Executor) MI6ListKeys(args []string) *protocol.Response {
	var mi6Addr, serverFingerprint string

	_, err := parseFlagsFromArgs("mi6-list-keys", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mi6Addr, "mi6", "", "MI6 server address")
		fs.StringVar(&serverFingerprint, "mi6-server-fingerprint", "", "required SHA256 fingerprint of the MI6 server")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if mi6Addr == "" {
		if v, _ := e.store.GetDefault("mi6"); v != "" {
			mi6Addr = v
		}
		if serverFingerprint == "" {
			return protocol.ErrResponse("--mi6-server-fingerprint is required")
		}
	}
	if mi6Addr == "" {
		return protocol.ErrResponse("--mi6 is required (or set a default with 'hem set-default mi6 HOST')")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmdJSON := `{"command":"list_keys"}`
	respData, err := transport.MI6AdminCommand(ctx, mi6Addr, e.clientManager.MI6KeyPath(), serverFingerprint, cmdJSON)
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("MI6 admin command failed: %v", err))
	}

	var adminResp struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Keys    []struct {
			Fingerprint string `json:"fingerprint"`
			Type        string `json:"type"`
			Comment     string `json:"comment"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(respData, &adminResp); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing admin response: %v", err))
	}
	if adminResp.Status == "error" {
		return protocol.ErrResponse(adminResp.Message)
	}

	headers := []string{"Fingerprint", "Type", "Comment"}
	var rows [][]string
	for _, k := range adminResp.Keys {
		rows = append(rows, []string{k.Fingerprint, k.Type, k.Comment})
	}
	return protocol.OKResponse(TableResult{Headers: headers, Rows: rows})
}

// MI6AddKey adds a public key to the MI6 server's authorized_keys.
func (e *Executor) MI6AddKey(args []string) *protocol.Response {
	var mi6Addr, serverFingerprint string

	remaining, err := parseFlagsFromArgs("mi6-add-key", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mi6Addr, "mi6", "", "MI6 server address")
		fs.StringVar(&serverFingerprint, "mi6-server-fingerprint", "", "required SHA256 fingerprint of the MI6 server")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if mi6Addr == "" {
		if v, _ := e.store.GetDefault("mi6"); v != "" {
			mi6Addr = v
		}
		if serverFingerprint == "" {
			return protocol.ErrResponse("--mi6-server-fingerprint is required")
		}
	}
	if mi6Addr == "" {
		return protocol.ErrResponse("--mi6 is required (or set a default with 'hem set-default mi6 HOST')")
	}

	keyLine := strings.Join(remaining, " ")
	if keyLine == "" {
		return protocol.ErrResponse("key is required (e.g. 'hem add mi6-key \"ecdsa-sha2-nistp256 AAAA... comment\"')")
	}
	if _, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(keyLine)); err != nil || len(options) != 0 || len(strings.TrimSpace(string(rest))) != 0 || strings.ContainsAny(strings.TrimSpace(keyLine), "\r\n") {
		return protocol.ErrResponse("provide exactly one SSH public key without authorized_keys options")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmdJSON, _ := json.Marshal(map[string]string{
		"command": "add_key",
		"key":     keyLine,
	})
	respData, err := transport.MI6AdminCommand(ctx, mi6Addr, e.clientManager.MI6KeyPath(), serverFingerprint, string(cmdJSON))
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("MI6 admin command failed: %v", err))
	}

	var adminResp struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(respData, &adminResp); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing admin response: %v", err))
	}
	if adminResp.Status == "error" {
		return protocol.ErrResponse(adminResp.Message)
	}

	return protocol.OKResponse(TextResult{Message: adminResp.Message})
}

// MI6DeleteKey removes a public key from the MI6 server's authorized_keys by fingerprint.
func (e *Executor) MI6DeleteKey(args []string) *protocol.Response {
	var mi6Addr, serverFingerprint string

	remaining, err := parseFlagsFromArgs("mi6-delete-key", args, func(fs *flag.FlagSet) {
		fs.StringVar(&mi6Addr, "mi6", "", "MI6 server address")
		fs.StringVar(&serverFingerprint, "mi6-server-fingerprint", "", "required SHA256 fingerprint of the MI6 server")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if mi6Addr == "" {
		if v, _ := e.store.GetDefault("mi6"); v != "" {
			mi6Addr = v
		}
		if serverFingerprint == "" {
			return protocol.ErrResponse("--mi6-server-fingerprint is required")
		}
	}
	if mi6Addr == "" {
		return protocol.ErrResponse("--mi6 is required (or set a default with 'hem set-default mi6 HOST')")
	}

	fingerprint := ""
	if len(remaining) > 0 {
		fingerprint = remaining[0]
	}
	if fingerprint == "" {
		return protocol.ErrResponse("fingerprint is required (e.g. 'hem delete mi6-key SHA256:...')")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmdJSON, _ := json.Marshal(map[string]string{
		"command":     "delete_key",
		"fingerprint": fingerprint,
	})
	respData, err := transport.MI6AdminCommand(ctx, mi6Addr, e.clientManager.MI6KeyPath(), serverFingerprint, string(cmdJSON))
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("MI6 admin command failed: %v", err))
	}

	var adminResp struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(respData, &adminResp); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing admin response: %v", err))
	}
	if adminResp.Status == "error" {
		return protocol.ErrResponse(adminResp.Message)
	}

	return protocol.OKResponse(TextResult{Message: adminResp.Message})
}

// ScheduleSession schedules a prompt for a session at a future time.
func (e *Executor) ScheduleSession(args []string) *protocol.Response {
	var sessionID, atStr, prompt, cronExpr string
	var channelID int64
	var markReady bool

	remaining, err := parseFlagsFromArgs("schedule-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.StringVar(&atStr, "at", "", "when to send (RFC3339 or relative like +2h)")
		fs.StringVar(&prompt, "prompt", "", "prompt to send")
		fs.StringVar(&cronExpr, "cron", "", "cron expression for recurring schedules")
		fs.Int64Var(&channelID, "channel", 0, "channel ID to deliver the output to")
		fs.BoolVar(&markReady, "mark-ready", false, "mark the completed scheduled result as ready")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" && len(remaining) > 0 {
		sessionID = remaining[0]
		remaining = remaining[1:]
	}
	if sessionID == "" {
		return protocol.ErrResponse("session_id is required")
	}

	if atStr == "" {
		return protocol.ErrResponse("--at is required (e.g. --at +2h or --at 2026-03-07T15:00:00Z)")
	}

	if prompt == "" && len(remaining) > 0 {
		prompt = strings.TrimSpace(strings.Join(remaining, " "))
	}
	if prompt == "" {
		return protocol.ErrResponse("--prompt is required")
	}

	// Parse the time.
	scheduledAt, err := parseScheduleTime(atStr)
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("invalid --at value: %v", err))
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	cmdData := map[string]interface{}{
		"session_id":   sessionID,
		"prompt":       prompt,
		"scheduled_at": scheduledAt.UTC().Format(time.RFC3339),
	}
	if cronExpr != "" {
		cmdData["cron_expr"] = cronExpr
	}
	if channelID != 0 {
		cmdData["reply_channel_id"] = channelID
	}
	if markReady {
		cmdData["mark_ready"] = true
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "schedule", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result struct {
		ScheduleID  int64  `json:"schedule_id"`
		SessionID   string `json:"session_id"`
		ScheduledAt string `json:"scheduled_at"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing result: %v", err))
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Scheduled prompt for session %s at %s (schedule #%d)", result.SessionID, result.ScheduledAt, result.ScheduleID),
	})
}

// ListSchedules lists scheduled prompts for a session.
func (e *Executor) ListSchedules(args []string) *protocol.Response {
	var sessionID, status string
	var limit int

	remaining, err := parseFlagsFromArgs("list-schedules", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.StringVar(&status, "status", "", "schedule status")
		fs.IntVar(&limit, "limit", 50, "maximum schedules")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" && len(remaining) > 0 {
		sessionID = remaining[0]
	}
	if sessionID == "" {
		return protocol.ErrResponse("session_id is required")
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "list_schedules", map[string]interface{}{
		"session_id": sessionID,
		"status":     status,
		"limit":      limit,
		"offset":     0,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result ScheduleListResult
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing result: %v", err))
	}

	if len(result.Schedules) == 0 {
		return protocol.OKResponse(TextResult{Message: "No schedules found."})
	}

	var rows [][]string
	for _, s := range result.Schedules {
		truncPrompt := s.Prompt
		if len(truncPrompt) > 60 {
			truncPrompt = truncPrompt[:57] + "..."
		}
		rows = append(rows, []string{
			fmt.Sprintf("%d", s.ID),
			s.Status,
			s.ScheduledAt,
			truncPrompt,
			s.CronExpr,
			strconv.FormatBool(s.MarkReady),
		})
	}

	return protocol.OKResponse(ScheduleTableResult{
		Headers:   []string{"ID", "Status", "Scheduled At", "Prompt", "Cron", "Mark Ready"},
		Rows:      rows,
		Schedules: result.Schedules,
	})
}

// CancelSchedule cancels a pending schedule.
func (e *Executor) CancelSchedule(args []string) *protocol.Response {
	if len(args) == 0 {
		return protocol.ErrResponse("schedule_id is required")
	}

	var scheduleID int64
	if _, err := fmt.Sscanf(args[0], "%d", &scheduleID); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("invalid schedule_id: %s", args[0]))
	}

	// We need a session to find the moneypenny. For cancel, we need the schedule ID
	// but we don't know which moneypenny has it. We'll need --session-id or try all.
	var sessionID string
	if len(args) > 1 {
		// Check for --session-id flag.
		for i, a := range args {
			if a == "--session-id" && i+1 < len(args) {
				sessionID = args[i+1]
			}
		}
	}

	if sessionID == "" {
		return protocol.ErrResponse("--session-id is required for cancel schedule")
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	ctx := context.Background()
	_, err = e.sendCommand(ctx, mp, "cancel_schedule", map[string]interface{}{
		"schedule_id": scheduleID,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Schedule #%d cancelled.", scheduleID),
	})
}

// EditSchedule updates a pending schedule in place (preserving its ID). Any
// flag that is not provided retains the schedule's current value, so callers
// can change just one field. UIs typically pass all fields (prefilled from the
// current schedule).
func (e *Executor) EditSchedule(args []string) *protocol.Response {
	var sessionID, atStr, prompt, cronExpr string
	var channelID int64
	var markReady bool

	remaining, err := parseFlagsFromArgs("edit-schedule", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.StringVar(&atStr, "at", "", "when to send (RFC3339 or relative like +2h)")
		fs.StringVar(&prompt, "prompt", "", "prompt to send")
		fs.StringVar(&cronExpr, "cron", "", "cron expression for recurring schedules (empty clears)")
		fs.Int64Var(&channelID, "channel", 0, "channel ID to deliver the output to (0 clears)")
		fs.BoolVar(&markReady, "mark-ready", false, "mark the completed scheduled result as ready")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Track which flags were explicitly set so unspecified ones retain the
	// schedule's current value (and so --cron "" / --channel 0 can clear).
	setFlags := map[string]bool{}
	for _, a := range args {
		switch {
		case a == "--at" || strings.HasPrefix(a, "--at="):
			setFlags["at"] = true
		case a == "--prompt" || strings.HasPrefix(a, "--prompt="):
			setFlags["prompt"] = true
		case a == "--cron" || strings.HasPrefix(a, "--cron="):
			setFlags["cron"] = true
		case a == "--channel" || strings.HasPrefix(a, "--channel="):
			setFlags["channel"] = true
		case a == "--mark-ready" || strings.HasPrefix(a, "--mark-ready="):
			setFlags["mark-ready"] = true
		}
	}

	if len(remaining) == 0 {
		return protocol.ErrResponse("schedule_id is required")
	}
	var scheduleID int64
	if _, err := fmt.Sscanf(remaining[0], "%d", &scheduleID); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("invalid schedule_id: %s", remaining[0]))
	}
	remaining = remaining[1:]

	if sessionID == "" {
		return protocol.ErrResponse("--session-id is required for edit schedule")
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Fetch the current schedule so unspecified fields are retained.
	ctx := context.Background()
	detailResp, err := e.sendCommand(ctx, mp, "get_schedule", map[string]interface{}{
		"schedule_id": scheduleID,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	var current ScheduleInfoResult
	if err := json.Unmarshal(detailResp.Data, &current); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing schedule: %v", err))
	}
	if current.SessionID != sessionID {
		return protocol.ErrResponse(fmt.Sprintf("schedule #%d not found for session %s", scheduleID, sessionID))
	}
	if current.Status != "pending" {
		return protocol.ErrResponse(fmt.Sprintf("schedule #%d is not pending (status: %s)", scheduleID, current.Status))
	}

	// Resolve effective values.
	effPrompt := current.Prompt
	if setFlags["prompt"] {
		effPrompt = prompt
	} else if prompt == "" && len(remaining) > 0 {
		// Allow a trailing positional prompt (mirrors schedule session).
		effPrompt = strings.TrimSpace(strings.Join(remaining, " "))
		setFlags["prompt"] = true
	}
	if strings.TrimSpace(effPrompt) == "" {
		return protocol.ErrResponse("prompt cannot be empty")
	}

	var scheduledAt time.Time
	if setFlags["at"] {
		scheduledAt, err = parseScheduleTime(atStr)
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("invalid --at value: %v", err))
		}
	} else {
		scheduledAt, err = time.Parse(time.RFC3339, current.ScheduledAt)
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("invalid current scheduled_at: %v", err))
		}
	}

	effCron := current.CronExpr
	if setFlags["cron"] {
		effCron = cronExpr
	}
	effChannel := current.ReplyChannelID
	if setFlags["channel"] {
		effChannel = channelID
	}
	effMarkReady := current.MarkReady
	if setFlags["mark-ready"] {
		effMarkReady = markReady
	}

	cmdData := map[string]interface{}{
		"schedule_id":      scheduleID,
		"prompt":           effPrompt,
		"scheduled_at":     scheduledAt.UTC().Format(time.RFC3339),
		"cron_expr":        effCron,
		"reply_channel_id": effChannel,
		"mark_ready":       effMarkReady,
	}

	resp, err := e.sendCommand(ctx, mp, "update_schedule", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var out struct {
		ScheduleID  int64  `json:"schedule_id"`
		SessionID   string `json:"session_id"`
		ScheduledAt string `json:"scheduled_at"`
	}
	if err := json.Unmarshal(resp.Data, &out); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing result: %v", err))
	}

	return protocol.OKResponse(TextResult{
		Message: fmt.Sprintf("Updated schedule #%d for session %s (next run %s)", out.ScheduleID, out.SessionID, out.ScheduledAt),
	})
}

// ScheduleListResult holds the list_schedules response.
type ScheduleListResult struct {
	Schedules []ScheduleInfoResult `json:"schedules"`
}

// ScheduleInfoResult holds info about a single schedule.
type ScheduleInfoResult struct {
	ID             int64  `json:"id"`
	SessionID      string `json:"session_id"`
	Prompt         string `json:"prompt"`
	ScheduledAt    string `json:"scheduled_at"`
	Status         string `json:"status"`
	CronExpr       string `json:"cron_expr"`
	ReplyChannelID int64  `json:"reply_channel_id"`
	MarkReady      bool   `json:"mark_ready"`
	CreatedAt      string `json:"created_at"`
}

// ScheduleTableResult is returned by ListSchedules. It carries the display
// table (headers/rows, prompt truncated for readability) so the CLI renders as
// usual, plus the exact structured schedules so UIs can prefill an edit form
// with the full untruncated prompt, cron expression, and reply channel.
type ScheduleTableResult struct {
	Headers   []string             `json:"headers"`
	Rows      [][]string           `json:"rows"`
	Schedules []ScheduleInfoResult `json:"schedules"`
}

// parseScheduleTime parses a time string that can be RFC3339 or relative like "+2h", "+30m".
func parseScheduleTime(s string) (time.Time, error) {
	// Try RFC3339 first.
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}

	// Try relative time.
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "+") {
		d, err := time.ParseDuration(s[1:])
		if err == nil {
			return time.Now().UTC().Add(d), nil
		}
	}

	// Try common date/time formats (local time).
	formats := []string{
		"2006-01-02 15:04",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05",
		"15:04",
	}
	for _, f := range formats {
		if t, err := time.ParseInLocation(f, s, time.Local); err == nil {
			// For time-only, use today's date.
			if f == "15:04" {
				now := time.Now()
				t = time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, time.Local)
				if t.Before(now) {
					t = t.Add(24 * time.Hour)
				}
			}
			return t.UTC(), nil
		}
	}

	return time.Time{}, fmt.Errorf("cannot parse time %q (use RFC3339, +2h, or YYYY-MM-DD HH:MM)", s)
}

func (e *Executor) listSessionSkills(args []string) *protocol.Response {
	if len(args) != 1 {
		return protocol.ErrResponse("usage: list skill SESSION_ID")
	}
	mp, err := e.resolveSessionMoneypenny(args[0])
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := e.sendCommand(ctx, mp, "list_session_skills", envelope.SessionIDData{SessionID: args[0]})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	var skills []envelope.SkillInfo
	if err := json.Unmarshal(resp.Data, &skills); err != nil || skills == nil {
		return protocol.ErrResponse("invalid session skills response")
	}
	return protocol.OKResponse(skills)
}

// ActivitySession returns recent agent activity (thinking, tool calls) for a session.
func (e *Executor) ActivitySession(args []string) *protocol.Response {
	var sessionID string
	var todos, queue bool

	remaining, err := parseFlagsFromArgs("activity-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.BoolVar(&todos, "todos", false, "include native todos for supported working sessions")
		fs.BoolVar(&queue, "queue", false, "include pending operator messages")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp, err := e.sendCommand(ctx, mp, "get_session_activity", envelope.SessionActivityData{SessionID: sessionID, Todos: todos, Queue: queue})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Pass through the activity response.
	var result envelope.SessionActivityResponse
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing activity: %v", err))
	}

	return protocol.OKResponse(result)
}

// ---------------------------------------------------------------------------
// Subsession (subagent) commands
// ---------------------------------------------------------------------------

// CreateSubSession creates a sub-session under a parent session.
func (e *Executor) CreateSubSession(args []string) *protocol.Response {
	var mpName, sessionName, systemPrompt, pathArg, agentName, parentSessionID, modelName, effortName, contextTierName, callbackPrompt, fromID string
	var traitsSpec string
	var projectNameOrID string
	params := &sessionParams{}
	var compactionThresholdTokens int
	var yolo, async bool
	var capabilityFlags gadgetCapabilityFlags

	remaining, err := parseFlagsFromArgs("create-subsession", args, func(fs *flag.FlagSet) {
		capabilityFlags.register(fs)
		fs.StringVar(&traitsSpec, "traits", "", "comma-separated trait IDs/names (default: none)")
		fs.StringVar(&params.PonsonbiesSpec, "ponsonbies", "", "shared stores (defaults apply; :read disables publication)")
		fs.StringVar(&parentSessionID, "session-id", "", "parent session ID")
		fs.StringVar(&mpName, "m", "", "moneypenny name")
		fs.StringVar(&mpName, "moneypenny", "", "moneypenny name")
		fs.StringVar(&agentName, "agent", "", "agent to use")
		fs.StringVar(&modelName, "model", "", "model to use (e.g. sonnet, opus)")
		fs.StringVar(&effortName, "effort", "", "reasoning effort level (e.g. low, medium, high)")
		fs.StringVar(&contextTierName, "context", "", "copilot context tier: default or long_context")
		fs.StringVar(&sessionName, "name", "", "sub-session name")
		fs.StringVar(&params.Nick, "nick", "", "optional short nickname/alias for the session")
		fs.StringVar(&projectNameOrID, "project", "", "project name or ID")
		fs.Var(&params.Environment, "env", "agent environment variable NAME=VALUE (repeatable)")
		fs.StringVar(&params.CompactionMode, "compaction", "", "compaction mode: agent or custom")
		fs.IntVar(&compactionThresholdTokens, "compaction-threshold-tokens", 0, "custom compaction threshold in tokens (10000-900000)")
		fs.StringVar(&systemPrompt, "system-prompt", "", "system prompt")
		fs.BoolVar(&yolo, "yolo", false, "enable yolo mode")
		fs.StringVar(&callbackPrompt, "callback", "", "prompt to queue to parent when subagent completes")
		fs.StringVar(&pathArg, "path", "", "working directory path")
		params.workspaceFlags(fs)
		fs.BoolVar(&async, "async", false, "return immediately without waiting for response")
		fs.StringVar(&fromID, "from", "", "originating agent session ID (set automatically by gadgets)")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	params.Path = pathArg
	if err := params.validateWorkspace(args); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if flagSeenIn(args, "compaction-threshold-tokens") {
		if err := envelope.ValidateCompactionThresholdTokens(compactionThresholdTokens); err != nil {
			return protocol.ErrResponse(err.Error())
		}
		params.CompactionThresholdTokens = &compactionThresholdTokens
	}
	if projectNameOrID != "" {
		project, err := e.store.GetProject(projectNameOrID)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if project == nil {
			return protocol.ErrResponse(fmt.Sprintf("project %q not found", projectNameOrID))
		}
		params.ProjectID = project.ID
	}
	params.Nick = strings.TrimSpace(params.Nick)
	if params.Nick != "" {
		if existing, err := e.store.GetSessionByNick(params.Nick); err != nil {
			return protocol.ErrResponse(err.Error())
		} else if existing != nil {
			return protocol.ErrResponse(fmt.Sprintf("nick %q is already used by another session", params.Nick))
		}
	}

	if parentSessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("parent session_id is required")
		}
		parentSessionID = remaining[0]
		remaining = remaining[1:]
	}

	prompt := strings.TrimSpace(strings.Join(remaining, " "))
	if prompt == "" {
		return protocol.ErrResponse("prompt is required")
	}

	params.PonsonbiesExplicit = flagSeenIn(args, "ponsonbies")
	if _, err := e.resolvePonsonbies(params.PonsonbiesSpec, !params.PonsonbiesExplicit); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	traits, err := e.resolveTraits(traitsSpec)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	var traitIDs []string
	for _, trait := range traits {
		traitIDs = append(traitIDs, trait.ID)
	}
	systemPrompt += traitsSystemPrompt(traits)

	// Resolve parent session to get defaults.
	parentMP, err := e.resolveSessionMoneypenny(parentSessionID)
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parent session: %v", err))
	}

	// Default to parent's moneypenny if not specified.
	var mp *store.Moneypenny
	if mpName != "" {
		mp, err = e.store.GetMoneypenny(mpName)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if mp == nil {
			return protocol.ErrResponse(fmt.Sprintf("moneypenny %q not found", mpName))
		}
	} else {
		mp = parentMP
	}

	agentName, err = e.resolveSessionAgent(mp, agentName)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// Fetch parent session details for inheriting defaults.
	var parentYolo bool
	{
		ctx := context.Background()
		resp, err := e.sendCommand(ctx, parentMP, "get_session", map[string]interface{}{"session_id": parentSessionID})
		if err == nil {
			var parentData struct {
				Path string `json:"path"`
				Yolo bool   `json:"yolo"`
			}
			if json.Unmarshal(resp.Data, &parentData) == nil {
				if !params.NoFolder && pathArg == "" && parentData.Path != "" {
					pathArg = parentData.Path
				}
				parentYolo = parentData.Yolo
			}
		}
	}
	if !params.NoFolder && pathArg == "" {
		if v, _ := e.store.GetDefault("path"); v != "" {
			pathArg = v
		} else {
			pathArg = "."
		}
	}

	// Inherit yolo from parent if not explicitly set.
	if !flagSeenIn(args, "yolo") && parentYolo {
		yolo = true
	}

	sessionID := generateSessionID()

	if sessionName == "" {
		sessionName = prompt
		if len(sessionName) > 40 {
			sessionName = sessionName[:40]
		}
	}

	// Memory instructions are injected by the moneypenny at runtime.

	params.Agent, params.SessionName, params.Path = agentName, sessionName, pathArg
	params.SystemPrompt = systemPrompt
	if err := e.prepareSessionNick(params); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	params.Model, params.Effort, params.ContextTier = modelName, effortName, contextTierName
	params.Yolo = yolo
	params.GadgetCapabilities = capabilityFlags.apply(nil)
	e.addGadgetEnvironmentValues(&params.Environment)
	cmdData, err := buildCreateSessionData(params, sessionID, prompt)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if fromID != "" {
		cmdData["source_session_id"] = fromID
		cmdData["source_name"] = e.agentOriginLabel(fromID)
	}

	// Get parent's project.
	parentSess, _ := e.store.GetSession(parentSessionID)
	projectID := ""
	if parentSess != nil {
		projectID = parentSess.ProjectID
	}
	if params.ProjectID != "" {
		projectID = params.ProjectID
	}

	// Track as sub-session.
	if projectID != "" {
		if err := e.store.TrackSubSession(sessionID, mp.Name, parentSessionID, projectID); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("tracking sub-session: %v", err))
		}
	} else {
		if err := e.store.TrackSubSession(sessionID, mp.Name, parentSessionID); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("tracking sub-session: %v", err))
		}
	}

	// Store callback prompt if provided.
	if callbackPrompt != "" {
		if err := e.store.SetSessionCallback(sessionID, callbackPrompt); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("setting callback: %v", err))
		}
	}

	ctx := context.Background()
	_, err = e.sendCommand(ctx, mp, "create_session", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	e.invalidateMPCache(mp.Name)
	e.asyncRefreshModelCache(mp, agentName)

	if params.Nick != "" {
		if err := e.store.SetSessionNick(sessionID, params.Nick); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("persisting session nick: %v", err))
		}
	}
	if len(traitIDs) > 0 {
		if err := e.store.SetSessionTraits(sessionID, traitIDs); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("persisting session traits: %v", err))
		}
	}

	if async {
		return protocol.OKResponse(SessionCreatedResult{
			SessionID: sessionID,
			Async:     true,
		})
	}

	response, err := e.pollUntilIdle(ctx, mp, sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	_ = e.store.SetSessionReviewed(sessionID, true)

	return protocol.OKResponse(SessionCreatedResult{
		SessionID: sessionID,
		Response:  response,
	})
}

// AdoptSession makes a top-level session a sub-session of another session.
func (e *Executor) AdoptSession(args []string) *protocol.Response {
	var parentID string
	remaining, err := parseFlagsFromArgs("adopt-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&parentID, "parent", "", "parent session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if len(remaining) != 1 {
		return protocol.ErrResponse("session ID is required")
	}
	if parentID == "" {
		return protocol.ErrResponse("--parent is required")
	}
	childID := remaining[0]
	if childID == parentID {
		return protocol.ErrResponse("a session cannot be its own parent")
	}
	child, err := e.store.GetSession(childID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if child == nil {
		return protocol.ErrResponse(fmt.Sprintf("session %q not found", childID))
	}
	parent, err := e.store.GetSession(parentID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if parent == nil {
		return protocol.ErrResponse(fmt.Sprintf("parent session %q not found", parentID))
	}
	if child.MoneypennyName != parent.MoneypennyName {
		return protocol.ErrResponse("parent and child must use the same moneypenny")
	}
	for ancestor := parent; ancestor.ParentSessionID != ""; {
		if ancestor.ParentSessionID == childID {
			return protocol.ErrResponse("cannot adopt a session under its descendant")
		}
		ancestor, err = e.store.GetSession(ancestor.ParentSessionID)
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if ancestor == nil {
			break
		}
	}
	if err := e.store.SetSessionParent(childID, parentID); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(TextResult{Message: fmt.Sprintf("Session %s is now a sub-session of %s.", childID, parentID)})
}

// PromoteSession removes a session's parent relationship.
func (e *Executor) PromoteSession(args []string) *protocol.Response {
	if len(args) != 1 {
		return protocol.ErrResponse("session ID is required")
	}
	sessionID := args[0]
	sess, err := e.store.GetSession(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if sess == nil {
		return protocol.ErrResponse(fmt.Sprintf("session %q not found", sessionID))
	}
	if sess.ParentSessionID == "" {
		return protocol.ErrResponse(fmt.Sprintf("session %q is already top-level", sessionID))
	}
	if err := e.store.SetSessionParent(sessionID, ""); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(TextResult{Message: fmt.Sprintf("Session %s is now top-level.", sessionID)})
}

// ListSubSessions lists sub-sessions for a parent.
func (e *Executor) ListSubSessions(args []string) *protocol.Response {
	var parentSessionID string

	remaining, err := parseFlagsFromArgs("list-subsessions", args, func(fs *flag.FlagSet) {
		fs.StringVar(&parentSessionID, "session-id", "", "parent session ID")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if parentSessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("parent session_id is required")
		}
		parentSessionID = remaining[0]
	}

	subs, err := e.store.ListSubSessions(parentSessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	result := TableResult{
		Headers: []string{"SessionID", "Name", "Status", "Yolo", "Moneypenny", "Created"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, sub := range subs {
		mp, err := e.store.GetMoneypenny(sub.MoneypennyName)
		if err != nil || mp == nil {
			result.Rows = append(result.Rows, []string{sub.SessionID, "", "unknown", "", sub.MoneypennyName, sub.CreatedAt.UTC().Format("2006-01-02T15:04:05Z")})
			continue
		}

		var name, status, yolo string
		resp, err := e.sendCommand(ctx, mp, "get_session", map[string]interface{}{"session_id": sub.SessionID})
		if err == nil {
			var detail struct {
				Name   string `json:"name"`
				Status string `json:"status"`
				Yolo   bool   `json:"yolo"`
			}
			if json.Unmarshal(resp.Data, &detail) == nil {
				name = detail.Name
				status = detail.Status
				if detail.Yolo {
					yolo = "true"
				}
			}
		} else {
			status = "offline"
		}

		if sub.HemStatus == "completed" {
			status = status + " (completed)"
		}

		result.Rows = append(result.Rows, []string{sub.SessionID, name, status, yolo, sub.MoneypennyName, sub.CreatedAt.UTC().Format("2006-01-02T15:04:05Z")})
	}

	return protocol.OKResponse(result)
}

// ShowSubSession shows details of a sub-session (delegates to ShowSession).
func (e *Executor) ShowSubSession(args []string) *protocol.Response {
	return e.ShowSession(args)
}

// StopSubSession stops a sub-session (delegates to StopSession).
func (e *Executor) StopSubSession(args []string) *protocol.Response {
	return e.StopSession(args)
}

// DeleteSubSession deletes a sub-session.
func (e *Executor) DeleteSubSession(args []string) *protocol.Response {
	return e.DeleteSession(args)
}

// WatchSession watches a session's subagents and queues completed results to the parent.
func (e *Executor) WatchSession(args []string) *protocol.Response {
	var sessionID, timeoutStr string

	remaining, err := parseFlagsFromArgs("watch-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.StringVar(&timeoutStr, "timeout", "30m", "timeout duration")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" {
		if len(remaining) == 0 {
			return protocol.ErrResponse("session_id is required")
		}
		sessionID = remaining[0]
	}

	timeout, err := time.ParseDuration(timeoutStr)
	if err != nil {
		return protocol.ErrResponse(fmt.Sprintf("invalid timeout: %v", err))
	}

	subs, err := e.store.ListSubSessions(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if len(subs) == 0 {
		return protocol.ErrResponse("no subagents found for this session")
	}

	// Poll subagents until one completes.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var completedResults []string

	for {
		select {
		case <-ctx.Done():
			if len(completedResults) > 0 {
				return protocol.OKResponse(TextResult{
					Message: fmt.Sprintf("%d subagent(s) completed:\n%s", len(completedResults), strings.Join(completedResults, "\n---\n")),
				})
			}
			return protocol.ErrResponse("timeout waiting for subagents")
		case <-time.After(3 * time.Second):
		}

		// Re-fetch subs in case new ones were added.
		subs, err = e.store.ListSubSessions(sessionID)
		if err != nil {
			continue
		}

		allDone := true
		for _, sub := range subs {
			if sub.HemStatus == "completed" {
				continue
			}

			mp, err := e.store.GetMoneypenny(sub.MoneypennyName)
			if err != nil || mp == nil {
				continue
			}

			resp, err := e.sendCommand(ctx, mp, "get_session", map[string]interface{}{"session_id": sub.SessionID})
			if err != nil {
				continue
			}

			var detail struct {
				Status string `json:"status"`
				Name   string `json:"name"`
			}
			if json.Unmarshal(resp.Data, &detail) != nil {
				continue
			}

			if detail.Status == "working" {
				allDone = false
				continue
			}

			// Sub-session is idle — it completed. Get its last response.
			convResp, err := e.sendCommand(ctx, mp, "get_session_conversation", map[string]interface{}{"session_id": sub.SessionID})
			if err != nil {
				continue
			}

			var turns []ConversationTurn
			if len(convResp.Data) > 0 && convResp.Data[0] == '[' {
				json.Unmarshal(convResp.Data, &turns)
			} else {
				var convData struct {
					Conversation []ConversationTurn `json:"conversation"`
				}
				json.Unmarshal(convResp.Data, &convData)
				turns = convData.Conversation
			}

			var lastResponse string
			for i := len(turns) - 1; i >= 0; i-- {
				if isAgentResponseRole(turns[i].Role) {
					lastResponse = turns[i].Content
					break
				}
			}

			// Use agent name if available, fall back to session ID.
			subLabel := detail.Name
			if subLabel == "" {
				subLabel = sub.SessionID
			}

			// Mark sub as completed.
			_ = e.store.SetSessionHemStatus(sub.SessionID, "completed")

			// Queue result to parent session as a callback (rendered distinctly
			// from a normal user message).
			parentMP, err := e.resolveSessionMoneypenny(sessionID)
			if err == nil {
				var body string
				if sub.CallbackPrompt != "" {
					body = fmt.Sprintf("<callback>%s</callback>\n<response>\n%s\n</response>", sub.CallbackPrompt, lastResponse)
				} else {
					body = lastResponse
				}
				queuePrompt := fmt.Sprintf("↩️ Callback from %s:\n\n%s", subLabel, body)
				_, _ = e.sendCommand(ctx, parentMP, "queue_prompt", map[string]interface{}{
					"session_id": sessionID,
					"prompt":     queuePrompt,
					"source":     "callback",
				})
			}

			completedResults = append(completedResults, fmt.Sprintf("%s: %s", subLabel, truncate(lastResponse, 200)))
		}

		if allDone {
			if len(completedResults) == 0 {
				return protocol.OKResponse(TextResult{Message: "All subagents already completed."})
			}
			return protocol.OKResponse(TextResult{
				Message: fmt.Sprintf("%d subagent(s) completed:\n%s", len(completedResults), strings.Join(completedResults, "\n---\n")),
			})
		}
	}
}

type watchLeaseArgs struct {
	watchID, connectionID, sessionID string
	epoch                            uint64
}

func parseWatchLeaseArgs(name string, args []string) (watchLeaseArgs, error) {
	var out watchLeaseArgs
	var epoch string
	remaining, err := parseFlagsFromArgs(name, args, func(fs *flag.FlagSet) {
		fs.StringVar(&out.watchID, "watch-id", "", "watch identity")
		fs.StringVar(&out.connectionID, "connection-id", "", "connection identity")
		fs.StringVar(&out.sessionID, "session-id", "", "session identity")
		fs.StringVar(&epoch, "epoch", "", "connection epoch")
	})
	if err != nil {
		return out, err
	}
	if out.sessionID == "" && len(remaining) > 0 {
		out.sessionID = remaining[0]
	}
	if out.watchID == "" || out.connectionID == "" || out.sessionID == "" || epoch == "" {
		return out, fmt.Errorf("watch-id, connection-id, session-id, and epoch are required")
	}
	n, err := strconv.ParseUint(epoch, 10, 64)
	if err != nil || n == 0 {
		return out, fmt.Errorf("invalid epoch")
	}
	out.epoch = n
	return out, nil
}

func (e *Executor) OpenWatchLease(args []string) *protocol.Response {
	a, err := parseWatchLeaseArgs("watch-lease", args)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if e.store == nil {
		return protocol.ErrResponse("store unavailable")
	}
	sess, err := e.store.GetSession(a.sessionID)
	if err != nil || sess == nil {
		return protocol.ErrResponse("session not found")
	}
	lease, first, err := e.watchManager.OpenLease(a.watchID, a.connectionID, a.epoch, a.sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if first {
		upstream, ok := e.watchManager.Aggregate(a.sessionID)
		if !ok {
			e.watchManager.CloseLease(a.watchID, a.connectionID, a.epoch)
			return protocol.ErrResponse("opening watch: aggregate unavailable")
		}
		mp, mpErr := e.store.GetMoneypenny(sess.MoneypennyName)
		if mpErr != nil || mp == nil {
			e.watchManager.CloseLease(a.watchID, a.connectionID, a.epoch)
			return protocol.ErrResponse(fmt.Sprintf("moneypenny unavailable: %v", mpErr))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, mpErr = e.sendCommand(ctx, mp, "watch_session", map[string]interface{}{
			"watch_id": upstream.WatchID, "connection_id": upstream.ConnectionID, "epoch": upstream.Epoch, "session_id": upstream.SessionID,
		})
		cancel()
		if mpErr != nil {
			e.watchManager.CloseLease(a.watchID, a.connectionID, a.epoch)
			return protocol.ErrResponse(fmt.Sprintf("starting moneypenny watch: %v", mpErr))
		}
	}
	return protocol.OKResponse(lease)
}

func (e *Executor) RenewWatchLease(args []string) *protocol.Response {
	a, err := parseWatchLeaseArgs("renew-watch", args)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	lease, err := e.watchManager.RenewLease(a.watchID, a.connectionID, a.epoch)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	if e.store != nil {
		sess, getErr := e.store.GetSession(lease.SessionID)
		if getErr != nil || sess == nil {
			return protocol.ErrResponse("session not found")
		}
		mp, mpErr := e.store.GetMoneypenny(sess.MoneypennyName)
		if mpErr != nil || mp == nil {
			return protocol.ErrResponse(fmt.Sprintf("moneypenny unavailable: %v", mpErr))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		upstream, ok := e.watchManager.Aggregate(lease.SessionID)
		if !ok {
			cancel()
			return protocol.ErrResponse("renewing watch: aggregate unavailable")
		}
		_, mpErr = e.sendCommand(ctx, mp, "renew_watch", map[string]interface{}{
			"watch_id": upstream.WatchID, "connection_id": upstream.ConnectionID, "epoch": upstream.Epoch, "session_id": upstream.SessionID,
		})
		cancel()
		if mpErr != nil {
			return protocol.ErrResponse(fmt.Sprintf("renewing moneypenny watch: %v", mpErr))
		}
	}
	return protocol.OKResponse(lease)
}

func (e *Executor) CloseWatchLease(args []string) *protocol.Response {
	a, err := parseWatchLeaseArgs("unwatch-watch", args)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	sessionID, last, upstream := e.watchManager.CloseLease(a.watchID, a.connectionID, a.epoch)
	if sessionID == "" {
		return protocol.OKResponse(map[string]interface{}{"closed": false})
	}
	if last && e.store != nil {
		sess, getErr := e.store.GetSession(sessionID)
		if getErr != nil || sess == nil {
			return protocol.ErrResponse("session not found")
		}
		mp, mpErr := e.store.GetMoneypenny(sess.MoneypennyName)
		if mpErr != nil || mp == nil {
			return protocol.ErrResponse(fmt.Sprintf("moneypenny unavailable: %v", mpErr))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, mpErr = e.sendCommand(ctx, mp, "unwatch_session", map[string]interface{}{
			"watch_id": upstream.WatchID, "connection_id": upstream.ConnectionID, "epoch": upstream.Epoch, "session_id": sessionID,
		}); mpErr != nil {
			return protocol.ErrResponse(fmt.Sprintf("stopping moneypenny watch: %v", mpErr))
		}
	}
	return protocol.OKResponse(map[string]interface{}{"closed": true, "last": last, "session_id": sessionID})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// CommitSession stages all changes and commits in a session's working directory.
func (e *Executor) CommitSession(args []string) *protocol.Response {
	var sessionID, message string
	var amend, noEdit bool
	var files stringListFlag

	remaining, err := parseFlagsFromArgs("commit-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.StringVar(&message, "m", "", "commit message")
		fs.BoolVar(&amend, "amend", false, "amend last commit")
		fs.BoolVar(&noEdit, "no-edit", false, "reuse the previous commit message (implies --amend)")
		fs.Var(&files, "file", "restrict the commit to this path (repeatable); default stages all changes")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	// --no-edit reuses the prior message, so it only makes sense as an amend.
	if noEdit {
		amend = true
	}

	if sessionID == "" && len(remaining) > 0 {
		sessionID = remaining[0]
		remaining = remaining[1:]
	}
	if sessionID == "" {
		return protocol.ErrResponse("session_id is required")
	}
	if message == "" && len(remaining) > 0 {
		message = strings.Join(remaining, " ")
	}
	if message == "" && !(amend && noEdit) {
		return protocol.ErrResponse("-m (commit message) is required")
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	ctx := context.Background()
	cmdData := map[string]interface{}{
		"session_id": sessionID,
		"message":    message,
		"amend":      amend,
		"no_edit":    noEdit,
	}
	if len(files) > 0 {
		cmdData["files"] = []string(files)
	}
	resp, err := e.sendCommand(ctx, mp, "git_commit", cmdData)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing result: %v", err))
	}

	return protocol.OKResponse(TextResult{Message: result.Output})
}

// BranchSession creates and switches to a new git branch in a session's working directory.
func (e *Executor) BranchSession(args []string) *protocol.Response {
	var sessionID, branchName string

	remaining, err := parseFlagsFromArgs("branch-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.StringVar(&branchName, "name", "", "branch name")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" && len(remaining) > 0 {
		sessionID = remaining[0]
		remaining = remaining[1:]
	}
	if sessionID == "" {
		return protocol.ErrResponse("session_id is required")
	}
	if branchName == "" && len(remaining) > 0 {
		branchName = remaining[0]
	}
	if branchName == "" {
		return protocol.ErrResponse("--name (branch name) is required")
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "git_branch", map[string]interface{}{
		"session_id":  sessionID,
		"branch_name": branchName,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing result: %v", err))
	}

	return protocol.OKResponse(TextResult{Message: result.Output})
}

// PushSession pushes the current branch to origin in a session's working directory.
func (e *Executor) PushSession(args []string) *protocol.Response {
	var sessionID string
	var force bool

	remaining, err := parseFlagsFromArgs("push-session", args, func(fs *flag.FlagSet) {
		fs.StringVar(&sessionID, "session-id", "", "session ID")
		fs.BoolVar(&force, "force", false, "force push")
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	if sessionID == "" && len(remaining) > 0 {
		sessionID = remaining[0]
	}
	if sessionID == "" {
		return protocol.ErrResponse("session_id is required")
	}

	mp, err := e.resolveSessionMoneypenny(sessionID)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	ctx := context.Background()
	resp, err := e.sendCommand(ctx, mp, "git_push", map[string]interface{}{
		"session_id": sessionID,
		"force":      force,
	})
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}

	var result struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return protocol.ErrResponse(fmt.Sprintf("parsing result: %v", err))
	}

	return protocol.OKResponse(TextResult{Message: result.Output})
}
