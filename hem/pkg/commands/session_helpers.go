package commands

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"james/hem/pkg/store"
	"james/moneypenny/pkg/envelope"
)

// sessionParams holds the parameters for creating or continuing a session.
type sessionParams struct {
	MoneypennyName            string
	SessionName               string
	SystemPrompt              string
	Path                      string
	NoFolder                  bool
	WorktreeFolder            string
	WorktreeBranch            string
	Agent                     string
	Model                     string
	Effort                    string
	ContextTier               string
	ProjectID                 string
	Yolo                      bool
	Async                     bool
	CompactionMode            string // "agent" or "custom" (empty = moneypenny default)
	CompactionThresholdTokens *int   // persisted custom-compaction token threshold
	TraitsSpec                string // comma-separated trait IDs/names; resolved to TraitIDs
	TraitIDs                  []string
	PonsonbiesSpec            string
	PonsonbiesExplicit        bool
	Nick                      string // optional short nickname/alias for the session
	Environment               environmentValues
	GadgetCapabilities        *envelope.GadgetCapabilities
}

func (e *Executor) prepareSessionNick(params *sessionParams) error {
	params.Nick = strings.TrimSpace(params.Nick)
	if params.Nick == "" {
		return nil
	}
	existing, err := e.store.GetSessionByNick(params.Nick)
	if err != nil {
		return err
	}
	if existing != nil {
		return fmt.Errorf("nick %q is already used by another session", params.Nick)
	}
	params.SystemPrompt = applyNickBlock(params.SystemPrompt, params.Nick)
	return nil
}

var environmentVariableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type environmentValues []string

func (v *environmentValues) String() string {
	return strings.Join(*v, ",")
}

func (v *environmentValues) Set(value string) error {
	*v = append(*v, strings.Split(value, "\n")...)
	return nil
}

func (v environmentValues) Map() (map[string]string, error) {
	environment := make(map[string]string, len(v))
	for _, item := range v {
		if item == "" {
			continue
		}
		name, value, ok := strings.Cut(item, "=")
		if !ok || !environmentVariableName.MatchString(name) {
			return nil, fmt.Errorf("--env must use NAME=VALUE with a valid environment variable name")
		}
		if strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("--env %q contains a NUL byte", name)
		}
		environment[name] = value
	}
	return environment, nil
}

// Agent environment excludes operator-only gadget routing metadata.
func (e *Executor) addGadgetEnvironment(environment map[string]string) map[string]string {
	result := make(map[string]string, len(environment))
	for key, value := range environment {
		if !strings.HasPrefix(key, "JAMES_HEM_") {
			result[key] = value
		}
	}
	return result
}

func (e *Executor) addGadgetEnvironmentValues(values *environmentValues) {
	filtered := make(environmentValues, 0, len(*values))
	for _, value := range *values {
		if !strings.HasPrefix(value, "JAMES_HEM_") {
			filtered = append(filtered, value)
		}
	}
	*values = filtered
}

func (e *Executor) gadgetRoute() map[string]string {
	if e.MI6Control != "" {
		return map[string]string{"JAMES_HEM_ADDRESS": e.MI6Control, "JAMES_HEM_FINGERPRINT": e.MI6ServerFingerprint}
	}
	if e.HemSocket != "" {
		return map[string]string{"JAMES_HEM_SOCKET": e.HemSocket}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return map[string]string{"JAMES_HEM_SOCKET": filepath.Join(home, ".config", "james", "hem", "hem.sock")}
}

// resolveMoneypennyForSession resolves the moneypenny to use for a session.
// If mpName is provided, it looks it up. Otherwise, it returns the default moneypenny.
func (e *Executor) resolveMoneypennyForSession(mpName string) (*store.Moneypenny, error) {
	if mpName != "" {
		mp, err := e.store.GetMoneypenny(mpName)
		if err != nil {
			return nil, err
		}
		if mp == nil {
			return nil, fmt.Errorf("moneypenny %q not found", mpName)
		}
		return mp, nil
	}

	mp, err := e.store.GetDefaultMoneypenny()
	if err != nil {
		return nil, err
	}
	if mp == nil {
		return nil, fmt.Errorf("no moneypenny specified and no default set")
	}
	return mp, nil
}

// applyProjectDefaults applies project defaults to session parameters if they're not already set.
func (e *Executor) applyProjectDefaults(params *sessionParams, projectNameOrID string) error {
	if projectNameOrID == "" {
		return nil
	}

	proj, err := e.store.GetProject(projectNameOrID)
	if err != nil {
		return err
	}
	if proj == nil {
		return fmt.Errorf("project %q not found", projectNameOrID)
	}

	params.ProjectID = proj.ID

	if params.MoneypennyName == "" && proj.Moneypenny != "" {
		params.MoneypennyName = proj.Moneypenny
	}
	if params.Agent == "" && proj.DefaultAgent != "" {
		params.Agent = proj.DefaultAgent
	}
	if params.Path == "" && proj.Paths != "[]" && proj.Paths != "" {
		// Use the first path from the JSON array.
		var paths []string
		if json.Unmarshal([]byte(proj.Paths), &paths) == nil && len(paths) > 0 {
			params.Path = paths[0]
		}
	}
	if params.SystemPrompt == "" && proj.DefaultSystemPrompt != "" {
		params.SystemPrompt = proj.DefaultSystemPrompt
	}

	return nil
}

func (e *Executor) resolveSessionAgent(mp *store.Moneypenny, requested string) (string, error) {
	if requested != "" {
		return requested, nil
	}
	configured, err := e.store.GetDefault("agent")
	if err != nil || configured != "" {
		return configured, err
	}
	resp, err := e.sendCommand(context.Background(), mp, "check_agents", nil)
	if err != nil {
		return "", fmt.Errorf("checking installed agents on %q: %w", mp.Name, err)
	}
	var available envelope.CheckAgentsResponse
	if err := json.Unmarshal(resp.Data, &available); err != nil {
		return "", fmt.Errorf("decoding installed agents on %q: %w", mp.Name, err)
	}
	if available.Agents == nil {
		return "", fmt.Errorf("missing agent availability from %q", mp.Name)
	}
	for _, preferred := range []string{"copilot", "claude", "opencode"} {
		for _, candidate := range available.Agents {
			if candidate.Name == preferred && candidate.Found {
				return preferred, nil
			}
		}
	}
	return "", fmt.Errorf("no supported agent installed on %q (checked Copilot, Claude, and OpenCode)", mp.Name)
}

func (e *Executor) applyDefaultPath(params *sessionParams) {
	if params.Path == "" {
		if v, _ := e.store.GetDefault("path"); v != "" {
			params.Path = v
		} else {
			params.Path = "."
		}
	}
}

// generateSessionName generates a session name from the prompt if none is provided.
func generateSessionName(prompt, providedName string) string {
	if providedName != "" {
		return providedName
	}
	name := prompt
	if len(name) > 40 {
		name = name[:40]
	}
	return name
}

func (params *sessionParams) workspaceFlags(fs *flag.FlagSet) {
	fs.BoolVar(&params.NoFolder, "no-folder", false, "create a session-owned scratch folder")
	fs.StringVar(&params.WorktreeFolder, "worktree-folder", "", "create a sibling Git worktree with this folder name")
	fs.StringVar(&params.WorktreeBranch, "worktree-branch", "", "new branch for the Git worktree")
}

func (params *sessionParams) validateWorkspace(args []string) error {
	if end := slices.Index(args, "--"); end >= 0 {
		args = args[:end]
	}
	worktree := flagSeenIn(args, "worktree-folder") || flagSeenIn(args, "worktree-branch")
	if params.NoFolder && (flagSeenIn(args, "path") || worktree) {
		return fmt.Errorf("--no-folder cannot be combined with --path or worktree flags")
	}
	if worktree && (params.Path == "" || !flagSeenIn(args, "path") || params.WorktreeFolder == "" || params.WorktreeBranch == "") {
		return fmt.Errorf("Git worktree requires --path, --worktree-folder and --worktree-branch")
	}
	return nil
}

// buildCreateSessionData builds the command data map for create_session.
func buildCreateSessionData(params *sessionParams, sessionID, prompt string) (map[string]interface{}, error) {
	cmdData := map[string]interface{}{
		"agent":      params.Agent,
		"session_id": sessionID,
		"name":       params.SessionName,
		"prompt":     prompt,
		"path":       params.Path,
	}
	if params.NoFolder {
		cmdData["path"] = ""
		cmdData["no_folder"] = true
	} else if params.WorktreeFolder != "" {
		cmdData["path"] = ""
		cmdData["worktree"] = envelope.WorktreeData{Repository: params.Path, Folder: params.WorktreeFolder, Branch: params.WorktreeBranch}
	}
	if params.SystemPrompt != "" {
		cmdData["system_prompt"] = params.SystemPrompt
	}
	if params.PonsonbiesExplicit {
		cmdData["ponsonby_selection"] = params.PonsonbiesSpec
	}
	if params.GadgetCapabilities != nil {
		cmdData["gadget_capabilities"] = params.GadgetCapabilities
	}
	if params.Model != "" {
		cmdData["model"] = params.Model
	}
	if params.Effort != "" {
		cmdData["effort"] = params.Effort
	}
	if params.ContextTier != "" {
		cmdData["context_tier"] = params.ContextTier
	}
	if params.Yolo {
		cmdData["yolo"] = true
	}
	if params.CompactionMode != "" {
		cmdData["compaction_mode"] = params.CompactionMode
	}
	if params.CompactionThresholdTokens != nil {
		cmdData["compaction_threshold_tokens"] = *params.CompactionThresholdTokens
	}
	if len(params.Environment) > 0 {
		environment, err := params.Environment.Map()
		if err != nil {
			return nil, err
		}
		cmdData["environment"] = environment
	}
	return cmdData, nil
}

// validatePrompt validates that a prompt is provided and non-empty.
func validatePrompt(remaining []string) (string, error) {
	prompt := strings.TrimSpace(strings.Join(remaining, " "))
	if prompt == "" {
		return "", fmt.Errorf("prompt is required (pass as trailing arguments)")
	}
	return prompt, nil
}
