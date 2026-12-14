package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mmhotline/internal/app"
)

func TestProposalsCommandEndToEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	socket := filepath.Join(shortSocketDirectory(t), "command.sock")
	settingsPath := writeTestSettingsFile(t, filepath.Join(dir, "mmhotline_settings.yml"), `team_name: Proposal Team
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
alert_sources: []
rules_for_running_agent_playbooks: {}
services_whose_changes_a_person_must_approve: []
sending_services: {}
`)

	if err := app.Setup(t.Context(), dir, "Proposal Team"); err != nil {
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

	// Empty list works in both text and JSON.
	out, err := cliProcess(t, "proposals", "list", "--command-socket", socket, "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("proposals list --json: %v\n%s", err, out)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal proposals list: %v\n%s", err, out)
	}

	// prepare returns cleanly with 0 created when sandbox is not installed.
	prepOut, err := cliProcess(t, "proposals", "prepare", "--command-socket", socket).CombinedOutput()
	if err != nil {
		t.Fatalf("proposals prepare: %v\n%s", err, prepOut)
	}
	if !strings.Contains(string(prepOut), "No unproposed actionable items") {
		t.Fatalf("unexpected proposals prepare output:\n%s", prepOut)
	}

	// show with missing ID fails cleanly.
	if _, err := cliProcess(t, "proposals", "show", "--proposal-id", "nonexistent", "--command-socket", socket).CombinedOutput(); err == nil {
		t.Fatal("expected proposals show for nonexistent ID to fail")
	}
}
