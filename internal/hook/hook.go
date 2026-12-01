// Package hook implements a Claude Code PreToolUse hook that routes test and
// type-check Bash commands through tlock.
package hook

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/bradlycarpenter/tlock/internal/config"
	"github.com/bradlycarpenter/tlock/internal/queue"
)

type input struct {
	ToolName  string         `json:"tool_name"`
	ToolInput map[string]any `json:"tool_input"`
	AgentID   string         `json:"agent_id"`
	AgentType string         `json:"agent_type"`
	SessionID string         `json:"session_id"`
	Cwd       string         `json:"cwd"`
}

type specific struct {
	HookEventName     string         `json:"hookEventName"`
	UpdatedInput      map[string]any `json:"updatedInput,omitempty"`
	AdditionalContext string         `json:"additionalContext,omitempty"`
}

type output struct {
	HookSpecificOutput specific `json:"hookSpecificOutput"`
}

var alreadyWrapped = regexp.MustCompile(`(^|[\s;&|(])tlock(\s|$)`)

var needsShell = regexp.MustCompile("[;&|<>()$`\\\\\"'*?~{}\\[\\]#!\n]|^\\s*\\w+=")

// Deny mode exists for Claude Code versions that ignore updatedInput when no
// permissionDecision is given.
func Run(cfg *config.Config, r io.Reader, w io.Writer, errw io.Writer, deny bool) int {
	var in input
	if err := json.NewDecoder(r).Decode(&in); err != nil {
		return 0
	}
	if in.ToolName != "Bash" {
		return 0
	}
	cmd, _ := in.ToolInput["command"].(string)
	if cmd == "" || alreadyWrapped.MatchString(cmd) {
		return 0
	}
	class, ok := cfg.MatchDeep(cmd, in.Cwd)
	if !ok {
		return 0
	}

	agent := "main"
	if in.AgentType != "" {
		agent = in.AgentType
	} else if in.AgentID != "" {
		agent = "agent"
	}
	if len(in.SessionID) >= 8 {
		agent += "@" + in.SessionID[:8]
	}

	wrapped := Wrap(cmd, agent, class)
	busy := !admittable(cfg, class)

	if deny {
		fmt.Fprintf(errw, "Test runs on this machine must go through the tlock queue (they can OOM it). Re-run as:\n  %s\n", wrapped)
		if busy {
			fmt.Fprintln(errw, "The queue is busy right now, so use run_in_background: true; you will be notified when it finishes.")
		}
		return 2
	}

	updated := make(map[string]any, len(in.ToolInput))
	for k, v := range in.ToolInput {
		updated[k] = v
	}
	updated["command"] = wrapped
	ctx := fmt.Sprintf("tlock: this command was wrapped in `tlock run` (class %s) so it queues behind other test runs and is OOM-killed alone if it exceeds %s. Lines prefixed `tlock:` report queueing, the exit code and peak memory.",
		class, config.FormatBytes(int64(cfg.Classes[class].Memory)))
	if busy {
		updated["run_in_background"] = true
		ctx += " The queue was busy, so it was moved to the background; you will be notified when it finishes. Do other work or wait rather than polling."
	} else if _, set := in.ToolInput["timeout"]; !set {
		if bg, _ := in.ToolInput["run_in_background"].(bool); !bg {
			updated["timeout"] = 600000
		}
	}

	_ = json.NewEncoder(w).Encode(output{HookSpecificOutput: specific{
		HookEventName:     "PreToolUse",
		UpdatedInput:      updated,
		AdditionalContext: ctx,
	}})
	return 0
}

func Wrap(cmd, agent, class string) string {
	prefix := "tlock run --class " + quote(class) + " --agent " + quote(agent) + " -- "
	trimmed := strings.TrimSpace(cmd)
	if !needsShell.MatchString(trimmed) {
		return prefix + trimmed
	}
	return prefix + "bash -c " + quote(trimmed)
}

func quote(s string) string {
	if s != "" && !regexp.MustCompile(`[^\w@%+=:,./-]`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func admittable(cfg *config.Config, class string) bool {
	tickets, err := queue.List()
	if err != nil {
		return true
	}
	var used int64
	for _, t := range tickets {
		used += t.Reserve
	}
	return len(tickets) == 0 || used+cfg.Reservation(class) <= int64(cfg.Budget)
}
