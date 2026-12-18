package agent

import (
	"fmt"
	"strings"
)

const (
	CopilotAuthentication = "authentication"
	CopilotSessionInUse   = "session_in_use"
	CopilotSessionMissing = "session_not_found"
)

// CopilotFailure carries a classified cause without including provider output.
type CopilotFailure struct {
	Cause    error
	Category string
}

func (e *CopilotFailure) Error() string {
	return fmt.Sprintf("copilot run failed: %v (category=%s)", e.Cause, e.Category)
}

func (e *CopilotFailure) Unwrap() error { return e.Cause }

func classifyCopilotFailure(code, message string) string {
	switch strings.ToLower(code) {
	case "sessioninuseerror", "session_in_use":
		return CopilotSessionInUse
	case "authenticationerror", "notloggedinerror", "authentication_required", "not_authenticated":
		return CopilotAuthentication
	case "sessionnotfounderror", "session_not_found":
		return CopilotSessionMissing
	}
	text := strings.ToLower(message)
	switch {
	case strings.Contains(text, "sessioninuseerror"), strings.Contains(text, "resuming would interleave"),
		strings.Contains(text, "session is already in use"), strings.Contains(text, "session is already open"):
		return CopilotSessionInUse
	case strings.Contains(text, "notloggedinerror"), strings.Contains(text, "not logged in"),
		strings.Contains(text, "not authenticated"), strings.Contains(text, "please log in"),
		strings.Contains(text, "please sign in"), strings.Contains(text, "login required"),
		strings.Contains(text, "authenticate with /login"), isCopilotTokenRejection(text):
		return CopilotAuthentication
	case strings.Contains(text, "no conversation found with session id"),
		strings.Contains(text, "no session, task, or name matched"), strings.Contains(text, "session not found"):
		return CopilotSessionMissing
	}
	return ""
}

func isCopilotTokenRejection(lowerText string) bool {
	return strings.Contains(lowerText, "authentication token found but could not be validated") ||
		strings.Contains(lowerText, "github returned: bad credentials")
}

func copilotSessionError(data map[string]any) string {
	detail, _ := data["error"].(map[string]any)
	for _, fields := range []map[string]any{data, detail} {
		for _, key := range []string{"errorType", "errorCode", "name", "code", "type"} {
			if code, ok := fields[key].(string); ok {
				if category := classifyCopilotFailure(code, ""); category != "" {
					return category
				}
			}
		}
		if message, ok := fields["message"].(string); ok {
			if category := classifyCopilotFailure("", message); category != "" {
				return category
			}
		}
	}
	return ""
}
