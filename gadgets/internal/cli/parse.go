package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

func command(args []string) (string, []string, error) {
	if len(args) == 0 {
		return "", nil, errors.New("expected a command; run gadgets help")
	}
	if args[0] == "notify" {
		return "notify", args[1:], nil
	}
	if args[0] == "hem" {
		return "hem.command", args[1:], nil
	}
	if args[0] == "run-and-callback" {
		return "run.start", args[1:], nil
	}
	if len(args) < 2 {
		return "", nil, errors.New("expected a subcommand; run gadgets help")
	}
	method := args[0] + "." + args[1]
	switch method {
	case "conversation.read", "conversation.search",
		"memory.get", "memory.list", "memory.search", "memory.set", "memory.batch", "memory.delete", "memory.revisions",
		"channels.providers", "channels.search", "channels.list", "channels.create", "channels.set", "channels.enable", "channels.disable", "channels.delete",
		"ponsonby.list", "ponsonby.ask", "ponsonby.result",
		"memory.query", "memory.claim-set", "memory.claim-get", "memory.claim-delete",
		"agents.list", "agents.message", "agents.create", "subagents.list", "subagents.create", "subagents.message",
		"subagents.edit", "subagents.complete", "subagents.stop", "subagents.delete",
		"traits.list", "traits.get", "traits.edit", "sessions.edit", "moneypenny.list", "moneypenny.logs", "artifacts.publish",
		"artifacts.update", "artifacts.delete", "artifacts.list", "artifacts.download", "questionnaire.publish",
		"schedule.list", "schedule.create", "schedule.delete",
		"run.list", "run.status", "run.stop", "attention.get", "attention.set", "attention.resolve":
		return method, args[2:], nil
	}
	return "", nil, fmt.Errorf("unknown command %q; run gadgets help", strings.Join(args[:2], " "))
}

func Parse(args []string, stdin io.Reader) (Request, error) {
	method, rest, err := command(args)
	if err != nil {
		return Request{}, err
	}
	if method == "hem.command" {
		if len(rest) == 0 {
			return Request{}, errors.New("hem requires a server command; run gadgets help")
		}
		return Request{Method: method, Data: map[string]any{"args": rest}}, nil
	}
	if method == "run.start" {
		if len(rest) < 2 || rest[0] != "--" || rest[1] == "" {
			return Request{}, errors.New("run-and-callback requires -- command [args...]")
		}
		return Request{Method: method, Data: map[string]any{"argv": rest[1:]}}, nil
	}
	allowed := map[string]bool{}
	switch method {
	case "conversation.read", "conversation.search":
		for _, key := range []string{"session", "role", "order", "after", "before", "after-turn", "before-turn", "limit", "cursor"} {
			allowed[key] = true
		}
		allowed["turn"] = method == "conversation.read"
	case "artifacts.publish":
		allowed["title"], allowed["project"] = true, true
	case "artifacts.update", "artifacts.delete", "artifacts.list", "artifacts.download":
		allowed["project"] = true
	case "channels.search":
		allowed["query"], allowed["provider"] = true, true
	case "channels.create":
		for _, key := range []string{"target-id", "provider", "label", "mention", "allow-anyone"} {
			allowed[key] = true
		}
	case "channels.set":
		allowed["mention"], allowed["allow-anyone"] = true, true
	case "attention.set":
		for _, key := range []string{"summary", "kind", "reason", "revision"} {
			allowed[key] = true
		}
	case "attention.resolve":
		allowed["revision"] = true
	case "memory.list", "memory.search":
		allowed["limit"], allowed["cursor"] = true, true
		allowed["due"] = method == "memory.list"
	case "memory.query":
		for _, key := range []string{"text", "path", "kind", "status", "confidence", "importance", "method", "source", "verified-before", "stale", "linked-to", "relation", "limit", "cursor"} {
			allowed[key] = true
		}
	case "memory.claim-delete":
		allowed["revision"] = true
	case "moneypenny.logs":
		allowed["name"], allowed["lines"] = true, true
	case "memory.get":
		allowed["offset"], allowed["limit"] = true, true
	case "memory.set", "agents.message", "subagents.message":
		allowed["body"] = true
		allowed["review-after"] = method == "memory.set"
	case "memory.delete":
		allowed["recursive"] = true
	case "subagents.create", "agents.create":
		for _, key := range []string{"name", "nick", "agent", "model", "path", "no-folder", "moneypenny", "traits", "yolo"} {
			allowed[key] = true
		}
	case "sessions.edit", "subagents.edit":
		for _, key := range []string{"name", "system-prompt", "model", "effort", "context", "path", "yolo", "compaction", "compaction-threshold-tokens", "env"} {
			allowed[key] = true
		}
	case "schedule.create":
		for _, key := range []string{"cron", "at", "prompt", "mark-ready"} {
			allowed[key] = true
		}
	}
	flags, pos, err := parseFlags(rest, allowed)
	if err != nil {
		return Request{}, err
	}
	data := map[string]any{}
	for key, value := range flags {
		if key == "due" {
			data[key] = value == "true"
			continue
		}
		if key == "review-after" {
			key = "review_after"
		}
		if key == "mark-ready" {
			data["mark_ready"] = value == "true"
			continue
		}
		if key == "no-folder" {
			if _, hasPath := flags["path"]; value == "true" && hasPath {
				return Request{}, errors.New("--no-folder cannot be combined with --path")
			}
			data["no_folder"] = value == "true"
			continue
		}
		if key == "project" {
			if value == "true" {
				data[key] = true
			}
			continue
		}
		if strings.HasPrefix(method, "channels.") {
			key = strings.ReplaceAll(key, "-", "_")
		}
		if method == "memory.query" {
			key = strings.ReplaceAll(key, "-", "_")
		}
		if strings.HasPrefix(method, "conversation.") {
			switch key {
			case "session":
				data["session_id"] = value
				continue
			case "turn", "after-turn", "before-turn":
				n, err := strconv.ParseInt(value, 10, 64)
				if err != nil || n <= 0 {
					return Request{}, fmt.Errorf("--%s must be a positive turn ID", key)
				}
				data[strings.ReplaceAll(key, "-", "_")] = n
				continue
			}
		}
		data[key] = value
		if key == "allow_anyone" {
			if value != "true" && value != "false" {
				return Request{}, errors.New("--allow-anyone expects true or false")
			}
			data[key] = value == "true"
		}
		if key == "stale" {
			if value != "true" && value != "false" {
				return Request{}, errors.New("--stale must be true or false")
			}
			data[key] = value == "true"
		}
		if key == "revision" {
			n, err := strconv.ParseInt(value, 10, 64)
			attention := method == "attention.set" || method == "attention.resolve"
			if err != nil || n < 0 || (!attention && n == 0) {
				if attention {
					return Request{}, errors.New("--revision must be a nonnegative integer")
				}
				return Request{}, errors.New("--revision must be a positive integer")
			}
			data[key] = n
		}
		if key == "yolo" {
			data[key] = value == "true"
		}
		if key == "lines" {
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				return Request{}, fmt.Errorf("--lines must be a positive integer")
			}
			data[key] = n
		}
		if key == "offset" || key == "limit" {
			n, err := strconv.Atoi(value)
			maxLimit := 64000
			if method != "memory.get" {
				maxLimit = 50
			}
			if err != nil || n < 0 || (key == "limit" && (n == 0 || n > maxLimit)) {
				return Request{}, fmt.Errorf("--%s must be a nonnegative integer; limit must be 1–%d", key, maxLimit)
			}
			data[key] = n
		}
	}
	arity := func(min, max int) error {
		if len(pos) < min || len(pos) > max {
			return fmt.Errorf("%s expects %d–%d positional arguments; run gadgets help", method, min, max)
		}
		return nil
	}
	body := func(key string, nonempty bool) error {
		value, present := flags[key]
		if !present {
			b, err := readBounded(stdin, MaxRequestBytes)
			if err != nil {
				return fmt.Errorf("cannot read stdin (maximum 1 MiB): %w", err)
			}
			value = string(b)
		}
		if nonempty && strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s requires nonempty %s", method, key)
		}
		data[key] = value
		return nil
	}
	switch method {
	case "memory.query":
		err = arity(0, 0)
	case "ponsonby.list":
		err = arity(0, 0)
	case "ponsonby.ask":
		if err = arity(1, 1); err == nil {
			data["store"] = pos[0]
			err = body("body", true)
		}
	case "ponsonby.result":
		if err = arity(2, 2); err == nil {
			data["store"] = pos[0]
			data["id"] = pos[1]
		}
	case "memory.claim-get", "memory.claim-delete":
		if err = arity(1, 1); err == nil {
			data["id"] = pos[0]
			if method == "memory.claim-delete" && flags["revision"] == "" {
				err = errors.New("claim deletion requires --revision")
			}
		}
	case "memory.claim-set":
		if err = arity(0, 0); err == nil {
			var b []byte
			b, err = readBounded(stdin, MaxRequestBytes)
			if err == nil {
				decoder := json.NewDecoder(bytes.NewReader(b))
				decoder.UseNumber()
				err = decoder.Decode(&data)
				if err == nil && data == nil {
					err = errors.New("claim input must be a JSON object")
				}
				if err == nil {
					var extra any
					if decoder.Decode(&extra) != io.EOF {
						err = errors.New("claim input must contain exactly one JSON object")
					}
				}
			}
		}
	case "run.list":
		err = arity(0, 0)
	case "run.status", "run.stop":
		if err = arity(1, 1); err == nil {
			data["id"] = pos[0]
		}
	case "memory.get", "memory.list", "memory.revisions", "memory.set":
		if err = arity(0, 1); err == nil {
			data["path"] = ""
			if len(pos) == 1 {
				data["path"] = pos[0]
			}
			if method == "memory.set" {
				err = body("body", false)
			}
		}
	case "conversation.read":
		err = arity(0, 0)
	case "conversation.search":
		if err = arity(1, 1); err == nil {
			data["text"] = pos[0]
		}
	case "memory.search":
		if err = arity(1, 1); err == nil {
			data["query"] = pos[0]
		}
	case "memory.delete":
		if err = arity(1, 1); err == nil {
			data["path"] = pos[0]
			data["recursive"] = flags["recursive"] == "true"
		}
	case "memory.batch":
		if err = arity(0, 0); err == nil {
			var b []byte
			b, err = readBounded(stdin, MaxRequestBytes)
			if err == nil {
				var entries []map[string]json.RawMessage
				err = json.Unmarshal(b, &entries)
				if err == nil && entries == nil {
					err = errors.New("batch input must be a JSON array of {path,body} objects")
				}
				for _, entry := range entries {
					var path, text string
					if len(entry) != 2 || entry["path"] == nil || entry["body"] == nil ||
						string(entry["path"]) == "null" || string(entry["body"]) == "null" ||
						json.Unmarshal(entry["path"], &path) != nil || json.Unmarshal(entry["body"], &text) != nil {
						err = errors.New("batch entries must contain only string path and body fields")
						break
					}
				}
				data["entries"] = entries
			}
		}
	case "channels.providers", "channels.search", "channels.list", "channels.create":
		err = arity(0, 0)
	case "channels.set", "channels.enable", "channels.disable", "channels.delete":
		if err = arity(1, 1); err == nil {
			id, parseErr := strconv.ParseInt(pos[0], 10, 64)
			if parseErr != nil || id < 1 {
				err = errors.New("channel ID must be a positive integer")
			} else {
				data["channel_id"] = id
			}
		}
	case "agents.list", "subagents.list", "schedule.list", "traits.list", "moneypenny.list", "moneypenny.logs":
		err = arity(0, 0)
	case "artifacts.publish":
		if err = arity(1, 1); err == nil {
			if strings.TrimSpace(pos[0]) == "" {
				err = errors.New("artifact path is required")
			}
			data["path"] = pos[0]
		}
	case "artifacts.update":
		if err = arity(2, 2); err == nil {
			if strings.TrimSpace(pos[0]) == "" || strings.TrimSpace(pos[1]) == "" {
				err = errors.New("artifact ID and path are required")
			}
			data["id"], data["path"] = pos[0], pos[1]
		}
	case "artifacts.delete":
		if err = arity(1, 1); err == nil {
			if strings.TrimSpace(pos[0]) == "" {
				err = errors.New("artifact ID is required")
			}
			data["id"] = pos[0]
		}
	case "artifacts.list", "artifacts.download":
		project := flags["project"] == "true"
		minArgs, maxArgs := 0, 1
		if project {
			maxArgs = 0
		}
		if method == "artifacts.download" {
			minArgs = maxArgs + 2
			maxArgs = minArgs
		}
		if err = arity(minArgs, maxArgs); err == nil {
			for _, value := range pos {
				if strings.TrimSpace(value) == "" {
					return Request{}, errors.New("session ID, artifact ID and destination must not be blank")
				}
			}
			if method == "artifacts.download" {
				data["id"], data["destination"] = pos[len(pos)-2], pos[len(pos)-1]
				pos = pos[:len(pos)-2]
			}
			if len(pos) == 1 {
				data["session_id"] = pos[0]
			}
		}
	case "questionnaire.publish":
		if err = arity(0, 0); err == nil {
			var b []byte
			b, err = readBounded(stdin, MaxRequestBytes)
			if err == nil {
				err = json.Unmarshal(b, &data)
				if err == nil && data == nil {
					err = errors.New("questionnaire input must be a JSON object")
				}
			}
		}
	case "traits.get", "traits.edit":
		if err = arity(1, 1); err == nil {
			if strings.TrimSpace(pos[0]) == "" {
				err = errors.New("trait ID or name is required")
				break
			}
			data["id"] = pos[0]
			if method == "traits.edit" {
				err = body("body", false)
			}
		}
	case "agents.message", "subagents.message":
		if err = arity(1, 1); err == nil {
			data["id"] = pos[0]
			err = body("body", true)
		}
	case "subagents.complete", "subagents.stop", "subagents.delete":
		if err = arity(1, 1); err == nil {
			data["session_id"] = pos[0]
		}
	case "subagents.create", "agents.create":
		if err = arity(0, 0); err == nil {
			err = body("prompt", true)
		}
	case "sessions.edit", "subagents.edit":
		minArgs := 0
		if method == "subagents.edit" {
			minArgs = 1
		}
		if err = arity(minArgs, 1); err == nil {
			if len(pos) == 1 {
				data["session_id"] = pos[0]
			}
			delete(data, "env")
			for _, key := range []string{"name", "system-prompt", "model", "effort", "context", "path", "compaction", "compaction-threshold-tokens"} {
				if value, ok := flags[key]; ok {
					mapped := strings.ReplaceAll(key, "-", "_")
					switch key {
					case "context":
						mapped = "context_tier"
					case "compaction":
						mapped = "compaction_mode"
					}
					if key == "compaction-threshold-tokens" {
						n, parseErr := strconv.Atoi(value)
						if parseErr != nil {
							err = fmt.Errorf("--%s must be an integer", key)
							break
						}
						data[mapped] = n
					} else {
						data[mapped] = value
					}
					if mapped != key {
						delete(data, key)
					}
				}
			}
			if value, ok := flags["yolo"]; ok {
				data["yolo"] = value == "true"
			}
			if value, ok := flags["env"]; ok {
				parts := strings.SplitN(value, "=", 2)
				if len(parts) != 2 || parts[0] == "" {
					err = errors.New("--env must be NAME=VALUE")
				} else {
					data["environment"] = map[string]string{parts[0]: parts[1]}
				}
			}
			editable := len(data)
			if _, targeted := data["session_id"]; targeted {
				editable--
			}
			if editable == 0 {
				err = errors.New("session edit requires at least one editable flag")
			}
		}
	case "schedule.create":
		err = arity(0, 0)
		_, hasCron := flags["cron"]
		_, hasAt := flags["at"]
		if err == nil && (hasCron == hasAt || (hasCron && strings.TrimSpace(flags["cron"]) == "") || (hasAt && strings.TrimSpace(flags["at"]) == "")) {
			err = errors.New("schedule create requires exactly one of --cron or --at")
		}
		if err == nil && strings.TrimSpace(flags["prompt"]) == "" {
			err = errors.New("schedule create requires --prompt")
		}
	case "schedule.delete":
		if err = arity(1, 1); err == nil {
			data["id"] = pos[0]
		}
	case "attention.get":
		err = arity(0, 0)
	case "attention.set", "attention.resolve":
		err = arity(0, 0)
		if method == "attention.resolve" {
			method = "attention.set"
			data["kind"] = ""
			if _, ok := flags["revision"]; !ok {
				err = errors.New("attention resolve requires --revision")
			}
		} else if len(flags) == 0 {
			err = errors.New("attention set requires --summary or --kind and --reason")
		}
	case "notify":
		if err = arity(0, 1); err == nil {
			if len(pos) == 1 {
				flags["text"] = pos[0]
			}
			err = body("text", true)
		}
	}
	return Request{Method: method, Data: data}, err
}

func parseFlags(args []string, allowed map[string]bool) (map[string]string, []string, error) {
	flags := map[string]string{}
	var positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if !strings.HasPrefix(arg, "--") || !allowed[name] {
			return nil, nil, fmt.Errorf("unknown flag %q", arg)
		}
		if _, exists := flags[name]; exists {
			return nil, nil, fmt.Errorf("duplicate flag --%s", name)
		}
		switch name {
		case "recursive", "yolo", "allow-anyone", "project", "no-folder", "mark-ready", "due":
			if !hasValue {
				value = "true"
			}
			if value != "true" && value != "false" {
				return nil, nil, fmt.Errorf("--%s expects true or false", name)
			}
		default:
			if !hasValue {
				i++
				if i >= len(args) {
					return nil, nil, fmt.Errorf("--%s requires a value", name)
				}
				value = args[i]
			}
		}
		flags[name] = value
	}
	return flags, positional, nil
}
