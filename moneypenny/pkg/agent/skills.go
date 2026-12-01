package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"james/moneypenny/pkg/envelope"
)

var skillNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

// ListCopilotProjectSkills returns enabled project skill metadata, not skill bodies or paths.
func ListCopilotProjectSkills(ctx context.Context, dir string, env map[string]string) ([]envelope.SkillInfo, error) {
	binary, err := FindAgent("copilot")
	if err != nil {
		return nil, errors.New("Copilot executable not found")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := agentCommand(ctx, binary, "skill", "list", "--json")
	cmd.Dir = dir
	cmd.Env = PrependToPath(withEnvironment(os.Environ(), env), filepath.Dir(binary))
	const maxOutput = 256 << 10
	out := newBoundedBuffer(maxOutput)
	cmd.Stdout = out
	cmd.WaitDelay = 500 * time.Millisecond
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("Copilot skill discovery: %w", ctx.Err())
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("Copilot skill list --json failed (exit %d)", exit.ExitCode())
		}
		return nil, errors.New("could not run Copilot skill list --json in the session directory")
	}
	if out.Len() >= maxOutput {
		return nil, errors.New("Copilot skill catalog exceeds the response limit")
	}
	return parseCopilotProjectSkills(out.Bytes())
}

func parseCopilotProjectSkills(raw []byte) ([]envelope.SkillInfo, error) {
	var catalog []struct {
		envelope.SkillInfo
		Source  string `json:"source"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil || catalog == nil {
		return nil, errors.New("Copilot returned an invalid skill catalog")
	}
	skills := make([]envelope.SkillInfo, 0)
	for _, entry := range catalog {
		if entry.Source == "project" && entry.Enabled && skillNamePattern.MatchString(entry.Name) {
			skills = append(skills, entry.SkillInfo)
		}
	}
	return skills, nil
}
