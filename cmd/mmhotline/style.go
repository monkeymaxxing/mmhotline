package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
)

// cliStyle adds subtle ANSI SGR styling when writing to a live TTY.
// Styling is disabled whenever out is not a TTY, NO_COLOR is set, or
// TERM is "dumb".
type cliStyle struct {
	enabled bool
}

func newCLIStyle(out io.Writer) cliStyle {
	return cliStyle{enabled: ttyColorEnabled(out, os.Getenv)}
}

func ttyColorEnabled(out io.Writer, getenv func(string) string) bool {
	if getenv("NO_COLOR") != "" || getenv("TERM") == "dumb" {
		return false
	}
	file, ok := out.(*os.File)
	if !ok || file == nil {
		return false
	}
	info, err := file.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func (s cliStyle) wrap(code, text string) string {
	if !s.enabled || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s cliStyle) bold(text string) string   { return s.wrap("1", text) }
func (s cliStyle) dim(text string) string    { return s.wrap("2", text) }
func (s cliStyle) red(text string) string    { return s.wrap("1;31", text) }
func (s cliStyle) green(text string) string  { return s.wrap("1;32", text) }
func (s cliStyle) yellow(text string) string { return s.wrap("1;33", text) }
func (s cliStyle) cyan(text string) string   { return s.wrap("1;36", text) }

// sanitizeTerminalText replaces every control character except '\n' and '\t'
// with U+FFFD so untrusted external text can never inject terminal escape
// sequences. Always run this BEFORE applying any ANSI styling.
func sanitizeTerminalText(text string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return '\uFFFD'
		}
		return r
	}, text)
}

func writeStyledText(out io.Writer, text string, st cliStyle) {
	safe := sanitizeTerminalText(text)
	if !st.enabled {
		fmt.Fprintln(out, safe)
		return
	}
	fmt.Fprintln(out, styleCommandText(safe, st))
}

var boldHeadings = map[string]bool{
	"Status & setup:":                                                        true,
	"Network & hosts:":                                                       true,
	"Limits:":                                                                true,
	"Reviews & auto-update:":                                                 true,
	"Not applied yet:":                                                       true,
	"Active schedule:":                                                       true,
	"Other saved schedules (inactive; use --json for full details):":         true,
	"Action history:":                                                        true,
	"Related alerts, newest first:":                                          true,
	"Alerts, oldest first:":                                                  true,
	"SOS incidents:":                                                         true,
	"Runs, oldest first:":                                                    true,
	"Result:":                                                                true,
	"Playbook run output:":                                                   true,
	"Review agent:":                                                          true,
	"Why the triage agent asks:":                                             true,
	"What the playbook can change on each server, as listed by mmx explain:": true,
	"Earlier versions the review agent refused, oldest first:":               true,
	"The playbook's text, and any files it copies, at the checked commit:":   true,
	"Tasks MMHotline did not recognize, and why:":                            true,
	"Tasks on services whose changes a person must approve:":                 true,
	"Commits the triage agent approved, newest first:":                       true,
	"Summary:":                                                               true,
	"Diff:":                                                                  true,
	"Incidents, alerts & approvals:":                                         true,
	"Triage & review agents:":                                                true,
	"On-call, people & notifications:":                                       true,
	"Server setup & configuration:":                                          true,
	"Inside a triage agent run only:":                                        true,
}

func styleCommandText(safe string, st cliStyle) string {
	lines := strings.Split(safe, "\n")
	for i, line := range lines {
		lines[i] = styleCommandLine(line, st)
	}
	return strings.Join(lines, "\n")
}

func styleCommandLine(line string, st cliStyle) string {
	if line == "" {
		return line
	}
	// Only style MMHotline's own structural headings, labels, and status lines.
	switch line {
	case "Failed:", "Problems:", "Apply error:":
		return st.red(line)
	case "Applied:":
		return st.green(line)
	case "Waiting for review:", "Open proposals:":
		return st.yellow(line)
	case "Recent proposals:":
		return st.bold(line)
	}
	if boldHeadings[line] {
		return st.bold(line)
	}
	if strings.HasPrefix(line, "Inventory ") && strings.HasSuffix(line, ":") {
		return st.bold(line)
	}
	if strings.HasPrefix(line, "Contact method ") && strings.HasSuffix(line, ":") {
		return st.bold(line)
	}
	if strings.HasPrefix(line, "Verdict: REVIEW NEEDED") {
		return st.red("Verdict: REVIEW NEEDED") + strings.TrimPrefix(line, "Verdict: REVIEW NEEDED")
	}
	if strings.HasPrefix(line, "Verdict: TRUSTED") {
		return st.green("Verdict: TRUSTED") + strings.TrimPrefix(line, "Verdict: TRUSTED")
	}
	if strings.HasPrefix(line, "On call now: ") {
		return st.cyan("On call now:") + strings.TrimPrefix(line, "On call now:")
	}
	if strings.HasPrefix(line, "SOS incident ") {
		return st.red("SOS") + strings.TrimPrefix(line, "SOS")
	}
	if strings.HasPrefix(line, "Status: ") {
		rest := strings.TrimPrefix(line, "Status: ")
		switch {
		case strings.HasPrefix(rest, "Open"), strings.HasPrefix(rest, "Ran and failed"), strings.HasPrefix(rest, "Could not run"), strings.HasPrefix(rest, "Failed"):
			word, after, _ := strings.Cut(rest, ".")
			if after != "" {
				return st.bold("Status:") + " " + st.red(word) + "." + after
			}
			return st.bold("Status:") + " " + st.red(rest)
		case strings.HasPrefix(rest, "Claimed"), strings.HasPrefix(rest, "Waiting"), strings.HasPrefix(rest, "Running"), strings.HasPrefix(rest, "Stale"):
			word, after, _ := strings.Cut(rest, ".")
			if after != "" {
				return st.bold("Status:") + " " + st.yellow(word) + "." + after
			}
			return st.bold("Status:") + " " + st.yellow(rest)
		case strings.HasPrefix(rest, "Resolved"), strings.HasPrefix(rest, "Ran and succeeded"), strings.HasPrefix(rest, "Applied"):
			word, after, _ := strings.Cut(rest, ".")
			if after != "" {
				return st.bold("Status:") + " " + st.green(word) + "." + after
			}
			return st.bold("Status:") + " " + st.green(rest)
		}
	}
	trimmed := strings.TrimLeft(line, " ")
	indent := line[:len(line)-len(trimmed)]
	if strings.HasPrefix(trimmed, "Problem: ") || strings.HasPrefix(trimmed, "Failure reason: ") || strings.HasPrefix(trimmed, "Error: ") {
		colon := strings.IndexByte(trimmed, ':')
		return indent + st.red(trimmed[:colon+1]) + trimmed[colon+1:]
	}
	if trimmed == "Playbook run output:" || trimmed == "Listed playbooks:" {
		return indent + st.bold(trimmed)
	}
	if strings.HasPrefix(trimmed, "[...") && strings.HasSuffix(trimmed, "...]") {
		return indent + st.dim(trimmed)
	}
	return line
}
