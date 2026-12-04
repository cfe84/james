package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

var errOpenCodeSessionMissing = errors.New("opencode session metadata not found")

func configureOpenCodeCLI(ctx context.Context, params *RunParams, binary string, env []string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	v2, err := openCodeCLIIsV2(ctx, binary, params.Path, env)
	if err != nil {
		return err
	}
	if v2 && params.Effort != "" && params.Model == "" {
		return errors.New("OpenCode v2 needs an explicit model to select a reasoning effort")
	}
	params.openCodeV2 = v2
	return nil
}

func openCodeCLIIsV2(ctx context.Context, binary, dir string, env []string) (bool, error) {
	output, _, err := openCodeMetadataCommand(ctx, binary, dir, env, "--version")
	if err != nil {
		return false, fmt.Errorf("detect OpenCode CLI version: %w", err)
	}
	version := strings.TrimPrefix(strings.TrimSpace(output), "opencode ")
	version = strings.TrimPrefix(version, "v")
	major, _, ok := strings.Cut(version, ".")
	if !ok || (major != "1" && major != "2") {
		return false, errors.New("unsupported OpenCode CLI version (expected v1 or v2)")
	}
	return major == "2", nil
}

func openCodeMetadataCommand(ctx context.Context, binary, dir string, env []string, args ...string) (string, string, error) {
	cmd := agentCommand(ctx, binary, args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.WaitDelay = time.Second
	const limit = 64 << 10
	out, stderr := newBoundedBuffer(limit), newBoundedBuffer(4096)
	cmd.Stdout, cmd.Stderr = out, stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	if out.Len() >= limit {
		return "", "", errors.New("OpenCode metadata response exceeds limit")
	}
	return out.String(), stderr.String(), err
}

// openCodeSessionDirectory reads the directory bound to an existing OpenCode
// session. Resuming from another directory can leave its event stream silent.
func openCodeSessionDirectory(ctx context.Context, binary, sessionID, workingDir string, env []string, v2 bool) (string, error) {
	if !strings.HasPrefix(sessionID, "ses_") {
		return "", errors.New("invalid opencode session ID")
	}
	for _, ch := range sessionID {
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-') {
			return "", errors.New("invalid opencode session ID")
		}
	}

	args := []string{"db", fmt.Sprintf("select directory from session where id = '%s'", sessionID), "--format", "json"}
	if v2 {
		args = []string{"api", "session.get", "--param", "sessionID=" + sessionID}
	}
	output, stderr, err := openCodeMetadataCommand(ctx, binary, workingDir, env, args...)
	if err != nil {
		if v2 && strings.TrimSpace(stderr) == "HTTP 404 Not Found" {
			var failure struct {
				Tag string `json:"_tag"`
				ID  string `json:"sessionID"`
			}
			if json.Unmarshal([]byte(output), &failure) == nil && failure.Tag == "SessionNotFoundError" && failure.ID == sessionID {
				return "", errOpenCodeSessionMissing
			}
		}
		return "", fmt.Errorf("query OpenCode session metadata via %s: %w", args[0], err)
	}
	if v2 {
		var reply struct {
			Data struct {
				ID       string `json:"id"`
				Location struct {
					Directory string `json:"directory"`
				} `json:"location"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(output), &reply) != nil || reply.Data.ID != sessionID || !filepath.IsAbs(reply.Data.Location.Directory) {
			return "", errors.New("invalid OpenCode v2 session location")
		}
		return filepath.Clean(reply.Data.Location.Directory), nil
	}
	var sessions []struct {
		Directory string `json:"directory"`
	}
	if err := json.Unmarshal([]byte(output), &sessions); err != nil {
		return "", fmt.Errorf("decode opencode session metadata: %w", err)
	}
	if len(sessions) == 0 {
		return "", errOpenCodeSessionMissing
	}
	if len(sessions) != 1 || !filepath.IsAbs(sessions[0].Directory) {
		return "", errors.New("invalid opencode session directory")
	}
	return filepath.Clean(sessions[0].Directory), nil
}
