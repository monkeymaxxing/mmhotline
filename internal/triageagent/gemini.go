package triageagent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type gemini struct{}

// Gemini runs Google's Antigravity CLI (agy) with a Gemini API key
// (GEMINI_API_KEY and modelProvider="gemini"), sending prompts as stream-json
// lines on stdin so prompts never appear in argv.
func (gemini) info() CodingAgentInfo {
	return CodingAgentInfo{
		Name:  "gemini",
		Title: "Gemini (Antigravity CLI, agy)",
		CredentialTypes: []CredentialTypeInfo{
			{Name: "api_key", Title: "API key"},
		},
	}
}

func (gemini) command(request Request) []string {
	args := []string{
		"agy",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
		"--settings", `{"modelProvider":"gemini","useG1Credits":false}`,
		"--model", request.Model,
		"--effort", request.ReasoningEffort,
	}
	if request.Action == "resume" {
		args = append(args, "--conversation", request.SessionID)
	}
	return args
}

func (gemini) prepareInput(request Request, _ string) ([]string, io.Reader, error) {
	payload, err := json.Marshal(struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}{
		Event: "user",
		Message: struct {
			Content string `json:"content"`
		}{Content: request.Prompt},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("encode Gemini prompt: %w", err)
	}
	payload = append(payload, '\n')
	return nil, bytes.NewReader(payload), nil
}

func (gemini) prepareHome(string) error { return nil }

// env passes GEMINI_API_KEY, disables agy's own background updater, and clears
// DBUS_SESSION_BUS_ADDRESS so headless runs never try to open a desktop keyring.
func (gemini) env(request Request, _ string) []string {
	return []string{
		"GEMINI_API_KEY=" + request.Credential,
		"AGY_CLI_DISABLE_AUTO_UPDATE=true",
		"DBUS_SESSION_BUS_ADDRESS=",
	}
}

// sessionDirectories keeps only agy's conversation database directory across
// runs in the agent's home; settings, caches, and implicit state are cleared
// before every run.
func (gemini) sessionDirectories() []string {
	return []string{".gemini/antigravity-cli/conversations"}
}

func (gemini) serviceHosts(string) []ListedHost {
	return []ListedHost{{Host: "generativelanguage.googleapis.com", Port: 443, ListedBecause: "Gemini's model API"}}
}

type geminiUsage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
}

func (gemini) readLine(line []byte, stream *agentStream) ([]Event, error) {
	var record struct {
		Event          string `json:"event"`
		ConversationID string `json:"conversation_id"`
		StepUpdate     *struct {
			ConversationID string `json:"conversation_id"`
			StepIndex      int    `json:"step_index"`
			State          string `json:"state"`
			StepType       string `json:"step_type"`
			ToolName       string `json:"tool_name"`
			TextDelta      string `json:"text_delta"`
			ToolInfo       *struct {
				Name       string                     `json:"name"`
				Parameters map[string]json.RawMessage `json:"parameters"`
			} `json:"tool_info"`
		} `json:"step_update"`
		Result *struct {
			ConversationID string       `json:"conversation_id"`
			Status         string       `json:"status"`
			Response       string       `json:"response"`
			Error          string       `json:"error"`
			Usage          *geminiUsage `json:"usage"`
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &record); err != nil {
		return nil, err
	}

	var events []Event
	emitSession := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && stream.sessionID == "" {
			stream.sessionID = id
			events = append(events, Event{Event: "session", SessionID: id})
		}
	}
	emitSession(record.ConversationID)

	switch record.Event {
	case "step_update":
		u := record.StepUpdate
		if u == nil {
			return events, nil
		}
		emitSession(u.ConversationID)
		stepID := "step-" + strconv.Itoa(u.StepIndex)
		switch u.StepType {
		case "agent_response":
			if u.TextDelta != "" {
				stream.appendStepText(stepID, u.TextDelta)
			}
			if u.State == "DONE" {
				if text := strings.TrimSpace(stream.takeStepText(stepID)); text != "" {
					stream.answer = text
					events = append(events, stepEvent("message", text))
				}
			}
		case "tool":
			switch u.State {
			case "ACTIVE":
				if !stream.activeSteps[stepID] {
					name := strings.TrimSpace(u.ToolName)
					var params map[string]json.RawMessage
					if u.ToolInfo != nil {
						if name == "" {
							name = strings.TrimSpace(u.ToolInfo.Name)
						}
						params = u.ToolInfo.Parameters
					}
					if name == "" {
						name = "tool"
					}
					kind, text := "tool", geminiToolText(name, params)
					if name == "run_command" {
						kind = "command"
						if cmd := geminiCommandText(params); cmd != "" {
							text = cmd
						}
					}
					events = append(events, stream.startStep(stepID, kind, text))
				}
			case "DONE":
				delete(stream.activeSteps, stepID)
			}
		}
	case "result":
		r := record.Result
		if r == nil {
			return events, nil
		}
		emitSession(r.ConversationID)
		if r.Status == "SUCCESS" {
			answer := r.Response
			if strings.TrimSpace(answer) == "" {
				answer = stream.answer
			}
			final := Event{Event: "finished", Answer: answer}
			if r.Usage != nil {
				// In agy stream-json, result.usage is cumulative across resumed
				// turns, input_tokens is uncached input, and output_tokens
				// already includes thinking_tokens.
				final.CodingAgentSessionTotalUsage = &Usage{
					InputTokens:       r.Usage.InputTokens + r.Usage.CacheReadTokens,
					CachedInputTokens: r.Usage.CacheReadTokens,
					OutputTokens:      r.Usage.OutputTokens,
				}
			}
			stream.final = &final
			return events, nil
		}
		reason := strings.TrimSpace(r.Error)
		if reason == "" {
			reason = "Gemini (Antigravity CLI, agy) ended with " + r.Status
		}
		final := Event{Event: "failed", Reason: reason}
		stream.final = &final
	}
	return events, nil
}

func geminiCommandText(fields map[string]json.RawMessage) string {
	for _, key := range []string{"CommandLine", "command_line", "command"} {
		var value string
		if json.Unmarshal(fields[key], &value) == nil && value != "" {
			return value
		}
	}
	return ""
}

func geminiToolText(name string, fields map[string]json.RawMessage) string {
	for _, key := range []string{"Path", "FilePath", "CommandLine", "Url", "Query", "Pattern", "Name", "Prompt"} {
		var value string
		if json.Unmarshal(fields[key], &value) == nil && value != "" {
			return name + ": " + value
		}
	}
	return toolText(name, fields)
}
