package commands

import (
	"context"
	"encoding/json"
	"flag"
	"time"

	"james/hem/pkg/protocol"
	"james/moneypenny/pkg/memory"
)

func (e *Executor) readMemoryClaims(verb string, args []string) *protocol.Response {
	method := "get_memory_claim"
	data := map[string]any{}
	if verb == "list" {
		method = "query_memory_claims"
		var query memory.Query
		var stale bool
		remaining, err := parseFlagsFromArgs("list-memory-claim", args, func(fs *flag.FlagSet) {
			fs.StringVar(&query.Text, "text", "", "match claim text")
			fs.StringVar(&query.Path, "path", "", "scope to a topic")
			fs.StringVar(&query.Cursor, "cursor", "", "continue a previous page")
			fs.BoolVar(&stale, "stale", false, "show only claims due for review")
		})
		if err != nil {
			return protocol.ErrResponse(err.Error())
		}
		if stale {
			query.Stale = &stale
		}
		data["query"] = query
		args = remaining
		if len(args) != 1 {
			return protocol.ErrResponse("usage: list memory-claim SESSION_ID [--text TEXT] [--path TOPIC] [--stale] [--cursor TOKEN]")
		}
	} else {
		if len(args) != 2 {
			return protocol.ErrResponse("usage: show memory-claim SESSION_ID CLAIM_ID")
		}
		data["id"] = args[1]
	}
	mp, err := e.resolveSessionMoneypenny(args[0])
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	data["session_id"] = args[0]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := e.sendCommand(ctx, mp, method, data)
	if err != nil {
		return protocol.ErrResponse(err.Error())
	}
	return protocol.OKResponse(json.RawMessage(resp.Data))
}
