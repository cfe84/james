package handler

import (
	"errors"
	"strings"

	"james/moneypenny/pkg/envelope"
	"james/moneypenny/pkg/store"
)

func (h *Handler) mutateQueuedPrompt(cmd *envelope.Command) *envelope.Response {
	var data envelope.QueuedMessageMutation
	if err := decodeGadget(cmd.Data, &data); err != nil || data.SessionID == "" || data.ID < 1 {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "session ID and positive queued message ID are required")
	}
	var err error
	if cmd.Method == "edit_queued_prompt" {
		if len(data.Prompt) > store.MaxQueuedEditBytes || strings.TrimSpace(data.Prompt) == "" {
			return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, "message must be nonempty and at most 16 KiB")
		}
		err = h.store.EditQueuedPrompt(data.SessionID, data.ID, data.Prompt)
	} else {
		err = h.store.CancelQueuedPrompt(data.SessionID, data.ID)
	}
	if errors.Is(err, store.ErrQueuedPromptUnavailable) {
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInvalidRequest, err.Error())
	}
	if err != nil {
		h.errorLog("could not change queued message: session=%s error=%v", data.SessionID, err)
		return envelope.ErrorResponse(cmd.RequestID, envelope.ErrInternalError, "could not change queued message")
	}
	h.notifyQueueChanged(data.SessionID)
	return envelope.SuccessResponse(cmd.RequestID, nil)
}

func (h *Handler) notifyQueueChanged(sessionID string) {
	if h.notifyWriter != nil {
		_ = h.notifyWriter.SendAsync(envelope.EventChatQueue, sessionID, struct{}{})
	}
}
