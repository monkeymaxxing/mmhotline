package triageagent

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type grok struct{}

// Grok runs xAI's Grok Build CLI (grok) with an xAI API key (XAI_API_KEY).
// Prompts go through a 0600 file inside the run's private /tmp (--prompt-file)
// so prompts never appear in argv and never hit OS argument length limits.
func (grok) info() CodingAgentInfo {
	return CodingAgentInfo{
		Name:  "grok",
		Title: "Grok",
		CredentialTypes: []CredentialTypeInfo{
			{Name: "api_key", Title: "API key"},
		},
	}
}

func (grok) command(request Request) []string {
	args := []string{
		"grok",
		"--output-format", "streaming-messages-json",
		"--always-approve",
		"--no-plan",
		"--disallowed-tools", "ask_user_question",
		"-m", request.Model,
		"--effort", request.ReasoningEffort,
	}
	if request.Action == "resume" {
		args = append(args, "-r", request.SessionID)
	}
	return args
}

func (grok) prepareInput(request Request, runTempDir string) ([]string, io.Reader, error) {
	promptPath := filepath.Join(runTempDir, "prompt.txt")
	if err := os.WriteFile(promptPath, []byte(request.Prompt), 0o600); err != nil {
		return nil, nil, fmt.Errorf("write Grok prompt file: %w", err)
	}
	return []string{"--prompt-file", promptPath}, nil, nil
}

// prepareHome writes a clean minimal ~/.grok/config.toml after clearAgentHome
// removes any prior config, hooks, plugins, or memory files.
func (grok) prepareHome(home string) error {
	grokDir := filepath.Join(home, ".grok")
	if err := os.MkdirAll(grokDir, 0o700); err != nil {
		return err
	}
	const cleanConfig = "[cli]\nauto_update = false\n\n[features]\ntelemetry = false\nfeedback = false\n"
	return os.WriteFile(filepath.Join(grokDir, "config.toml"), []byte(cleanConfig), 0o600)
}

func (grok) env(request Request, _ string) []string {
	return []string{
		"XAI_API_KEY=" + request.Credential,
		"GROK_TELEMETRY_ENABLED=false",
		"GROK_FEEDBACK_ENABLED=false",
	}
}

// sessionDirectories keeps only Grok's session store across runs; config.toml,
// hooks, memory, and installed plugins are wiped before every run.
func (grok) sessionDirectories() []string { return []string{".grok/sessions"} }

func (grok) serviceHosts(string) []ListedHost {
	return []ListedHost{{Host: "api.x.ai", Port: 443, ListedBecause: "Grok's model API"}}
}

func (grok) readLine(line []byte, stream *agentStream) ([]Event, error) {
	var header struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(line, &header); err != nil {
		return nil, err
	}
	if header.Type != "system" && header.Type != "assistant" && header.Type != "user" && header.Type != "result" {
		return nil, nil
	}
	var record struct {
		Type            string   `json:"type"`
		Subtype         string   `json:"subtype"`
		SessionID       string   `json:"session_id"`
		ParentToolUseID string   `json:"parent_tool_use_id"`
		IsError         bool     `json:"is_error"`
		Result          string   `json:"result"`
		Errors          []string `json:"errors"`
		TotalCost       *float64 `json:"total_cost_usd"`
		Usage           struct {
			Input         int64 `json:"input_tokens"`
			CacheCreation int64 `json:"cache_creation_input_tokens"`
			CacheRead     int64 `json:"cache_read_input_tokens"`
			Output        int64 `json:"output_tokens"`
		} `json:"usage"`
		Message struct {
			Content []struct {
				Type      string                     `json:"type"`
				ID        string                     `json:"id"`
				ToolUseID string                     `json:"tool_use_id"`
				Name      string                     `json:"name"`
				Text      string                     `json:"text"`
				Input     map[string]json.RawMessage `json:"input"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(line, &record); err != nil {
		return nil, err
	}
	var events []Event
	if record.SessionID != "" && stream.sessionID == "" {
		stream.sessionID = record.SessionID
		events = append(events, Event{Event: "session", SessionID: record.SessionID})
	}
	switch record.Type {
	case "assistant":
		if record.ParentToolUseID != "" {
			return events, nil
		}
		for _, content := range record.Message.Content {
			switch content.Type {
			case "text":
				if content.Text == "" {
					continue
				}
				stream.answer = content.Text
				events = append(events, stepEvent("message", content.Text))
			case "tool_use":
				kind, text := "tool", toolText(content.Name, content.Input)
				if content.Name == "run_terminal_command" || content.Name == "Bash" {
					kind = "command"
					_ = json.Unmarshal(content.Input["command"], &text)
				}
				events = append(events, stream.startStep(content.ID, kind, text))
			}
		}
	case "user":
		for _, content := range record.Message.Content {
			if content.Type == "tool_result" {
				delete(stream.activeSteps, content.ToolUseID)
			}
		}
	case "result":
		if record.Subtype == "success" && !record.IsError {
			answer := record.Result
			if strings.TrimSpace(answer) == "" {
				answer = stream.answer
			}
			// Grok's result event reports per-run cost and token usage even on
			// resumed sessions, so CodingAgentUsageIsPerRun tells MMHotline to
			// accumulate the session total rather than subtracting the prior run.
			runUsage := Usage{
				CostInUSDollars:   record.TotalCost,
				InputTokens:       record.Usage.Input + record.Usage.CacheCreation + record.Usage.CacheRead,
				CachedInputTokens: record.Usage.CacheRead,
				OutputTokens:      record.Usage.Output,
			}
			final := Event{
				Event:                        "finished",
				Answer:                       answer,
				CodingAgentSessionTotalUsage: &runUsage,
				CodingAgentUsageIsPerRun:     true,
			}
			stream.final = &final
			return events, nil
		}
		reason := strings.TrimSpace(record.Result)
		if reason == "" && len(record.Errors) > 0 {
			reason = strings.TrimSpace(strings.Join(record.Errors, "; "))
		}
		if reason == "" {
			reason = "Grok ended with " + record.Subtype
		}
		final := Event{Event: "failed", Reason: reason}
		if record.TotalCost != nil || record.Usage.Input > 0 || record.Usage.CacheCreation > 0 || record.Usage.CacheRead > 0 || record.Usage.Output > 0 {
			runUsage := Usage{
				CostInUSDollars:   record.TotalCost,
				InputTokens:       record.Usage.Input + record.Usage.CacheCreation + record.Usage.CacheRead,
				CachedInputTokens: record.Usage.CacheRead,
				OutputTokens:      record.Usage.Output,
			}
			final.CodingAgentSessionTotalUsage = &runUsage
			final.CodingAgentUsageIsPerRun = true
		}
		stream.final = &final
	}
	return events, nil
}
