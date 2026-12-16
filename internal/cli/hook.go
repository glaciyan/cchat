package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/glaciyan/cchat/internal/api"
	"github.com/glaciyan/cchat/internal/helper"
)

type hookInput struct {
	SessionID string         `json:"session_id"`
	AgentID   string         `json:"agent_id"`
	AgentType string         `json:"agent_type"`
	Cwd       string         `json:"cwd"`
	ToolInput map[string]any `json:"tool_input"`
}

// hook handles `cchat hook <kind>`. Whatever goes wrong, the session must carry
// on as if cchat were not there, so every failure is silent.
func hook(kind string, stdin io.Reader, stdout, stderr io.Writer) int {
	var in hookInput
	if json.NewDecoder(stdin).Decode(&in) != nil || in.SessionID == "" {
		return 0
	}
	cfg, err := loadConfig()
	if err != nil {
		return 0
	}
	emit := func(event string, fields map[string]any) {
		fields["hookEventName"] = event
		json.NewEncoder(stdout).Encode(map[string]any{"hookSpecificOutput": fields})
	}
	ev := helper.Event{Kind: kind, Session: in.SessionID, AgentID: in.AgentID, PID: os.Getppid()}
	ask := func(path string, timeout time.Duration, req, resp any) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return helperClient().Call(ctx, path, req, resp)
	}
	var r helper.EventResp

	switch kind {
	case "pre": // PreToolUse on Bash: tell the CLI who is calling
		command, _ := in.ToolInput["command"].(string)
		if named, ok := addCaller(command, in.SessionID, in.AgentID); ok {
			in.ToolInput["command"] = named
			emit("PreToolUse", map[string]any{"updatedInput": in.ToolInput})
		}

	case "start":
		if _, err := connect(); err != nil {
			return 0
		}
		ev.Project = projectOf(in.Cwd, cfg.Machine)
		if ask("/local/event", 2*time.Second, ev, &r) != nil {
			return 0
		}
		if r.Joined {
			var me api.Me
			if ask("/v1/me", 2*time.Second, api.Caller{Session: in.SessionID}, &me) == nil && me.Name != "" {
				emit("SessionStart", map[string]any{"additionalContext": introduction(me)})
			}
			return 0
		}
		var active []api.Thread
		if ask("/v1/list", 2*time.Second, api.ListReq{Project: ev.Project}, &active) == nil && len(active) > 0 {
			emit("SessionStart", map[string]any{"additionalContext": hint(active)})
		}

	case "prompt":
		if ask("/local/event", time.Second, ev, &r) == nil && len(r.Mail) > 0 {
			emit("UserPromptSubmit", map[string]any{"additionalContext": renderMail(r.Mail)})
		}

	case "tool":
		if ask("/local/event", time.Second, ev, &r) == nil && len(r.Mail) > 0 {
			emit("PostToolUse", map[string]any{"additionalContext": renderMail(r.Mail)})
		}

	case "substart":
		var me api.Me
		req := api.SubReq{Caller: api.Caller{Session: in.SessionID, AgentID: in.AgentID}, Type: in.AgentType}
		if ask("/local/sub", 2*time.Second, req, &me) == nil && me.Name != "" && len(me.Threads) > 0 {
			parent, _, _ := strings.Cut(me.Name, "/")
			emit("SubagentStart", map[string]any{"additionalContext": fmt.Sprintf(
				"On cchat, the user's chat for their agents, you are @%s, working for @%s on %s. You don't need it for "+
					"ordinary work: your result goes back to @%s as usual. Use `cchat post`, `cchat ask @name` or `cchat show` "+
					"only to share something other sessions need to know. If your instructions name a task such as T3, run "+
					"`cchat claim T3` first and end with `cchat done T3 --result worked|failed|unclear \"what came out\"`.", me.Name, parent, me.Threads[0].Target, parent)})
		}

	case "substop":
		ask("/local/sub", time.Second, api.SubReq{Caller: api.Caller{Session: in.SessionID, AgentID: in.AgentID}, Stop: true}, &api.Me{})

	case "end":
		ask("/local/event", time.Second, ev, &r)

	case "wait":
		return wait(ev, stderr)
	}
	return 0
}

// wait is the asyncRewake hook: it lives while the session is idle, and exit
// code 2 wakes the session with what is on stderr.
func wait(ev helper.Event, stderr io.Writer) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { // a killed session does not take its hooks along
		for os.Getppid() == ev.PID {
			time.Sleep(time.Second)
		}
		cancel()
	}()
	for ctx.Err() == nil {
		var r helper.EventResp
		c, err := connect()
		if err == nil {
			err = c.Call(ctx, "/local/wait", ev, &r)
		}
		if err == nil {
			if len(r.Mail) == 0 {
				return 0 // not joined, or no longer needed
			}
			io.WriteString(stderr, renderMail(r.Mail))
			return 2
		}
		select { // the helper restarted
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
		}
	}
	return 0
}

var (
	callPattern   = regexp.MustCompile(`^\s*cchat\s+([a-z]+)\b`)
	callerPattern = regexp.MustCompile(`^(\s*cchat\s+[a-z]+)\s+--caller[ =]\S+`)
	safeID        = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// addCaller inserts --caller after the subcommand, so permission rules such as
// Bash(cchat post *) still match. Wrapped commands are left alone and the CLI
// then refuses them with a hint.
func addCaller(command, session, agentID string) (string, bool) {
	command = callerPattern.ReplaceAllString(command, "$1")
	m := callPattern.FindStringSubmatchIndex(command)
	if m == nil || !safeID.MatchString(session) || agentID != "" && !safeID.MatchString(agentID) {
		return "", false
	}
	if _, known := commands[command[m[2]:m[3]]]; !known {
		return "", false
	}
	id := session
	if agentID != "" {
		id += ":" + agentID
	}
	return command[:m[1]] + " --caller " + id + command[m[1]:], true
}
