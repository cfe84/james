package commands

import (
	"context"
	"strconv"
	"time"

	"james/hem/pkg/protocol"
	"james/moneypenny/pkg/envelope"
)

func (e *Executor) mutateQueuedMessage(verb string, args []string) *protocol.Response {
	wantArgs := 2
	if verb == "edit" {
		wantArgs++
	}
	if len(args) != wantArgs {
		return protocol.ErrResponse("usage: edit queued-message SESSION_ID ID TEXT or cancel queued-message SESSION_ID ID")
	}
	id, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || id < 1 {
		return protocol.ErrResponse("invalid queued message ID")
	}
	mp, err := e.resolveSessionMoneypenny(args[0])
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	data := envelope.QueuedMessageMutation{SessionID: args[0], ID: id}
	if verb == "edit" {
		data.Prompt = args[2]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := e.sendCommand(ctx, mp, verb+"_queued_prompt", data); err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(nil)
}
