package app

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"mmhotline/internal/actionkinds"
)

func TestIncidentTimelineRendersPlaybookRunOutputInCollapsiblePre(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	reader := incidentReader{now: now, zone: time.UTC, names: map[string]string{}}
	audit := []IncidentAction{
		{
			Kind:      "approved_playbook_run_result",
			Actor:     playbookRunApprovalsActor,
			ActorName: "MMHotline",
			At:        now.Add(-2 * time.Minute),
			Message:   "Responder approved playbooks/fix.yml in the inventory “production”. MMHotline ran the playbook with MMX, and the run succeeded.\n\nPlaybook run output:\nTASK [vacuum journal]\nok: [app002]\nPLAY RECAP app002 ok=1 changed=1\n",
		},
		{
			Kind:      "approved_playbook_run_result",
			Actor:     playbookRunApprovalsActor,
			ActorName: "MMHotline",
			At:        now.Add(-time.Minute),
			Message:   "Responder approved playbooks/reboot.yml in the inventory “production”. MMHotline ran the playbook with MMX, and the run failed: MMX exited with 2. The end of the output says why.\n\nPlaybook run output:\nTASK [reboot]\nfatal: [app002]: FAILED! => unreachable\n",
		},
	}

	events := reader.history(audit, nil, nil)
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	if strings.Contains(events[0].Text, "PLAY RECAP") || events[0].PlaybookRunOutputOpen {
		t.Fatalf("success event should split output and stay collapsed: %+v", events[0])
	}
	if strings.Contains(events[1].Text, "fatal:") || !events[1].PlaybookRunOutputOpen {
		t.Fatalf("failure event should split output and open by default: %+v", events[1])
	}

	var buf bytes.Buffer
	frame := pageFrame{Now: now, TimeZone: time.UTC}
	page := incidentPage{
		Incident: Incident{ID: "inc-1", Status: "open", CreatedAt: now.Add(-5 * time.Minute)},
		History:  events,
	}
	if err := incidentBody(frame, page).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render incidentBody: %v", err)
	}
	html := buf.String()

	wantCollapsed := `<details class="more"><summary>Playbook run output</summary><div class="body"><pre>TASK [vacuum journal]&#xA;ok: [app002]&#xA;PLAY RECAP app002 ok=1 changed=1</pre></div></details>`
	wantCollapsedRaw := "<details class=\"more\"><summary>Playbook run output</summary><div class=\"body\"><pre>TASK [vacuum journal]\nok: [app002]\nPLAY RECAP app002 ok=1 changed=1</pre></div></details>"
	if !strings.Contains(html, wantCollapsed) && !strings.Contains(html, wantCollapsedRaw) {
		t.Fatalf("expected collapsed <details><pre> with preserved newlines for success event:\n%s", html)
	}
	wantExpanded := `<details class="more" open><summary>Playbook run output</summary><div class="body"><pre>TASK [reboot]&#xA;fatal: [app002]: FAILED! =&gt; unreachable</pre></div></details>`
	wantExpandedRaw := "<details class=\"more\" open><summary>Playbook run output</summary><div class=\"body\"><pre>TASK [reboot]\nfatal: [app002]: FAILED! =&gt; unreachable</pre></div></details>"
	if !strings.Contains(html, wantExpanded) && !strings.Contains(html, wantExpandedRaw) {
		t.Fatalf("expected expanded <details open><pre> with preserved newlines for failed event:\n%s", html)
	}
}

func TestApprovalRequestPageRendersPlaybookRunOutputInCollapsiblePre(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	frame := pageFrame{Now: now, TimeZone: time.UTC}

	renderFor := func(state, resultMessage string) string {
		t.Helper()
		view := ApprovalRequestView{
			ID:            "apr-1",
			Title:         "Reboot app002",
			Inventory:     "production",
			CommitID:      "abcdef1234567",
			State:         state,
			StateLabel:    approvalStateLabel(state),
			ResultMessage: resultMessage,
			request:       approvalRequest{ID: "apr-1", JudgedAt: now, StateChangedAt: now},
		}
		var buf bytes.Buffer
		if err := approvalRequestPageBody(frame, approvalRequestPageData{Request: view}).Render(context.Background(), &buf); err != nil {
			t.Fatalf("render approvalRequestPageBody: %v", err)
		}
		return buf.String()
	}

	okHTML := renderFor(approvalRanAndSucceeded, "Responder approved reboot.yml. MMHotline ran the playbook with MMX, and the run succeeded.\n\nPlaybook run output:\nline 1\nline 2\n")
	if !strings.Contains(okHTML, `<div class="result">Responder approved reboot.yml. MMHotline ran the playbook with MMX, and the run succeeded.</div>`) {
		t.Fatalf("success summary should exclude playbook output:\n%s", okHTML)
	}
	if !strings.Contains(okHTML, "<details class=\"more\"><summary>Playbook run output</summary><div class=\"body\"><pre>line 1\nline 2</pre></div></details>") {
		t.Fatalf("success output should be collapsed inside <details><pre>:\n%s", okHTML)
	}

	failHTML := renderFor(approvalRanAndFailed, "Responder approved reboot.yml. MMHotline ran the playbook with MMX, and the run failed: MMX exited with 2.\n\nPlaybook run output:\nline 1\nFATAL line 2\n")
	if !strings.Contains(failHTML, "<details class=\"more\" open><summary>Playbook run output</summary><div class=\"body\"><pre>line 1\nFATAL line 2</pre></div></details>") {
		t.Fatalf("failed output should be expanded (<details open>) inside <pre>:\n%s", failHTML)
	}
}

func TestCLIIncidentsAndApprovalsFormatPlaybookRunOutputCleanly(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)

	var longOutput strings.Builder
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&longOutput, "task line %d\n", i)
	}
	longOutput.WriteString("FATAL: disk mount failed on app002\n")

	inc := CommandIncident{
		IncidentID: "inc-1",
		Title:      "Disk full on app002",
		Status:     "open",
		OpenedAt:   now,
		PageURL:    "https://hotline.example/incidents/inc-1",
		Message:    "Root filesystem at 99%",
		History: []CommandIncidentHistoryEntry{
			{
				Kind:       "approved_playbook_run_result",
				Label:      "Approved playbook run",
				By:         "MMHotline",
				OccurredAt: now,
				Message:    "Responder approved fix.yml. MMHotline ran the playbook with MMX, and the run failed: MMX exited with 2.\n\nPlaybook run output:\n" + longOutput.String(),
			},
		},
	}
	text := inc.Text()
	headerIdx := strings.Index(text, "Approved playbook run (By: MMHotline):")
	outputIdx := strings.Index(text, "Playbook run output:")
	fatalIdx := strings.Index(text, "FATAL: disk mount failed on app002")
	if headerIdx < 0 || outputIdx < 0 || fatalIdx < 0 || !(headerIdx < outputIdx && outputIdx < fatalIdx) {
		t.Fatalf("expected By: on header before Playbook run output and trailing failure line:\n%s", text)
	}
	if !strings.Contains(text, "earlier lines omitted; use --json") {
		t.Fatalf("expected long inline playbook output to be tail-capped:\n%s", text)
	}

	req := CommandApprovalRequest{
		ApprovalRequestID: "apr-1",
		Playbook:          "playbooks/fix.yml",
		Inventory:         "production",
		CommitID:          "1234567890",
		AgentPlaybookRule: AgentPlaybookRule{Rule: getPermissionThenAct, ApprovalsNeeded: 1},
		State:             approvalRanAndFailed,
		StateLabel:        "Ran and failed",
		AskedAt:           now,
		ResultMessage:     "Responder approved fix.yml. MMHotline ran the playbook with MMX, and the run failed.\n\nPlaybook run output:\nline A\nline B\n",
		PlaybookText:      "tasks: []\n",
	}
	reqText := req.Text()
	if !strings.Contains(reqText, "\nResult:\n  Responder approved fix.yml.") || !strings.Contains(reqText, "\n\nPlaybook run output:\n  line A\n  line B\n") {
		t.Fatalf("unexpected approval-requests show format:\n%s", reqText)
	}
	if strings.Index(reqText, "Result:") > strings.Index(reqText, "The playbook's text") {
		t.Fatalf("expected Result before playbook YAML:\n%s", reqText)
	}

	propResult := CommandResult{
		Proposal: &AgentProposal{
			ID:             "prop-1",
			Title:          "Upgrade caddy",
			Status:         proposalStatusFailed,
			Recommendation: "recommend",
			ProposalKey:    "caddy",
			Summary:        "Line 1\nLine 2",
			ApplyError:     "mmx exited 2",
			ApplyOutput:    "step 1\nFAIL step 2\n",
		},
		PeopleCommandResult: PeopleCommandResult{Message: "Upgrade caddy"},
	}
	propText := propResult.Text()
	if !strings.Contains(propText, "\n\nPlaybook run output:\n  step 1\n  FAIL step 2") {
		t.Fatalf("unexpected proposals show output:\n%s", propText)
	}
	if strings.Count(propText, "Upgrade caddy") != 1 {
		t.Fatalf("proposals show duplicated title in trailing message:\n%s", propText)
	}
}

func TestCLISectioningAndNoiseCompression(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)

	t.Run("triage-agent show compresses 50 connections and groups sections", func(t *testing.T) {
		conns := make([]TriageAgentProxyConnection, 50)
		for i := range conns {
			decision := "allowed"
			reason := ""
			if i < 2 {
				decision = "refused"
				reason = "host is not listed"
			}
			conns[i] = TriageAgentProxyConnection{
				ID: int64(50 - i), RunID: "run-1", StartedAt: now,
				Host: "example.com", Port: 443, Decision: decision, RefusalReason: reason,
			}
		}
		view := TriageAgentView{
			SandboxInstalled:  true,
			InternetAccess:    "listed_hosts_only",
			RecentConnections: conns,
			RunLimit:          &TriageAgentRunLimitView{MostRunsIn24Hours: 50, CountedRunsInTheLast24Hours: 3},
			LatestSetupTest: &TriageAgentRun{
				ID: "setup-1", State: "finished", Purpose: "setup_test", CodingAgent: "codex", CredentialType: "api_key",
				StartedBy: "root", StartedAt: now, Answer: triageAgentTestSentence,
				Steps: []TriageAgentRunStep{{Sequence: 1, OccurredAt: now, Kind: "message", Text: "verbose step 1"}, {Sequence: 2, OccurredAt: now, Kind: "message", Text: "verbose step 2"}},
			},
		}
		text := view.Text()
		for _, section := range []string{"Status & setup:", "\n\nNetwork & hosts:", "\n\nLimits:", "\n\nReviews & auto-update:"} {
			if !strings.Contains(text, section) {
				t.Errorf("missing section %q:\n%s", section, text)
			}
		}
		if !strings.Contains(text, "Recent proxy connections: 48 allowed, 2 refused (use --json for all 50).") {
			t.Errorf("missing proxy connection summary:\n%s", text)
		}
		if strings.Contains(text, "Connection 3 for run") {
			t.Errorf("allowed connections should not be dumped individually:\n%s", text)
		}
		if strings.Contains(text, "verbose step 1") || !strings.Contains(text, "Steps: 2 (use --json for all steps).") {
			t.Errorf("passing setup test should collapse verbose steps:\n%s", text)
		}
	})

	t.Run("settings show puts Failed first and collapses omitted optional parts", func(t *testing.T) {
		view := SettingsFileView{
			SettingsFile:  "/etc/mmhotline/mmhotline_settings.yml",
			LastAppliedAt: &now,
			Parts: []SettingsFilePartOutcome{
				{Part: "team_name", State: "applied", AppliedAt: &now},
				{Part: "sending_services.twilio", State: "applied", LeftOutOfTheSettingsFile: true},
				{Part: "sending_services.slack", State: "applied", LeftOutOfTheSettingsFile: true},
				{Part: "people", State: "failed", FailureReason: "cannot remove owner"},
			},
		}
		text := view.Text()
		failedIdx := strings.Index(text, "Failed:")
		appliedIdx := strings.Index(text, "Applied:")
		omittedIdx := strings.Index(text, "Not set up (left out of the settings file, 2): sending_services.twilio, sending_services.slack.")
		if failedIdx < 0 || appliedIdx < 0 || omittedIdx < 0 || !(failedIdx < appliedIdx && appliedIdx < omittedIdx) {
			t.Fatalf("unexpected settings show ordering/grouping:\n%s", text)
		}
	})

	t.Run("agent-playbook-rules show renders aligned table without slug or timestamp spam", func(t *testing.T) {
		lines := agentPlaybookRulesText([]InventoryAgentPlaybookRules{{
			Inventory:           "production",
			InventoryFileExists: true,
			ActionKinds: []ActionKindAgentPlaybookRule{
				{ActionKind: actionkinds.CheckOnly, ActionKindTitle: "Check only", AgentPlaybookRule: AgentPlaybookRule{Rule: actThenReport}, RuleTitle: "Act, then report", ChangedAt: &now, ChangedBy: "the settings file /etc/mmhotline/mmhotline_settings.yml"},
				{ActionKind: actionkinds.RebootAServer, ActionKindTitle: "Reboot a server", AgentPlaybookRule: AgentPlaybookRule{Rule: getPermissionThenAct, ApprovalsNeeded: 1}, RuleTitle: "Get permission, then act (1 approval)", ChangedAt: &now, ChangedBy: "the settings file /etc/mmhotline/mmhotline_settings.yml"},
			},
		}})
		text := strings.Join(lines, "\n")
		if !strings.Contains(text, "Inventory production:\n  Action kind      Rule\n  Check only       Act, then report\n  Reboot a server  Get permission, then act (1 approval)") {
			t.Fatalf("unexpected aligned table:\n%s", text)
		}
		if strings.Contains(text, "(check_only)") || strings.Contains(text, "/etc/mmhotline/") {
			t.Fatalf("raw slugs or per-row settings path should be omitted:\n%s", text)
		}
	})

	t.Run("schedules show puts On call now first and hides inactive Starlark code", func(t *testing.T) {
		res := CommandResult{
			ScheduleState: &CommandScheduleState{
				ActiveScheduleType:              "weekly_rotation",
				Revision:                        2,
				EscalateIfUnclaimedAfterMinutes: 5,
				OnCallNow: &CommandOnCallNow{
					OnCall: []CommandOnCallPerson{{Name: "Ana", SignInEmailAddress: "ana@example.com"}},
				},
				ScheduleConfigurations: []ScheduleFile{
					{ScheduleType: "weekly_rotation", TimeZone: "UTC", BackupOption: "everyone_available"},
					{ScheduleType: "custom_schedule_code", TimeZone: "UTC", CustomScheduleCode: "def on_call(at):\n    return {'primary': 'secret_inactive_starlark'}\n"},
				},
			},
		}
		text := res.Text()
		onCallIdx := strings.Index(text, "On call now: Ana (ana@example.com).")
		activeIdx := strings.Index(text, "Active schedule:")
		if onCallIdx < 0 || activeIdx < 0 || onCallIdx > activeIdx {
			t.Fatalf("expected On call now before Active schedule:\n%s", text)
		}
		if strings.Contains(text, "secret_inactive_starlark") || !strings.Contains(text, "Other saved schedules (inactive; use --json for full details):\n  custom_schedule_code (UTC)") {
			t.Fatalf("inactive Starlark code should be collapsed:\n%s", text)
		}
	})

	t.Run("alerts list caps long multi-line alert bodies", func(t *testing.T) {
		alert := CommandAlert{
			AlertID: "alert-1", Severity: "warn", Title: "Stack trace", ReceivedAt: now,
			AlertSourceID: "src-1", PageURL: "https://hotline.example/alerts/alert-1",
			Message: "line 1\nline 2\nline 3\nline 4\nline 5\nline 6",
		}
		text := alert.Text()
		if !strings.Contains(text, "line 1") || !strings.Contains(text, "line 3") || strings.Contains(text, "line 6") || !strings.Contains(text, "3 more lines omitted") {
			t.Fatalf("expected alert body to be capped at 3 lines:\n%s", text)
		}
	})

	t.Run("commit-reviews check leads with Verdict", func(t *testing.T) {
		check := CommandCommitCheck{
			CheckedCommitID:         strings.Repeat("b", 40),
			TrustedThroughCommitID:  strings.Repeat("a", 40),
			CommitsWaitingForReview: []CommandCommitReview{{CommitID: strings.Repeat("b", 40), Reason: "not signed"}},
		}
		text := strings.Join(check.text(), "\n")
		if !strings.HasPrefix(text, "Verdict: REVIEW NEEDED (1 commit waiting for review).") {
			t.Fatalf("expected Verdict first:\n%s", text)
		}
	})
}
