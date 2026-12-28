package hook

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"mvdan.cc/sh/v3/shell"
)

// This file reads the JSON a coding agent writes to a PreToolUse hook.

// shellTool is the tool name Claude Code and Codex report for a shell command.
const shellTool = "Bash"

// toolCall is the part of a payload a decision needs.
type toolCall struct {
	tool    string
	command string
	dir     string // the session's directory, empty when the payload has none
}

// parsePayload reads a payload. It fails when the payload isn't a tool call,
// or is a shell call without a command.
func parsePayload(payload []byte) (toolCall, error) {
	var raw struct {
		Tool  string `json:"tool_name"`
		Dir   string `json:"cwd"`
		Input struct {
			Command json.RawMessage `json:"command"`
		} `json:"tool_input"`
	}
	// The tool is read on its own first: another tool's input can have any
	// shape, and it isn't this hook's business.
	var header struct {
		Tool string `json:"tool_name"`
	}
	if err := json.Unmarshal(payload, &header); err != nil {
		return toolCall{}, fmt.Errorf("can't read the hook's input as JSON: %w", err)
	}
	if header.Tool == "" {
		return toolCall{}, errors.New("the hook's input has no tool_name")
	}
	if header.Tool != shellTool {
		return toolCall{tool: header.Tool}, nil
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return toolCall{}, fmt.Errorf("can't read the hook's input: %w", err)
	}
	command, err := parseCommand(raw.Input.Command)
	if err != nil {
		return toolCall{}, err
	}
	return toolCall{tool: raw.Tool, command: command, dir: raw.Dir}, nil
}

// parseCommand reads a command given as shell text, or as the list of words
// Codex may send, which it returns as shell text.
func parseCommand(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", errors.New("the hook's input has no tool_input.command")
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil
	}
	var words []string
	if err := json.Unmarshal(raw, &words); err != nil {
		return "", errors.New("tool_input.command is neither text nor a list of words")
	}
	joined, err := shell.Join(words...)
	if err != nil {
		return "", fmt.Errorf("can't read tool_input.command: %w", err)
	}
	return joined, nil
}

// resolveDir returns the session's directory: the payload's, relative to the
// hook's own when it isn't absolute.
func resolveDir(hookDir, payloadDir string) string {
	if payloadDir == "" {
		return hookDir
	}
	if filepath.IsAbs(payloadDir) {
		return filepath.Clean(payloadDir)
	}
	return filepath.Join(hookDir, payloadDir)
}
