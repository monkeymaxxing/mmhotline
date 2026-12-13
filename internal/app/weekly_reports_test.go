package app

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"mmhotline/internal/fakesendingservices"
	"mmhotline/internal/triageagent"
)

func boolPtr(v bool) *bool { return &v }
func intPtr(v int) *int    { return &v }

func TestWeeklyReportSettingsValidation(t *testing.T) {
	t.Parallel()
	valid := SettingsWeeklyReport{Weekday: intPtr(1), Hour: intPtr(9), Minute: intPtr(0)}
	var problems settingsProblems
	checkWeeklyReportSettings(valid, &problems)
	if len(problems.list) != 0 {
		t.Fatalf("valid settings produced problems: %+v", problems.list)
	}
	defaults := normalizedWeeklyReportSettings(&SettingsWeeklyReport{})
	if defaults.Weekday != 1 || defaults.Hour != 9 || defaults.Minute != 0 || !defaults.UseTriageAgent {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
	disabledAgent := normalizedWeeklyReportSettings(&SettingsWeeklyReport{UseTriageAgent: boolPtr(false)})
	if disabledAgent.UseTriageAgent {
		t.Fatal("expected use_triage_agent=false to be honored")
	}
	if normalizedWeeklyReportSettings(nil) != nil {
		t.Fatal("nil weekly_report must remain disabled")
	}

	invalid := SettingsWeeklyReport{Weekday: intPtr(8), Hour: intPtr(24), Minute: intPtr(60)}
	problems = settingsProblems{}
	checkWeeklyReportSettings(invalid, &problems)
	if len(problems.list) != 3 {
		t.Fatalf("expected 3 problems, got %+v", problems.list)
	}
}

func TestWeeklyReportScheduleSlotsAndDST(t *testing.T) {
	t.Parallel()
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	sched := WeeklyReportSchedule{Weekday: 1, Hour: 9, Minute: 0, UseTriageAgent: true}

	// Just before Monday 09:00 EDT (2026-03-09, the day after US spring forward).
	before := time.Date(2026, 3, 9, 8, 59, 0, 0, ny)
	latest, next := weeklyReportSlotTimes(before, ny, sched)
	if got := latest.In(ny); got.Format("2006-01-02 15:04") != "2026-03-02 09:00" {
		t.Fatalf("latest before DST = %s, want 2026-03-02 09:00", got)
	}
	if got := next.In(ny); got.Format("2006-01-02 15:04") != "2026-03-09 09:00" {
		t.Fatalf("next across DST = %s, want 2026-03-09 09:00", got)
	}

	// At exact Monday 09:00 EDT.
	exact := time.Date(2026, 3, 9, 9, 0, 0, 0, ny)
	latest, next = weeklyReportSlotTimes(exact, ny, sched)
	if !latest.Equal(exact.UTC()) {
		t.Fatalf("latest at exact slot = %s, want %s", latest, exact.UTC())
	}
	if got := next.In(ny); got.Format("2006-01-02 15:04") != "2026-03-16 09:00" {
		t.Fatalf("next week = %s, want 2026-03-16 09:00", got)
	}
}

func TestWeeklyReportChecksRecordRemoveAndOverdue(t *testing.T) {
	t.Parallel()
	a, admin, _ := coverageFixture(t)
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }
	ctx := context.Background()

	// Invalid inputs rejected.
	if _, err := a.RecordWeeklyReportCheck(ctx, admin, WeeklyReportCheckInput{CheckID: "Bad ID", Label: "x", Status: "ok", Summary: "y"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad check_id: %v", err)
	}
	if _, err := a.RecordWeeklyReportCheck(ctx, admin, WeeklyReportCheckInput{CheckID: "drill", Label: "Restore drill", Status: "bogus", Summary: "y"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad status: %v", err)
	}

	recorded, err := a.RecordWeeklyReportCheck(ctx, admin, WeeklyReportCheckInput{
		CheckID: "restore_drill",
		Label:   "Restore drill",
		Status:  "ok",
		Summary: "Passed in 2m 18s, at most 14s writes",
	})
	if err != nil {
		t.Fatal(err)
	}
	if recorded.ExpectedEveryDays != 8 || recorded.Overdue {
		t.Fatalf("unexpected recorded check: %+v", recorded)
	}

	// Advance 9 days: check becomes overdue in preview with actionable Next step.
	now = now.Add(9 * 24 * time.Hour)
	preview, err := a.PreviewWeeklyReport(ctx, admin, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview.FullText, "Restore drill: OVERDUE") || !strings.Contains(preview.FullText, "Waiting on you:") || !strings.Contains(preview.FullText, "Next step: Ask your laptop coding agent") {
		t.Fatalf("expected overdue warning and next step in report:\n%s", preview.FullText)
	}

	// Remove check: no longer listed.
	if err := a.RemoveWeeklyReportCheck(ctx, admin, "restore_drill"); err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveWeeklyReportCheck(ctx, admin, "restore_drill"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing absent check: %v", err)
	}
}

func TestWeeklyReportContactMethodOptInAndUpgrade(t *testing.T) {
	t.Parallel()
	a, admin, _ := coverageFixture(t)
	ctx := context.Background()

	// Automated voice call rejects receive_weekly_report=true.
	_, err := a.SaveContactMethod(ctx, admin, ContactMethodInput{
		ContactMethodType:   "automated_voice_call",
		Fields:              map[string]string{"phone_number_to_call": "+14155550100"},
		Subscriptions:       []string{"sos"},
		ReceiveWeeklyReport: boolPtr(true),
	})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for voice call weekly report, got %v", err)
	}

	// Non-voice contact method defaults receive_weekly_report=true.
	email, err := a.SaveContactMethod(ctx, admin, ContactMethodInput{
		ContactMethodType: "email",
		Fields:            map[string]string{"email_address": "founder@example.com"},
		Subscriptions:     []string{"sos", "warn"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !email.ReceiveWeeklyReport {
		t.Fatal("expected email contact method to default receive_weekly_report=true")
	}

	// Turning it off cancels an already queued weekly report before dispatch.
	report, queued, err := a.SendWeeklyReportNow(ctx, admin, true)
	if err != nil || queued != 1 {
		t.Fatalf("send-now: queued=%d err=%v", queued, err)
	}
	if _, err := a.SaveContactMethod(ctx, admin, ContactMethodInput{
		ID:                  email.ID,
		ContactMethodType:   "email",
		Fields:              map[string]string{"email_address": "founder@example.com"},
		ExpectedRevision:    email.Revision,
		Subscriptions:       []string{"sos", "warn"},
		ReceiveWeeklyReport: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}
	a.ContactMethodTypes = map[string]ContactMethodType{
		"email": EmailContactMethodType{SMTPServer: "127.0.0.1:1", SMTPConnectionSecurity: "unencrypted", EmailFromAddress: "alerts@example.com"},
	}
	for i := 0; i < 3; i++ {
		if _, err := a.DispatchOne(ctx); err != nil {
			t.Fatal(err)
		}
	}
	_, deliveries, err := a.WeeklyReportByID(ctx, admin, report.ID)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("deliveries=%+v err=%v", deliveries, err)
	}
	if deliveries[0].State != "cancelled" || !strings.Contains(deliveries[0].Reason, "weekly report turned off") {
		t.Fatalf("expected cancelled delivery, got state=%s reason=%q", deliveries[0].State, deliveries[0].Reason)
	}
}

func TestWeeklyReportScheduledRunIdempotencyAndMissWindow(t *testing.T) {
	t.Parallel()
	a, admin, _ := coverageFixture(t)
	ctx := context.Background()
	// Enable weekly report on Monday 2026-12-14 at 14:00 UTC (5 hours AFTER Mon 09:00).
	now := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }

	if _, err := a.SaveContactMethod(ctx, admin, ContactMethodInput{
		ContactMethodType: "email",
		Fields:            map[string]string{"email_address": "founder@example.com"},
		Subscriptions:     []string{"sos", "warn"},
	}); err != nil {
		t.Fatal(err)
	}
	if outcomes, err := a.applySettingsParts(ctx, Settings{WeeklyReport: &SettingsWeeklyReport{}}, nil, []settingsFilePart{settingsWeeklyReportPart}); err != nil || outcomes[0].State != "applied" {
		t.Fatalf("apply weekly_report: %+v %v", outcomes, err)
	}

	// Must NOT fire retroactively for Monday 09:00 that already passed before enabling.
	if err := a.DriveWeeklyReport(ctx); err != nil {
		t.Fatal(err)
	}
	a.weeklyReports.wg.Wait()
	reports, _, _, _, err := a.WeeklyReports(ctx, admin)
	if err != nil || len(reports) != 0 {
		t.Fatalf("expected 0 reports before next Monday, got %d (%v)", len(reports), err)
	}

	// Advance to next Monday 09:15 UTC (within 24h recovery window): fires once.
	now = time.Date(2026, 12, 21, 9, 15, 0, 0, time.UTC)
	if err := a.DriveWeeklyReport(ctx); err != nil {
		t.Fatal(err)
	}
	a.weeklyReports.wg.Wait()
	// Running again immediately must NOT create a duplicate.
	if err := a.DriveWeeklyReport(ctx); err != nil {
		t.Fatal(err)
	}
	a.weeklyReports.wg.Wait()
	reports, _, _, _, err = a.WeeklyReports(ctx, admin)
	if err != nil || len(reports) != 1 {
		t.Fatalf("expected exactly 1 scheduled report, got %d (%v)", len(reports), err)
	}
	if reports[0].ScheduleSlot != "2026-12-21T09:00:00Z" || reports[0].TriggeredBy != "scheduled" {
		t.Fatalf("unexpected scheduled report metadata: %+v", reports[0])
	}

	// Simulate 3-week outage: jump to Jan 13 (Wednesday, >24h past Jan 11 Monday 09:00).
	// Must NOT replay missed slots.
	now = time.Date(2027, 1, 13, 12, 0, 0, 0, time.UTC)
	if err := a.DriveWeeklyReport(ctx); err != nil {
		t.Fatal(err)
	}
	a.weeklyReports.wg.Wait()
	reports, _, _, _, err = a.WeeklyReports(ctx, admin)
	if err != nil || len(reports) != 1 {
		t.Fatalf("expected stale slots skipped after >24h outage, got %d (%v)", len(reports), err)
	}
}

func TestWeeklyReportDeliveriesPushoverChatWebhookAndFailingWebhookIsolation(t *testing.T) {
	t.Parallel()
	r := newPhoneRig(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	r.a.Now = func() time.Time { return now }
	r.a.WebURL = "https://hotline.example.com"

	// Set up Pushover and a personal Pushover contact method.
	if _, err := r.a.SetUpSendingService(ctx, r.s.Principal, "pushover", map[string]string{"pushover_application_token": fakesendingservices.PushoverApplicationToken}); err != nil {
		t.Fatal(err)
	}
	po, err := r.a.SaveContactMethod(ctx, r.s.Principal, ContactMethodInput{
		ContactMethodType: "pushover_notification",
		Fields:            map[string]string{"pushover_user_key": fakesendingservices.PushoverUserKey},
		Subscriptions:     []string{"sos", "warn"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !po.ReceiveWeeklyReport {
		t.Fatal("Pushover contact method should opt into weekly reports by default")
	}

	// Set up a webhook that receives JSON and verify weekly_report fields.
	var webhookPayloads []map[string]any
	webhookServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		webhookPayloads = append(webhookPayloads, body)
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookServer.Close()
	types := r.a.configuredContactMethodTypes()
	updated := make(map[string]ContactMethodType, len(types)+1)
	for k, v := range types {
		updated[k] = v
	}
	updated["outgoing_webhook"] = OutgoingWebhookContactMethodType{AllowedPrivateURLPrefix: webhookServer.URL + "/"}
	r.a.contactMethodTypesMu.Lock()
	r.a.ContactMethodTypes = updated
	r.a.contactMethodTypesMu.Unlock()

	wh, err := r.a.SaveContactMethod(ctx, r.s.Principal, ContactMethodInput{
		ContactMethodType: "outgoing_webhook",
		Shared:            true,
		Fields:            map[string]string{"outgoing_webhook_url": webhookServer.URL + "/hook"},
		Subscriptions:     []string{"sos", "warn", "info"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Drain initial save tests.
	for i := 0; i < 4; i++ {
		if _, err := r.a.DispatchOne(ctx); err != nil {
			t.Fatal(err)
		}
	}
	webhookPayloads = nil

	// Record a passing restore drill and send weekly report.
	if _, err := r.a.RecordWeeklyReportCheck(ctx, r.s.Principal, WeeklyReportCheckInput{
		CheckID: "restore_drill",
		Label:   "Restore drill",
		Status:  "ok",
		Summary: "Passed in 2m 14s, at most 11s writes",
	}); err != nil {
		t.Fatal(err)
	}

	report, queued, err := r.a.SendWeeklyReportNow(ctx, r.s.Principal, true)
	if err != nil || queued != 2 {
		t.Fatalf("send-now: queued=%d err=%v", queued, err)
	}
	for i := 0; i < 4; i++ {
		if _, err := r.a.DispatchOne(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// Verify Pushover received silent priority (-1), full text, and direct report URL.
	msgs := r.fake.PushoverMessages()
	var weeklyPO *fakesendingservices.PushoverMessage
	for i := range msgs {
		if strings.HasPrefix(msgs[i].Title, "Weekly summary:") {
			weeklyPO = &msgs[i]
		}
	}
	if weeklyPO == nil {
		t.Fatalf("no Pushover weekly report message sent: %+v", msgs)
	}
	if weeklyPO.Priority != -1 {
		t.Fatalf("Pushover weekly report priority = %d, want -1 (silent)", weeklyPO.Priority)
	}
	if utf8.RuneCountInString(weeklyPO.Message) > 1024 {
		t.Fatalf("Pushover weekly report exceeded 1024 runes: %d", utf8.RuneCountInString(weeklyPO.Message))
	}
	wantURL := "https://hotline.example.com/weekly-reports/" + report.ID
	if weeklyPO.URL != wantURL {
		t.Fatalf("Pushover URL = %q, want %q", weeklyPO.URL, wantURL)
	}
	if !strings.Contains(weeklyPO.Message, "Restore drill") {
		t.Fatalf("Pushover message missing recorded check:\n%s", weeklyPO.Message)
	}

	// Verify webhook received weekly_report purpose and URL.
	if len(webhookPayloads) != 1 {
		t.Fatalf("expected 1 webhook payload, got %d", len(webhookPayloads))
	}
	if webhookPayloads[0]["delivery_purpose"] != "weekly_report" || webhookPayloads[0]["mmhotline_weekly_report_id"] != report.ID || webhookPayloads[0]["weekly_report_url"] != wantURL {
		t.Fatalf("unexpected webhook payload: %+v", webhookPayloads[0])
	}

	// Verify failing-webhook backlog cancellation never drops a weekly report and weekly report never displaces a warning.
	err = r.a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE contact_methods SET failures_in_a_row=?, failing_since=? WHERE id=?`, failuresBeforeKeepingOnlyNewest, now.Unix(), wh.ID); err != nil {
			return err
		}
		warn1 := Delivery{ID: NewID(), NotificationKey: "w1", ContactMethodID: wh.ID, ContactMethodRevision: wh.Revision, MemberID: "", ContactMethodType: "outgoing_webhook", SentTo: wh.SentTo, Purpose: "subscribed_alert", Severity: "warn", Subject: "w1", Message: "w1", State: "queued", CreatedAt: now, NextAttempt: now}
		warn2 := Delivery{ID: NewID(), NotificationKey: "w2", ContactMethodID: wh.ID, ContactMethodRevision: wh.Revision, MemberID: "", ContactMethodType: "outgoing_webhook", SentTo: wh.SentTo, Purpose: "subscribed_alert", Severity: "warn", Subject: "w2", Message: "w2", State: "queued", CreatedAt: now.Add(time.Second), NextAttempt: now.Add(time.Second)}
		wk := Delivery{ID: NewID(), NotificationKey: "wk1", WeeklyReportID: report.ID, ContactMethodID: wh.ID, ContactMethodRevision: wh.Revision, MemberID: "", ContactMethodType: "outgoing_webhook", SentTo: wh.SentTo, Purpose: "weekly_report", Severity: "info", Subject: "wk", Message: "wk", State: "queued", CreatedAt: now.Add(2 * time.Second), NextAttempt: now.Add(2 * time.Second)}
		for _, d := range []Delivery{warn1, warn2, wk} {
			if err := insertDelivery(ctx, tx, d); err != nil {
				return err
			}
		}
		if err := recordContactMethodOutcome(ctx, tx, warn1, false, now); err != nil {
			return err
		}
		var stateWarn1, stateWarn2, stateWk string
		_ = tx.QueryRowContext(ctx, `SELECT state FROM deliveries WHERE id=?`, warn1.ID).Scan(&stateWarn1)
		_ = tx.QueryRowContext(ctx, `SELECT state FROM deliveries WHERE id=?`, warn2.ID).Scan(&stateWarn2)
		_ = tx.QueryRowContext(ctx, `SELECT state FROM deliveries WHERE id=?`, wk.ID).Scan(&stateWk)
		if stateWarn1 != "cancelled" || stateWarn2 != "queued" || stateWk != "queued" {
			t.Fatalf("unexpected states after failing webhook cleanup: warn1=%s warn2=%s wk=%s", stateWarn1, stateWarn2, stateWk)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWeeklyReportFleetViewOpenFindingsAndPages(t *testing.T) {
	t.Parallel()
	a, admin, _ := coverageFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }
	a.WebURL = "https://hotline.example.com"

	// Start a fake Unix fleet view socket returning 1 healthy server and 1 server needing attention.
	sockDir, err := os.MkdirTemp("/tmp", "mmh-wr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "fleet.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte(`{"nodes":[{"name":"app001","state":"reporting","exit_code":0},{"name":"db01","state":"reporting","exit_code":1,"report":{"summary":{"attention":[{"check":"security_updates/reboot","what_is_checked":"Kernel update waiting for reboot","state":"failing","alert_severity":"warn"}]}}}]}`))
			_ = conn.Close()
		}
	}()
	a.FleetViewSocket = sockPath

	// Write a long realistic open_software_findings.md entry (>250 chars) with markdown bold and links.
	notesDir := filepath.Join(a.Store.Dir, "systems_repository", "triage_agent_notes")
	if err := os.MkdirAll(notesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	findingsDoc := "# Open software findings\n\n## Findings a person must act on\n\n- **Codex 0.172.0 on util01 (warn).** First reported on 2026-11-24. The project and installed version are 0.171.0. OpenAI fixed permission handling on resume (#62194), inherited approvals (#62314), and checks on where private connector results go (#62421). Matt can ask the laptop coding agent to verify the archive and apply 0.172.0 during the next working day. [Session note](2026-11-24_note.md) · [Release notes](https://github.com/openai/codex/releases/tag/rust-v0.172.0)\n\n## Flaws with no fix yet\n\n- ignored item\n"
	if err := os.WriteFile(filepath.Join(notesDir, "open_software_findings.md"), []byte(findingsDoc), 0o644); err != nil {
		t.Fatal(err)
	}

	report, _, err := a.SendWeeklyReportNow(ctx, admin, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"1 of 2 servers need attention",
		"db01 (Kernel update waiting for reboot)",
		"Check fleet health at https://hotline.example.com/dashboard",
		"Software finding: Codex 0.172.0 on util01 (warn).",
		"apply 0.172.0 during the next working day.",
		"https://github.com/openai/codex/releases/tag/rust-v0.172.0",
		"Next step: Ask your laptop coding agent to review triage_agent_notes/open_software_findings.md",
		"Waiting on you:",
	} {
		if !strings.Contains(report.FullText, want) {
			t.Fatalf("report missing %q:\n%s", want, report.FullText)
		}
	}
	if strings.Contains(report.FullText, "**") {
		t.Fatalf("report should clean raw markdown bold:\n%s", report.FullText)
	}
	if strings.Contains(report.FullText, "ignored item") {
		t.Fatalf("report should not include 'Flaws with no fix yet':\n%s", report.FullText)
	}

	// Verify /weekly-reports and /weekly-reports/{id} HTTP pages render cleanly with clickable links.
	handler := a.Handler()
	var linkResult CommandResult
	if err := a.createSignInLink(ctx, Principal{UnixUser: "root"}, admin.SignInEmailAddress, &linkResult); err != nil {
		t.Fatal(err)
	}
	signInURL, err := url.Parse(linkResult.SignInLinkURL)
	if err != nil {
		t.Fatal(err)
	}
	signInReq := httptest.NewRequest(http.MethodGet, signInURL.RequestURI(), nil)
	signInResp := httptest.NewRecorder()
	handler.ServeHTTP(signInResp, signInReq)
	cookies := signInResp.Result().Cookies()

	for _, path := range []string{"/weekly-reports", "/weekly-reports/" + report.ID} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, resp.Code, resp.Body.String())
		}
		body := resp.Body.String()
		if !strings.Contains(body, report.Title) {
			t.Fatalf("GET %s missing report title %q", path, report.Title)
		}
		if path == "/weekly-reports/"+report.ID && !strings.Contains(body, `href="https://hotline.example.com/dashboard"`) {
			t.Fatalf("GET %s missing linkified dashboard URL:\n%s", path, body)
		}
	}
}

func TestReadOpenSoftwareFindingsFormats(t *testing.T) {
	t.Parallel()
	tableDoc := "# Open software findings\n\n### Findings a person must act on:\n\n1. **curl 8.5.0**: update on `app001`\n| Package | Server |\n| --- | --- |\n| nginx | lb01 |\n\n### Flaws with no fix yet\n\n1. ignored\n"
	tablePath := filepath.Join(t.TempDir(), "open_software_findings.md")
	if err := os.WriteFile(tablePath, []byte(tableDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	parsed := readOpenSoftwareFindings(tablePath)
	if len(parsed) != 2 || parsed[0] != "curl 8.5.0: update on app001" || !strings.Contains(parsed[1], "nginx - lb01") {
		t.Fatalf("unexpected parsed findings: %#v", parsed)
	}
}

func TestWeeklyReportWrittenByTriageAgentProxyIsolationAndFallback(t *testing.T) {
	t.Parallel()
	r := newTriageSessionRig(t, true)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	r.a.Now = func() time.Time { return now }
	r.a.WebURL = "https://ops.example.com"

	// Put custom weekly_report_task.md and talking_with_the_team.md in the systems repository.
	repoDir := filepath.Join(r.a.Store.Dir, "systems_repository")
	if err := os.WriteFile(filepath.Join(repoDir, weeklyReportTaskFile), []byte("Keep it warm and concise for the founder.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, weeklyReportTalkingRulesFile), []byte("Write plain English.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Enable any_site internet access to prove weekly_report proxy STILL restricts to model provider hosts only!
	if _, err := r.a.Store.db.Exec(`UPDATE triage_agent_internet_access SET internet_access='any_site' WHERE id=1`); err != nil {
		t.Fatal(err)
	}

	// Start the logging proxy listener so we can verify provider-only isolation.
	proxyListener, err := net.Listen("unix", r.a.triageAgent.proxySocketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxyListener.Close() })
	go r.a.ServeTriageAgentProxy(proxyListener)

	// Run SendWeeklyReportNow in a goroutine while we drive the fake triage sandbox.
	type sendOutcome struct {
		report WeeklyReport
		queued int
		err    error
	}
	done := make(chan sendOutcome, 1)
	go func() {
		rep, q, err := r.a.SendWeeklyReportNow(ctx, r.p, false)
		done <- sendOutcome{rep, q, err}
	}()

	run := r.nextRun(t)
	if run.request.AgentRole != triageagent.ReviewAgentRole || !run.request.NewEmptyHome || run.request.SystemsRepositoryBaseCommitID != "" {
		t.Fatalf("weekly report run must use isolated review sandbox with fresh empty home and no repo bundle: %+v", run.request)
	}
	if !strings.Contains(run.request.Prompt, "Keep it warm and concise for the founder.") || !strings.Contains(run.request.Prompt, "Write plain English.") {
		t.Fatalf("prompt missing custom task or talking rules:\n%s", run.request.Prompt)
	}

	// Verify proxy refuses arbitrary hosts for weekly_report even under any_site!
	proxyConn, err := net.Dial("unix", r.a.triageAgent.proxySocketPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = proxyConn.Write([]byte(run.request.ProxyToken + "\nCONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n"))
	proxyReader := bufio.NewReader(proxyConn)
	proxyResp, _ := proxyReader.ReadString('\n')
	proxyBody, _ := proxyReader.ReadString('\n')
	_ = proxyConn.Close()
	if !strings.Contains(proxyResp, "403") {
		t.Fatalf("expected proxy 403 for non-provider host on weekly_report even with any_site, got %q (%q)", proxyResp, proxyBody)
	}

	// Complete the agent run with a fenced response that repeats the title (both should be cleaned).
	r.end(t, run, triageagent.Event{
		Event:  "finished",
		Answer: "```\nWeekly summary: Fixture team (Dec 7 to Dec 14)\n\nEverything is healthy and quiet this week. Nothing needs your attention.\n```",
	})

	out := <-done
	if out.err != nil {
		t.Fatal(out.err)
	}
	if out.report.WrittenBy != "triage_agent" || out.report.TriageRunID == "" {
		t.Fatalf("expected triage_agent writer, got %+v", out.report)
	}
	if out.report.FullText != "Everything is healthy and quiet this week. Nothing needs your attention." {
		t.Fatalf("unexpected cleaned agent text: %q", out.report.FullText)
	}
	if out.report.FactsText == "" || out.report.FactsText == out.report.FullText {
		t.Fatalf("expected underlying FactsText to be stored separately: %q", out.report.FactsText)
	}

	// Now verify fallback when the triage agent fails.
	go func() {
		rep, q, err := r.a.SendWeeklyReportNow(ctx, r.p, false)
		done <- sendOutcome{rep, q, err}
	}()
	failRun := r.nextRun(t)
	r.end(t, failRun, triageagent.Event{Event: "failed", Reason: "503 model provider unavailable"})
	failOut := <-done
	if failOut.err != nil {
		t.Fatal(failOut.err)
	}
	if failOut.report.WrittenBy != "mmhotline" || !strings.Contains(failOut.report.FallbackReason, "503 model provider unavailable") {
		t.Fatalf("expected mmhotline fallback, got %+v", failOut.report)
	}
	if !strings.Contains(failOut.report.FullText, "Note: MMHotline wrote this summary directly") || !strings.Contains(failOut.report.FullText, "All quiet.") {
		t.Fatalf("fallback report missing notice or facts:\n%s", failOut.report.FullText)
	}

	// Verify scheduled DriveWeeklyReport defers while another run is active,
	// then falls back cleanly after 30 minutes even if triage stays busy.
	schedNow := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	r.a.Now = func() time.Time { return schedNow }
	if outcomes, err := r.a.applySettingsParts(ctx, Settings{WeeklyReport: &SettingsWeeklyReport{}}, nil, []settingsFilePart{settingsWeeklyReportPart}); err != nil || outcomes[0].State != "applied" {
		t.Fatalf("apply weekly_report: %+v %v", outcomes, err)
	}
	// Advance to next week's slot while simulating an active triage run.
	schedNow = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	r.a.triageAgent.mu.Lock()
	r.a.triageAgent.activeRun = &triageAgentActiveRun{id: "busy-run", purpose: "triage_session", done: make(chan struct{})}
	r.a.triageAgent.mu.Unlock()
	t.Cleanup(func() {
		r.a.triageAgent.mu.Lock()
		r.a.triageAgent.activeRun = nil
		r.a.triageAgent.mu.Unlock()
	})
	if err := r.a.DriveWeeklyReport(ctx); err != nil {
		t.Fatal(err)
	}
	r.a.weeklyReports.wg.Wait()
	// Still deferred at t+0.
	var count int
	if err := r.a.Store.db.QueryRow(`SELECT count(*) FROM weekly_reports WHERE schedule_slot='2026-12-28T09:00:00Z'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected deferral at t+0 while triage is busy, got count=%d err=%v", count, err)
	}
	// Advance 31 minutes past deferral start while triage is STILL busy: fallback runs!
	schedNow = schedNow.Add(31 * time.Minute)
	if err := r.a.DriveWeeklyReport(ctx); err != nil {
		t.Fatal(err)
	}
	r.a.weeklyReports.wg.Wait()
	var writtenBy, fallbackReason string
	if err := r.a.Store.db.QueryRow(`SELECT written_by, fallback_reason FROM weekly_reports WHERE schedule_slot='2026-12-28T09:00:00Z'`).Scan(&writtenBy, &fallbackReason); err != nil {
		t.Fatalf("expected deterministic fallback report after 30m while triage stayed busy: %v", err)
	}
	if writtenBy != "mmhotline" || !strings.Contains(fallbackReason, "busy") {
		t.Fatalf("unexpected fallback metadata: writtenBy=%q reason=%q", writtenBy, fallbackReason)
	}
}

func TestWeeklyReportMultipartPushoverOrderingAcrossRetriesAndSlackBlocks(t *testing.T) {
	t.Parallel()
	// 1. Unit check: clean paragraph splitting and UTF-16 budget with emoji.
	longText := strings.Repeat("Paragraph one with complete sentences about server health and restore drills.\n\n", 25)
	parts := splitWeeklyReportMessage(longText, weeklyReportPushoverPartMaxRunes, weeklyReportPushoverMaxParts, utf8.RuneCountInString)
	if len(parts) < 2 || len(parts) > weeklyReportPushoverMaxParts {
		t.Fatalf("expected 2..%d Pushover parts, got %d", weeklyReportPushoverMaxParts, len(parts))
	}
	for i, part := range parts {
		if utf8.RuneCountInString(part) > weeklyReportPushoverPartMaxRunes {
			t.Fatalf("part %d exceeded limit: %d", i+1, utf8.RuneCountInString(part))
		}
	}
	emojiText := strings.Repeat("All servers healthy ✅ 🎉 and backups verified.\n\n", 120)
	tgParts := splitWeeklyReportMessage(emojiText, 1200, weeklyReportTelegramMaxParts, utf16Len)
	for i, part := range tgParts {
		if utf16Len(part) > 1200 {
			t.Fatalf("telegram part %d exceeded UTF-16 budget: %d", i+1, utf16Len(part))
		}
	}

	// 2. Verify Slack renders >3000-rune weekly reports across multiple blocks without truncation.
	var slackBody struct {
		Blocks []struct {
			Type string `json:"type"`
			Text struct {
				Text string `json:"text"`
			} `json:"text"`
		} `json:"blocks"`
	}
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_ = json.NewDecoder(req.Body).Decode(&slackBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"channel":"C12345","ts":"1700000000.000100"}`))
	}))
	defer slackServer.Close()
	slack := &SlackMessageContactMethodType{WorkspaceID: "T12345", BotToken: "xoxb-test", BaseURL: slackServer.URL, Client: slackServer.Client()}
	slackReportURL := "https://hotline.example.com/weekly-reports/0123456789abcdef0123456789abcdef"
	// Exceed 10 * 3000 runes to confirm the report URL is still preserved in a dedicated final block.
	bigReport := strings.Repeat("Weekly detail paragraph that must not be cut off mid-sentence.\n\n", 600) + "\n\n" + slackReportURL
	res := slack.Send(context.Background(), ContactMethodSend{
		Purpose:        "weekly_report",
		WeeklyReportID: "0123456789abcdef0123456789abcdef",
		PublicURL:      "https://hotline.example.com",
		Settings:       `{"slack_workspace_id":"T12345","slack_conversation_id":"C12345"}`,
		Text:           bigReport,
	})
	if res.State != "accepted" || len(slackBody.Blocks) < 2 {
		t.Fatalf("expected multi-block accepted Slack weekly report, got state=%s blocks=%d", res.State, len(slackBody.Blocks))
	}
	lastSlackBlock := slackBody.Blocks[len(slackBody.Blocks)-1].Text.Text
	if lastSlackBlock != slackReportURL {
		t.Fatalf("expected Slack final block to preserve report URL %q, got %q", slackReportURL, lastSlackBlock)
	}

	// 3. Verify multipart weekly report strictly preserves order across retries (Astra finding #5).
	a, admin, _ := coverageFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }
	a.WebURL = "https://hotline.example.com"

	var sentOrder []string
	failFirst := true
	stubPO := stubContactMethodType{
		send: func(_ context.Context, m ContactMethodSend) DeliveryResult {
			if failFirst && strings.Contains(m.Title, "(1/2)") {
				failFirst = false
				return DeliveryResult{State: "failed", Diagnostic: "temporary 503", Retryable: true}
			}
			sentOrder = append(sentOrder, m.Title)
			return DeliveryResult{State: "accepted", IDFromSendingService: "ok"}
		},
	}
	a.ContactMethodTypes = map[string]ContactMethodType{"pushover_notification": stubPO}

	po, err := a.SaveContactMethod(ctx, admin, ContactMethodInput{
		ContactMethodType: "pushover_notification",
		Fields:            map[string]string{"pushover_user_key": fakesendingservices.PushoverUserKey},
		Subscriptions:     []string{"sos", "warn"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Drain initial test message.
	_, _ = a.DispatchOne(ctx)
	sentOrder = nil

	// Queue a 2-part weekly report directly.
	rep := WeeklyReport{
		ID:          NewID(),
		PeriodStart: now.Add(-7 * 24 * time.Hour),
		PeriodEnd:   now,
		CreatedAt:   now,
		TriggeredBy: "manual",
		Title:       "Weekly summary: Team (Dec 7 to Dec 14)",
		FullText:    strings.Repeat("Section with complete sentences and clear instructions for the team.\n\n", 20),
	}
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO weekly_reports(id,schedule_slot,period_start,period_end,created_at,triggered_by,title,full_text,short_text,facts_text,written_by,triage_run_id,fallback_reason) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			rep.ID, "", rep.PeriodStart.Unix(), rep.PeriodEnd.Unix(), rep.CreatedAt.Unix(), rep.TriggeredBy, rep.Title, rep.FullText, rep.FullText, rep.FullText, "mmhotline", "", ""); err != nil {
			return err
		}
		_, err := a.queueWeeklyReportDeliveries(ctx, tx, rep, time.UTC)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = po

	// First dispatch attempts part (1/2) and gets a retryable failure (+5s backoff).
	if _, err := a.DispatchOne(ctx); err != nil {
		t.Fatal(err)
	}
	// Immediately dispatching again at t=0 MUST NOT send part (2/2) while part (1/2) is retrying!
	worked, err := a.DispatchOne(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if worked || len(sentOrder) != 0 {
		t.Fatalf("part 2 must wait while part 1 is retrying; worked=%v sent=%v", worked, sentOrder)
	}
	// Advance past backoff: part (1/2) succeeds first, THEN part (2/2)!
	now = now.Add(10 * time.Second)
	for i := 0; i < 4; i++ {
		if _, err := a.DispatchOne(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(sentOrder) != 2 || !strings.HasSuffix(sentOrder[0], "(1/2)") || !strings.HasSuffix(sentOrder[1], "(2/2)") {
		t.Fatalf("expected strict (1/2) then (2/2) order across retries, got %v", sentOrder)
	}
}

type stubContactMethodType struct {
	send func(context.Context, ContactMethodSend) DeliveryResult
}

func (s stubContactMethodType) Name() string { return "pushover_notification" }
func (s stubContactMethodType) Facts() ContactMethodTypeFacts {
	return ContactMethodTypeFacts{WakesPeople: true, AcceptedLabel: "Accepted"}
}
func (s stubContactMethodType) CheckSettings(context.Context, ContactMethodSettingsInput) (ContactMethodSettings, error) {
	return ContactMethodSettings{JSON: `{}`, SentTo: "stub"}, nil
}
func (s stubContactMethodType) Send(ctx context.Context, m ContactMethodSend) DeliveryResult {
	return s.send(ctx, m)
}

func TestUpgradeFormat8To9PreservesTriageAgentForeignKeys(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	formatOne, err := os.ReadFile(filepath.Join("testdata", "database_format_1.sql"))
	if err != nil {
		t.Fatal(err)
	}
	writeDatabase(t, dir, 1, string(formatOne),
		`INSERT INTO team_info(name) VALUES('FK Team')`,
		`INSERT INTO members(id,sign_in_email_address,name,role) VALUES('m1','a@example.com','A','administrator')`,
		`INSERT INTO triage_agent_internet_access(id,internet_access,changed_at,changed_by) VALUES(1,'listed_hosts_only',1,'setup')`,
		`INSERT INTO triage_agent_runs(id,purpose,coding_agent,credential_type,state,started_at,started_by) VALUES('run1','triage_session','codex','api_key','finished',100,'MMHotline')`,
		`INSERT INTO triage_agent_run_steps(run_id,sequence,occurred_at,kind,text) VALUES('run1',1,101,'message','hello')`,
		`INSERT INTO triage_agent_requests(run_id,request_id,kind,requested_at,outcome) VALUES('run1','req1','report',102,'recorded')`,
	)
	store, err := Open(dir)
	if err != nil {
		t.Fatalf("Open upgrading format 1->9 with child FK rows failed: %v", err)
	}
	defer store.Close()

	var stepCount, reqCount int
	if err := store.db.QueryRow(`SELECT count(*) FROM triage_agent_run_steps WHERE run_id='run1'`).Scan(&stepCount); err != nil || stepCount != 1 {
		t.Fatalf("stepCount=%d err=%v", stepCount, err)
	}
	if err := store.db.QueryRow(`SELECT count(*) FROM triage_agent_requests WHERE run_id='run1'`).Scan(&reqCount); err != nil || reqCount != 1 {
		t.Fatalf("reqCount=%d err=%v", reqCount, err)
	}
	// Confirm the new 'weekly_report' purpose is now accepted by the rebuilt CHECK constraint.
	if _, err := store.db.Exec(`INSERT INTO triage_agent_runs(id,purpose,coding_agent,credential_type,state,started_at,started_by) VALUES('run2','weekly_report','codex','api_key','finished',200,'MMHotline')`); err != nil {
		t.Fatalf("insert weekly_report run after upgrade failed: %v", err)
	}
}
