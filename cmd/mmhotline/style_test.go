package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestTTYColorEnabledHonorsNoColorAndDumbTerm(t *testing.T) {
	// A non-*os.File writer (such as a buffer or pipe) is never styled.
	var buf bytes.Buffer
	if ttyColorEnabled(&buf, func(string) string { return "xterm-256color" }) {
		t.Fatal("expected non-file writer to disable color")
	}
	// A regular file is not a character device / TTY.
	f, err := os.CreateTemp(t.TempDir(), "not-a-tty")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if ttyColorEnabled(f, func(string) string { return "xterm-256color" }) {
		t.Fatal("expected regular file to disable color")
	}
	// Even with a real /dev/null (a char device on Unix), NO_COLOR and TERM=dumb disable color.
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Skipf("cannot open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	if !ttyColorEnabled(devNull, func(k string) string {
		if k == "TERM" {
			return "xterm-256color"
		}
		return ""
	}) {
		t.Fatal("expected char device with xterm-256color and empty NO_COLOR to enable color")
	}
	if ttyColorEnabled(devNull, func(k string) string {
		if k == "NO_COLOR" {
			return "1"
		}
		if k == "TERM" {
			return "xterm-256color"
		}
		return ""
	}) {
		t.Fatal("expected NO_COLOR=1 to disable color")
	}
	if ttyColorEnabled(devNull, func(k string) string {
		if k == "TERM" {
			return "dumb"
		}
		return ""
	}) {
		t.Fatal("expected TERM=dumb to disable color")
	}
}

func TestWriteStyledTextSanitizesBeforeStyling(t *testing.T) {
	hostile := "Failed:\n  bad_part: did not apply: \x1b]0;pwned\x07\x1b[2J\r\u009b31mboom\n\nApplied:\n  good_part  applied.\n\nStatus: Open. Opened at 2026-11-03T12:00:00Z."

	// Piped / disabled: zero ANSI escapes anywhere, control chars replaced with U+FFFD.
	var plain bytes.Buffer
	writeStyledText(&plain, hostile, cliStyle{enabled: false})
	if strings.Contains(plain.String(), "\x1b") || strings.Contains(plain.String(), "\x07") || strings.Contains(plain.String(), "\u009b") {
		t.Fatalf("plain output contains control/escape bytes: %q", plain.String())
	}
	if !strings.Contains(plain.String(), "\uFFFD]0;pwned\uFFFD\uFFFD[2J\uFFFD\uFFFD31mboom") {
		t.Fatalf("plain output did not sanitize hostile control characters: %q", plain.String())
	}

	// Enabled TTY: MMHotline headings/status words get SGR escapes, while the
	// hostile payload's escape/control characters are ALREADY neutralized.
	var styled bytes.Buffer
	writeStyledText(&styled, hostile, cliStyle{enabled: true})
	got := styled.String()
	if !strings.Contains(got, "\x1b[1;31mFailed:\x1b[0m") {
		t.Fatalf("expected styled Failed: heading, got %q", got)
	}
	if !strings.Contains(got, "\x1b[1;32mApplied:\x1b[0m") {
		t.Fatalf("expected styled Applied: heading, got %q", got)
	}
	if !strings.Contains(got, "\x1b[1;31mOpen\x1b[0m") {
		t.Fatalf("expected styled Open status, got %q", got)
	}
	if strings.Contains(got, "\x1b]0;pwned") || strings.Contains(got, "\x1b[2J") || strings.Contains(got, "\x07") || strings.Contains(got, "\u009b") {
		t.Fatalf("hostile escape sequence survived into styled output: %q", got)
	}
	if !strings.Contains(got, "\uFFFD]0;pwned\uFFFD\uFFFD[2J\uFFFD\uFFFD31mboom") {
		t.Fatalf("sanitized replacement chars missing from styled output: %q", got)
	}
}

func TestTopLevelHelpIsGrouped(t *testing.T) {
	output, err := cliProcess(t, "--help").Output()
	if err != nil {
		t.Fatalf("--help failed: %v", err)
	}
	text := string(output)
	for _, heading := range []string{
		"Incidents, alerts & approvals:",
		"Triage & review agents:",
		"On-call, people & notifications:",
		"Server setup & configuration:",
		"Inside a triage agent run only:",
	} {
		if !strings.Contains(text, heading) {
			t.Errorf("top-level --help missing heading %q:\n%s", heading, text)
		}
	}
}
