package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mmhotline/internal/app"
)

func TestSystemSummaryCommandEndToEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	socket := filepath.Join(shortSocketDirectory(t), "command.sock")
	settingsPath := writeTestSettingsFile(t, filepath.Join(dir, "mmhotline_settings.yml"), `team_name: Summary Team
web_url: https://hotline.example.com
web_listen_address: 127.0.0.1:0
alert_intake_listen_address: 127.0.0.1:0
people:
  - name: Ana Silva
    sign_in_email_address: ana@example.com
    role: administrator
on_call_schedule:
  escalate_if_unclaimed_after_minutes: 5
  schedule_type: weekly_rotation
  time_zone: UTC
  handoff_weekday: 1
  handoff_hour: 9
  handoff_minute: 0
  first_start_date: "2026-11-02"
  rotation_sign_in_email_addresses: [ana@example.com]
  backup_option: everyone_available
system_summary:
  every_days: 7
  weekday: 1
  hour: 9
  minute: 0
alert_sources: []
rules_for_running_agent_playbooks: {}
services_whose_changes_a_person_must_approve: []
sending_services: {}
`)

	if err := app.Setup(t.Context(), dir, "Summary Team"); err != nil {
		t.Fatalf("app.Setup: %v", err)
	}
	store, err := app.Open(dir)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	application := app.New(store)
	application.UseSettingsFile(settingsPath, []uint32{uint32(os.Geteuid())})
	srv, err := application.LoadSettingsFileAtStart(t.Context())
	if err != nil {
		t.Fatalf("LoadSettingsFileAtStart: %v", err)
	}
	application.WebURL = srv.WebURL
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen command socket: %v", err)
	}
	server := &http.Server{Handler: application.CommandHandler()}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })

	// Record a check via --stdin JSON (the exact interface util01 sudoers permits).
	rec := cliProcess(t, "system-summary", "record", "--stdin", "--command-socket", socket, "--json")
	rec.Stdin = strings.NewReader(`{"check_id":"restore_drill","label":"Restore drill","status":"ok","summary":"Passed in 2m 10s","expected_every_days":8}`)
	out, err := rec.CombinedOutput()
	if err != nil {
		t.Fatalf("record --stdin: %v\n%s", err, out)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("record json: %v\n%s", err, out)
	}

	// Unknown JSON field via --stdin is rejected.
	bad := cliProcess(t, "system-summary", "record", "--stdin", "--command-socket", socket)
	bad.Stdin = bytes.NewBufferString(`{"check_id":"x","label":"X","status":"ok","summary":"ok","extra":1}`)
	if out, err := bad.CombinedOutput(); err == nil {
		t.Fatalf("expected unknown field refusal, got: %s", out)
	}

	// Preview prints the recorded check.
	prevOut, err := cliProcess(t, "system-summary", "preview", "--command-socket", socket).CombinedOutput()
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, prevOut)
	}
	if !strings.Contains(string(prevOut), "Restore drill") || !strings.Contains(string(prevOut), "Passed in 2m 10s") {
		t.Fatalf("preview missing check:\n%s", prevOut)
	}

	// Send-now saves a summary.
	sendOut, err := cliProcess(t, "system-summary", "send-now", "--command-socket", socket, "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("send-now: %v\n%s", err, sendOut)
	}
	if !strings.Contains(string(sendOut), `"system_summary_id"`) || !strings.Contains(string(sendOut), `"system_summary_url"`) {
		t.Fatalf("send-now output missing system_summary_id or system_summary_url:\n%s", sendOut)
	}

	// Remove-check deletes it cleanly.
	if out, err := cliProcess(t, "system-summary", "remove-check", "--check-id", "restore_drill", "--command-socket", socket).CombinedOutput(); err != nil {
		t.Fatalf("remove-check: %v\n%s", err, out)
	}
}
