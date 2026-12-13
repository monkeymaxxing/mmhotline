package app

import (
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
	if defaults.Weekday != 1 || defaults.Hour != 9 || defaults.Minute != 0 {
		t.Fatalf("unexpected defaults: %+v", defaults)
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
	sched := WeeklyReportSchedule{Weekday: 1, Hour: 9, Minute: 0}

	// Just before Monday 09:00 EDT (2026-03-09, the day after US spring forward).
	before := time.Date(2026, 3, 9, 8, 59, 0, 0, ny)
	latest, next := weeklyReportSlots(sched, ny, before)
	if got := latest.In(ny); got.Format("2006-01-02 15:04") != "2026-03-02 09:00" {
		t.Fatalf("latest before DST = %s, want 2026-03-02 09:00", got)
	}
	if got := next.In(ny); got.Format("2006-01-02 15:04") != "2026-03-09 09:00" {
		t.Fatalf("next across DST = %s, want 2026-03-09 09:00", got)
	}

	// At exact Monday 09:00 EDT.
	exact := time.Date(2026, 3, 9, 9, 0, 0, 0, ny)
	latest, next = weeklyReportSlots(sched, ny, exact)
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

	// Advance 9 days: check becomes overdue in preview.
	now = now.Add(9 * 24 * time.Hour)
	preview, err := a.PreviewWeeklyReport(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview.FullText, "Restore drill: OVERDUE") || !strings.Contains(preview.FullText, "Waiting on you:") {
		t.Fatalf("expected overdue warning in report:\n%s", preview.FullText)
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
	report, queued, err := a.SendWeeklyReportNow(ctx, admin)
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
	reports, _, _, _, err := a.WeeklyReports(ctx, admin)
	if err != nil || len(reports) != 0 {
		t.Fatalf("expected 0 reports before next Monday, got %d (%v)", len(reports), err)
	}

	// Advance to next Monday 09:15 UTC (within 24h recovery window): fires once.
	now = time.Date(2026, 12, 21, 9, 15, 0, 0, time.UTC)
	if err := a.DriveWeeklyReport(ctx); err != nil {
		t.Fatal(err)
	}
	// Running again immediately must NOT create a duplicate.
	if err := a.DriveWeeklyReport(ctx); err != nil {
		t.Fatal(err)
	}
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

	report, queued, err := r.a.SendWeeklyReportNow(ctx, r.s.Principal)
	if err != nil || queued != 2 {
		t.Fatalf("send-now: queued=%d err=%v", queued, err)
	}
	for i := 0; i < 4; i++ {
		if _, err := r.a.DispatchOne(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// Verify Pushover received silent priority (-1), short text, and direct report URL.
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

	// Verify chat fitChatMessage preserves BOTH title and trailing report URL even on long body (Astra finding #2).
	longBody := strings.Repeat("Long week detail line.\n", 200)
	chatText := report.Title + "\n\n" + longBody + "\n\n" + wantURL
	fitted := fitChatMessage(chatText, longBody, func(s string) bool { return utf8.RuneCountInString(s) <= 3000 })
	if !strings.HasPrefix(fitted, report.Title+"\n\n") || !strings.HasSuffix(fitted, "\n\n"+wantURL) {
		t.Fatalf("fitChatMessage lost title or URL:\nstart=%q\nend=%q", fitted[:min(80, len(fitted))], fitted[max(0, len(fitted)-80):])
	}

	// Verify failing-webhook backlog cancellation never drops a weekly report and weekly report never displaces a warning (Astra finding #1).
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

	// Write triage_agent_notes/open_software_findings.md in MMHotline's systems_repository copy.
	notesDir := filepath.Join(a.Store.Dir, "systems_repository", "triage_agent_notes")
	if err := os.MkdirAll(notesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	findingsDoc := "# Open software findings\n\n## Findings a person must act on\n\n- openssl 3.0.15: update on db01 (CVE-2026-0001)\n\n## Flaws with no fix yet\n\n- ignored item\n"
	if err := os.WriteFile(filepath.Join(notesDir, "open_software_findings.md"), []byte(findingsDoc), 0o644); err != nil {
		t.Fatal(err)
	}

	report, _, err := a.SendWeeklyReportNow(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"1 of 2 servers need attention",
		"db01 (Kernel update waiting for reboot)",
		"Software finding: openssl 3.0.15",
		"Waiting on you:",
	} {
		if !strings.Contains(report.FullText, want) {
			t.Fatalf("report missing %q:\n%s", want, report.FullText)
		}
	}
	if strings.Contains(report.FullText, "ignored item") {
		t.Fatalf("report should not include 'Flaws with no fix yet':\n%s", report.FullText)
	}

	// Verify /weekly-reports and /weekly-reports/{id} HTTP pages render cleanly.
	handler := a.Handler()
	reqList := httptest.NewRequest(http.MethodGet, "/weekly-reports", nil)
	reqList.Header.Set("Cf-Access-Authenticated-User-Email", admin.SignInEmailAddress)
	// Sign in using a one-time link to obtain a real session cookie.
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
		if !strings.Contains(resp.Body.String(), report.Title) {
			t.Fatalf("GET %s missing report title %q", path, report.Title)
		}
	}
}

func TestReadOpenSoftwareFindingsFormats(t *testing.T) {
	t.Parallel()
	tableDoc := "# Open software findings\n\n### Findings a person must act on:\n\n1. curl 8.5.0: update on app001\n| Package | Server |\n| --- | --- |\n| nginx | lb01 |\n\n### Flaws with no fix yet\n\n1. ignored\n"
	tablePath := filepath.Join(t.TempDir(), "open_software_findings.md")
	if err := os.WriteFile(tablePath, []byte(tableDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	parsed := readOpenSoftwareFindings(tablePath)
	if len(parsed) != 2 || !strings.Contains(parsed[0], "curl 8.5.0") || !strings.Contains(parsed[1], "nginx - lb01") {
		t.Fatalf("unexpected parsed findings: %#v", parsed)
	}
}
