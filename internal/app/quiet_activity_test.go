package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"mmhotline/internal/fakesendingservices"
	"mmhotline/internal/triageagent"
)

func TestQuietDefaultsForPersonalAndSharedContactMethods(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	ctx := context.Background()
	admin := memberFixture(t, a, "admin@example.test")

	for _, kind := range []string{"email", "pushover_notification", "slack_message", "telegram_message"} {
		cmt, ok := knownContactMethodType(kind)
		if !ok {
			t.Fatalf("unknown contact method type %s", kind)
		}
		if got := cmt.Facts().defaultSubscriptions(false); !slices.Equal(got, []string{"sos", "warn"}) {
			t.Fatalf("personal %s default subscriptions = %v, want [sos warn]", kind, got)
		}
		if got := cmt.Facts().defaultSubscriptions(true); !slices.Equal(got, []string{"sos", "warn"}) {
			t.Fatalf("shared %s default subscriptions = %v, want [sos warn]", kind, got)
		}
	}
	webhookType, _ := knownContactMethodType("outgoing_webhook")
	if got := webhookType.Facts().defaultSubscriptions(false); !slices.Equal(got, []string{"sos", "warn", "info"}) {
		t.Fatalf("personal webhook default subscriptions = %v, want [sos warn info]", got)
	}
	if got := webhookType.Facts().defaultSubscriptions(true); !slices.Equal(got, []string{"sos", "warn", "info"}) {
		t.Fatalf("shared webhook default subscriptions = %v, want [sos warn info]", got)
	}
	voiceType, _ := knownContactMethodType("automated_voice_call")
	if got := voiceType.Facts().defaultSubscriptions(false); !slices.Equal(got, []string{"sos"}) {
		t.Fatalf("voice call default subscriptions = %v, want [sos]", got)
	}

	// Verify system notice severities: personal availability is info.
	pa, err := a.SetPersonalAvailability(ctx, admin.Principal, "unavailable", a.Now().Add(2*time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetPersonalAvailability(ctx, admin.Principal, "unavailable", time.Time{}, pa.Revision); err != nil {
		t.Fatal(err)
	}
	rows, err := a.Store.db.Query(`SELECT severity, title FROM alerts ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var seen int
	for rows.Next() {
		var sev, title string
		if err := rows.Scan(&sev, &title); err != nil {
			t.Fatal(err)
		}
		if sev != "info" {
			t.Fatalf("availability notice %q has severity %q, want info", title, sev)
		}
		seen++
	}
	if seen != 2 {
		t.Fatalf("got %d availability notices, want 2", seen)
	}
}

func TestAlertsActivityViewsAndDashboardRecentActivity(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	ctx := context.Background()
	admin := memberFixture(t, a, "admin@example.test")
	src, err := createAlertSource(ctx, a, admin.Principal, "Monitoring")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 5, 15, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }

	admitSignedAlert(t, a, src, "sos", "app001: Public site is down", "app001/site")
	now = now.Add(time.Minute)
	admitSignedAlert(t, a, src, "warn", "db01: Disk space is over 85%", "db01/disk")
	now = now.Add(time.Minute)
	admitSignedAlert(t, a, src, "info", "desk01: Weekly updates finished", "desk01/updates")
	now = now.Add(time.Minute)
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		return RecordSystemAlert(ctx, tx, "availability", "", "info", "Responder is available again", "Availability restored.", now)
	}); err != nil {
		t.Fatal(err)
	}

	getHTML := func(path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		addAccessToken(req, admin.Principal.SignInEmailAddress)
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d: %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	configureAccessSignIn(t, a)

	// Default /alerts shows all items, live section, no "No SOS incident" clutter.
	allPage := getHTML("/alerts")
	if !strings.Contains(allPage, `id="alerts-list" data-live`) {
		t.Fatalf("/alerts missing live alerts-list section")
	}
	if strings.Contains(allPage, "No SOS incident") {
		t.Fatalf("/alerts still contains 'No SOS incident' clutter")
	}

	// Actionable tab shows SOS + Warning, hides Info.
	actionable := getHTML("/alerts?view=actionable")
	if !strings.Contains(actionable, "Public site is down") || !strings.Contains(actionable, "Disk space is over 85%") {
		t.Fatalf("/alerts?view=actionable missing SOS/warn items: %s", actionable)
	}
	if strings.Contains(actionable, "Weekly updates finished") || strings.Contains(actionable, "Responder is available again") {
		t.Fatalf("/alerts?view=actionable leaked info items")
	}

	// Activity tab shows Info, hides SOS/Warn.
	activity := getHTML("/alerts?view=activity")
	if !strings.Contains(activity, "Weekly updates finished") || !strings.Contains(activity, "Responder is available again") {
		t.Fatalf("/alerts?view=activity missing info items")
	}
	if strings.Contains(activity, "Disk space is over 85%") {
		t.Fatalf("/alerts?view=activity leaked warn item")
	}

	// Source filter: system shows only MMHotline notices.
	systemOnly := getHTML("/alerts?source=system")
	if !strings.Contains(systemOnly, "Responder is available again") || strings.Contains(systemOnly, "Weekly updates finished") {
		t.Fatalf("/alerts?source=system did not filter to system notices")
	}

	// Dashboard has live Recent activity panel linking to /alerts?view=activity.
	dash := getHTML("/dashboard")
	if !strings.Contains(dash, `id="recent-activity" data-live`) || !strings.Contains(dash, `/alerts?view=activity`) {
		t.Fatalf("/dashboard missing live recent-activity panel")
	}
}

func TestServersCardPrefersWhatIsCheckedAndUsesAlignedLabels(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	now := time.Date(2026, 11, 5, 15, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }
	payload := map[string]any{
		"nodes": []map[string]any{
			{
				"name":                        "app001",
				"state":                       "reporting",
				"exit_code":                   1,
				"this_node_is_in_node_groups": []string{"app_servers"},
				"report": map[string]any{
					"summary": map[string]any{
						"attention": []map[string]any{
							{
								"check":           "disks/every_filesystem_is_below_95_percent_full",
								"what_is_checked": "Disk space (urgent)",
								"state":           "failing",
								"alert_severity":  "sos",
								"since":           now.Add(-5 * time.Minute).Format(time.RFC3339),
								"message":         "/ is 96% full",
							},
						},
					},
				},
			},
			{
				"name":                        "db01",
				"state":                       "reporting",
				"exit_code":                   0,
				"this_node_is_in_node_groups": []string{"database_servers"},
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	startFakeFleetView(t, a, string(raw))
	panels := a.readSystemPanels(context.Background())
	if panels.ServersSummary() != "1 of 2 SOS" {
		t.Fatalf("ServersSummary = %q, want %q", panels.ServersSummary(), "1 of 2 SOS")
	}
	if len(panels.ServersNeedingAttention) != 1 {
		t.Fatalf("attention servers = %d, want 1", len(panels.ServersNeedingAttention))
	}
	srv := panels.ServersNeedingAttention[0]
	if got := serverSeverityLabel(srv.Severity); got != "SOS" {
		t.Fatalf("serverSeverityLabel = %q, want SOS", got)
	}
	groups := groupServerChecks(srv.Checks)
	if len(groups) != 1 || groups[0].Title != "Disk space (urgent)" {
		t.Fatalf("groups = %+v, want Title='Disk space (urgent)'", groups)
	}
}

func TestNonAdminPushoverCardHidesSudoCommand(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	ctx := context.Background()
	fake := fakesendingservices.New()
	fakeServer := httptest.NewServer(fake)
	t.Cleanup(fakeServer.Close)
	admin := memberFixture(t, a, "admin@example.test")
	member, _ := addMember(t, a, "Regular Member", RoleMember)
	if err := a.LoadSendingServiceSetups(ctx, nil, fakeServer.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetUpSendingService(ctx, admin.Principal, "pushover", map[string]string{
		"pushover_application_token": fakesendingservices.PushoverApplicationToken,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveContactMethod(ctx, member, ContactMethodInput{
		ContactMethodType: "pushover_notification",
		Fields:            map[string]string{"pushover_user_key": fakesendingservices.PushoverUserKey},
		Subscriptions:     []string{"warn", "sos"},
	}); err != nil {
		t.Fatal(err)
	}
	configureAccessSignIn(t, a)
	req := httptest.NewRequest(http.MethodGet, "/contact-methods", nil)
	addAccessToken(req, member.SignInEmailAddress)
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "sudo mmhotline incidents send-test-sos") {
		t.Fatalf("non-admin contact-methods page leaked sudo command")
	}
	if !strings.Contains(body, "Use Send test SOS below") || !strings.Contains(body, `action="/contact-methods/test-sos"`) {
		t.Fatalf("non-admin contact-methods page missing self-service Send test SOS button")
	}

	// Self-service test SOS succeeds for the member's own Pushover card, and is
	// refused when targeting another member's Pushover card.
	other := memberFixture(t, a, "other@example.test")
	if _, err := a.SaveContactMethod(ctx, other.Principal, ContactMethodInput{
		ContactMethodType: "pushover_notification",
		Fields:            map[string]string{"pushover_user_key": fakesendingservices.PushoverUserKey},
		Subscriptions:     []string{"warn", "sos"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.SendTestSOS(ctx, member, member.SignInEmailAddress); err != nil {
		t.Fatalf("member self-service SendTestSOS failed: %v", err)
	}
	if _, _, err := a.SendTestSOS(ctx, member, other.Principal.SignInEmailAddress); err == nil {
		t.Fatalf("non-admin SendTestSOS for another member unexpectedly succeeded")
	}
	if _, _, err := a.SendTestSOS(ctx, member, ""); err == nil {
		t.Fatalf("non-admin team-wide SendTestSOS unexpectedly succeeded")
	}
}

func TestEmailBodyOmitsDuplicateTitleStripsBoilerplateAndUsesTeamZone(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	ctx := context.Background()
	admin := memberFixture(t, a, "admin@example.test")
	adminMember, err := a.CurrentMember(ctx, admin.Principal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveSchedule(ctx, admin.Principal, ScheduleConfig{
		Kind:              "weekly_rotation",
		TimeZone:          "America/New_York",
		HandoffWeekday:    1,
		HandoffHour:       9,
		FirstStartDate:    "2026-10-26",
		RotationMemberIDs: []string{adminMember.ID},
		BackupKind:        "next_in_rotation",
	}, 0); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 30, 17, 45, 0, 0, time.UTC) // 13:45 EDT
	a.Now = func() time.Time { return now }
	if _, err := a.SaveContactMethod(ctx, admin.Principal, ContactMethodInput{
		ContactMethodType: "email",
		Fields:            map[string]string{"email_address": "ops@example.test"},
		Subscriptions:     []string{"warn", "sos"},
	}); err != nil {
		t.Fatal(err)
	}
	src, err := createAlertSource(ctx, a, admin.Principal, "Monitoring")
	if err != nil {
		t.Fatal(err)
	}
	sender := &recordingEmailSender{}
	// Clear the save test email first.
	if _, err := dispatchWith(a, "https://mmhotline.example.com", sender); err != nil {
		t.Fatal(err)
	}
	bodyJSON := `{"severity":"warn","title":"db01: Disk space is over 85%","message":"Root disk is at 87%.\n\nSent by the MMWatchdog fleet hub on util01.\nTo inspect: mmwatchdog status"}`
	if _, _, _, err := a.AdmitGeneric(ctx, src.Source.ID, alertSignature(src.Secret, now, []byte(bodyJSON)), []byte(bodyJSON)); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatchWith(a, "https://mmhotline.example.com", sender); err != nil {
		t.Fatal(err)
	}
	msgs := sender.messages()
	var warnEmail *ContactMethodSend
	for i := range msgs {
		if msgs[i].Purpose == "subscribed_alert" {
			warnEmail = &msgs[i]
		}
	}
	if warnEmail == nil {
		t.Fatalf("no subscribed_alert email sent: %+v", msgs)
	}
	if warnEmail.Subject != "[Warning] db01: Disk space is over 85%" {
		t.Fatalf("Subject = %q", warnEmail.Subject)
	}
	if strings.HasPrefix(warnEmail.Text, "Warning: db01: Disk space is over 85%") {
		t.Fatalf("Email body duplicated subject on line 1:\n%s", warnEmail.Text)
	}
	if strings.Contains(warnEmail.Text, "Sent by the MMWatchdog") {
		t.Fatalf("Email body kept MMWatchdog boilerplate:\n%s", warnEmail.Text)
	}
	if !strings.Contains(warnEmail.Text, "Time: 13:45 EDT") {
		t.Fatalf("Email body missing team-timezone Time footer:\n%s", warnEmail.Text)
	}
	if strings.Contains(warnEmail.Text, "2026-10-30T17:45:00Z") {
		t.Fatalf("Email body leaked raw UTC ISO timestamp:\n%s", warnEmail.Text)
	}
}

func TestIsPublicSiteSOSTitleRequiresExplicitPublicSiteSignal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		title string
		want  bool
	}{
		{"util01: shop is not answering at its public address", true},
		{"util01: shop answers at its public host name", true},
		{"public_sites/shop_answers_at_its_public_host_name", true},
		{"Public site shop is down", true},
		{"db01 is unreachable", false},
		{"The server db02 stopped answering", false},
		{"website deploy job failed on util01", false},
	} {
		if got := isPublicSiteSOSTitle(tc.title); got != tc.want {
			t.Errorf("isPublicSiteSOSTitle(%q) = %v, want %v", tc.title, got, tc.want)
		}
	}
}

func TestAlertsPageDoesNotFoldSOSReportRow(t *testing.T) {
	parallelStartingProcesses(t)
	r := newHeldWarnRig(t, 15)
	warn := r.warnArrives(t, "db01: Disk is over 85% full", "db01/disk")
	run := r.runStarted(t)
	r.at(t, time.Minute)
	answer := report(t, run, json.NewDecoder(run.connection), "0000000000000099", "sos", "# Database disk is completely full\n\nPostgres writes stopped.", warn.ID)
	if answer.Outcome != triageagent.ReportRecorded {
		t.Fatalf("report answer: %+v", answer)
	}
	sendTriageEvent(t, run, triageagent.Event{Event: "finished", Answer: "Reported SOS."})
	waitNoTriageRun(t, r.a)

	var reportID, incID string
	if err := r.a.Store.db.QueryRow(`SELECT a.id, a.incident_id FROM alerts a JOIN triage_agent_requests q ON q.report_alert_id=a.id WHERE q.request_id='0000000000000099'`).Scan(&reportID, &incID); err != nil || reportID == "" || incID == "" {
		t.Fatalf("lookup SOS report/incident: %q %q %v", reportID, incID, err)
	}
	body := r.get(t, "/alerts")
	if !strings.Contains(body, "/alerts/"+reportID) || !strings.Contains(body, "/incidents/"+incID) {
		t.Fatalf("SOS triage report row or incident link was folded away:\n%s", body)
	}
}
