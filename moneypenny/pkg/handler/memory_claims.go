package handler

import (
	"james/moneypenny/pkg/envelope"
	"james/moneypenny/pkg/memory"
)

func (h *Handler) readMemoryClaims(cmd *envelope.Command) *envelope.Response {
	var data struct {
		SessionID string       `json:"session_id"`
		ID        string       `json:"id,omitempty"`
		Query     memory.Query `json:"query,omitempty"`
	}
	if err := decodeGadget(cmd.Data, &data); err != nil || !sessionIDPattern.MatchString(data.SessionID) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "a valid session_id and claim request are required")
	}
	sess, err := h.store.GetSession(data.SessionID)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "could not load session")
	}
	if sess == nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrSessionNotFound, "session not found")
	}
	root := h.memoryDir(data.SessionID)
	if root == "" {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "no session directory available")
	}
	if cmd.Method == "get_memory_claim" {
		claim, err := memory.GetClaim(root, data.ID)
		if err != nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
		}
		if claim == nil {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "memory claim not found")
		}
		return envelope.SuccessResponse(cmd.RequestID, claim)
	}
	page, err := memory.QueryClaims(root, data.Query)
	if err != nil {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	return envelope.SuccessResponse(cmd.RequestID, page)
}
