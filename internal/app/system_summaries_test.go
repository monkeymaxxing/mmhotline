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

func TestSystemSummarySettingsValidation(t *testing.T) {
	t.Parallel()
	valid := SettingsSystemSummary{EveryDays: intPtr(7), Weekday: intPtr(1), Hour: intPtr(9), Minute: intPtr(0)}
	var problems settingsProblems
	checkSystemSummarySettings(valid, &problems)
	if len(problems.list) != 0 {
		t.Fatalf("valid settings produced problems: %+v", problems.list)
	}
	// Leaving weekday set when every_days is not a multiple of 7 is valid (weekday is simply ignored).
	validNonWeekly := SettingsSystemSummary{EveryDays: intPtr(2), Weekday: intPtr(1), Hour: intPtr(9), Minute: intPtr(0)}
	problems = settingsProblems{}
	checkSystemSummarySettings(validNonWeekly, &problems)
	if len(problems.list) != 0 {
		t.Fatalf("every_days=2 with weekday=1 should be accepted: %+v", problems.list)
	}
	defaults := normalizedSystemSummarySettings(&SettingsSystemSummary{})
	if defaults.EveryDays != 7 || defaults.Weekday != 1 || defaults.Hour != 9 || defaults.Minute != 0 || !defaults.UseTriageAgent {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
	disabledAgent := normalizedSystemSummarySettings(&SettingsSystemSummary{UseTriageAgent: boolPtr(false)})
	if disabledAgent.UseTriageAgent {
		t.Fatal("expected use_triage_agent=false to be honored")
	}
	if normalizedSystemSummarySettings(nil) != nil {
		t.Fatal("nil system_summary must remain disabled")
	}

	invalid := SettingsSystemSummary{EveryDays: intPtr(0), Weekday: intPtr(8), Hour: intPtr(24), Minute: intPtr(60)}
	problems = settingsProblems{}
	checkSystemSummarySettings(invalid, &problems)
	if len(problems.list) != 4 {
		t.Fatalf("expected 4 problems, got %+v", problems.list)
	}

	tooLarge := SettingsSystemSummary{EveryDays: intPtr(366)}
	problems = settingsProblems{}
	checkSystemSummarySettings(tooLarge, &problems)
	if len(problems.list) != 1 {
		t.Fatalf("expected 1 problem for every_days=366, got %+v", problems.list)
	}
}

func TestSystemSummaryScheduleDescriptions(t *testing.T) {
	t.Parallel()
	utc := time.UTC
	cases := []struct {
		sched SystemSummarySchedule
		want  string
	}{
		{SystemSummarySchedule{EveryDays: 1, Weekday: 1, Hour: 9, Minute: 0, UseTriageAgent: true}, "Every day at 09:00 (UTC), written by the triage agent when set up"},
		{SystemSummarySchedule{EveryDays: 2, Weekday: 1, Hour: 8, Minute: 30, UseTriageAgent: true}, "Every 2 days at 08:30 (UTC), written by the triage agent when set up"},
		{SystemSummarySchedule{EveryDays: 7, Weekday: 1, Hour: 9, Minute: 0, UseTriageAgent: true}, "Every Monday at 09:00 (UTC), written by the triage agent when set up"},
		{SystemSummarySchedule{EveryDays: 14, Weekday: 5, Hour: 17, Minute: 0, UseTriageAgent: false}, "Every 14 days (Fridays) at 17:00 (UTC), written directly by MMHotline"},
		{SystemSummarySchedule{EveryDays: 30, Weekday: 1, Hour: 9, Minute: 0, UseTriageAgent: false}, "Every 30 days at 09:00 (UTC), written directly by MMHotline"},
	}
	for _, tc := range cases {
		if got := tc.sched.Description(utc); got != tc.want {
			t.Errorf("Description(%+v) = %q, want %q", tc.sched, got, tc.want)
		}
	}
}

func TestSystemSummaryScheduleSlotsAndDST(t *testing.T) {
	t.Parallel()
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	sched := SystemSummarySchedule{EveryDays: 7, Weekday: 1, Hour: 9, Minute: 0, UseTriageAgent: true}
	applied := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	// Just before Monday 09:00 EDT (2026-03-09, the day after US spring forward).
	before := time.Date(2026, 3, 9, 8, 59, 0, 0, ny)
	latest, next := systemSummarySlotTimes(before, ny, sched, applied, time.Time{})
	if got := latest.In(ny); got.Format("2006-01-02 15:04") != "2026-03-02 09:00" {
		t.Fatalf("latest before DST = %s, want 2026-03-02 09:00", got)
	}
	if got := next.In(ny); got.Format("2006-01-02 15:04") != "2026-03-09 09:00" {
		t.Fatalf("next across DST = %s, want 2026-03-09 09:00", got)
	}

	// At exact Monday 09:00 EDT.
	exact := time.Date(2026, 3, 9, 9, 0, 0, 0, ny)
	latest, next = systemSummarySlotTimes(exact, ny, sched, applied, time.Time{})
	if !latest.Equal(exact.UTC()) {
		t.Fatalf("latest at exact slot = %s, want %s", latest, exact.UTC())
	}
	if got := next.In(ny); got.Format("2006-01-02 15:04") != "2026-03-16 09:00" {
		t.Fatalf("next week = %s, want 2026-03-16 09:00", got)
	}

	// Daily schedule across spring-forward nonexistent wall-clock time (02:30 on 2026-03-08 in NY):
	// day after MUST return to 02:30 without carrying a shifted hour forward, and next must stay strictly > now.
	dailyGap := SystemSummarySchedule{EveryDays: 1, Weekday: 1, Hour: 2, Minute: 30, UseTriageAgent: true}
	gapStart := time.Date(2026, 3, 7, 10, 0, 0, 0, ny)
	gapDaySlot := slotAtCalendarDate(calendarNoonUTC(time.Date(2026, 3, 8, 0, 0, 0, 0, ny)), 0, 2, 30, ny)
	latest, next = systemSummarySlotTimes(gapDaySlot.Add(time.Minute), ny, dailyGap, gapStart, time.Time{})
	if !latest.Equal(gapDaySlot.UTC()) || !next.After(gapDaySlot.Add(time.Minute)) {
		t.Fatalf("spring-forward gap bracket failed: latest=%s next=%s", latest.In(ny), next.In(ny))
	}
	if got := next.In(ny); got.Format("2006-01-02 15:04") != "2026-03-09 02:30" {
		t.Fatalf("day after DST gap drifted from 02:30: got %s", got)
	}

	// Daily schedule across fall-back fold (01:30 occurs twice on 2026-11-01 in NY):
	// produces one deterministic slot on 2026-11-01 and next is 2026-11-02 01:30.
	dailyFold := SystemSummarySchedule{EveryDays: 1, Weekday: 1, Hour: 1, Minute: 30, UseTriageAgent: true}
	foldApplied := time.Date(2026, 10, 31, 10, 0, 0, 0, ny)
	foldNow := time.Date(2026, 11, 1, 2, 0, 0, 0, ny) // after both 01:30 occurrences
	latest, next = systemSummarySlotTimes(foldNow, ny, dailyFold, foldApplied, time.Time{})
	if got := latest.In(ny); got.Format("2006-01-02 15:04") != "2026-11-01 01:30" {
		t.Fatalf("fall-back fold latest = %s, want 2026-11-01 01:30", got)
	}
	if got := next.In(ny); got.Format("2006-01-02 15:04") != "2026-11-02 01:30" || !next.After(foldNow) {
		t.Fatalf("fall-back fold next = %s, want 2026-11-02 01:30", got)
	}
}

func TestSystemSummaryCustomCadencesAndLookbacks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Daily (every_days: 1): 12h miss window, "Last 1 day" lookback label.
	a, admin, _ := coverageFixture(t)
	now := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }
	if outcomes, err := a.applySettingsParts(ctx, Settings{SystemSummary: &SettingsSystemSummary{EveryDays: intPtr(1), Hour: intPtr(9), Minute: intPtr(0), UseTriageAgent: boolPtr(false)}}, nil, []settingsFilePart{settingsSystemSummaryPart}); err != nil || outcomes[0].State != "applied" {
		t.Fatalf("apply daily: %+v %v", outcomes, err)
	}
	// Fires at 09:00 same day.
	now = time.Date(2026, 12, 14, 9, 5, 0, 0, time.UTC)
	if err := a.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	a.systemSummaries.wg.Wait()
	summaries, _, _, _, err := a.SystemSummaries(ctx, admin)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("expected 1 daily summary, got %d (%v)", len(summaries), err)
	}
	if !strings.Contains(summaries[0].FullText, "Last 1 day:") {
		t.Fatalf("expected 'Last 1 day:' heading in daily summary:\n%s", summaries[0].FullText)
	}
	// Next day at 21:05 (12h 5m past 09:00): outside 12h miss window -> skipped!
	now = time.Date(2026, 12, 15, 21, 5, 0, 0, time.UTC)
	if err := a.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	a.systemSummaries.wg.Wait()
	summaries, _, _, _, err = a.SystemSummaries(ctx, admin)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("expected missed daily slot (>12h old) skipped, got %d (%v)", len(summaries), err)
	}

	// 2. Every 2 days (every_days: 2): editing ignored weekday or use_triage_agent preserves cadence.
	a2, admin2, _ := coverageFixture(t)
	now2 := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC) // Monday
	a2.Now = func() time.Time { return now2 }
	if outcomes, err := a2.applySettingsParts(ctx, Settings{SystemSummary: &SettingsSystemSummary{EveryDays: intPtr(2), Weekday: intPtr(1), Hour: intPtr(9), Minute: intPtr(0), UseTriageAgent: boolPtr(false)}}, nil, []settingsFilePart{settingsSystemSummaryPart}); err != nil || outcomes[0].State != "applied" {
		t.Fatalf("apply every 2 days: %+v %v", outcomes, err)
	}
	now2 = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC) // Mon 09:00 fires
	if err := a2.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	a2.systemSummaries.wg.Wait()
	// On Tuesday 10:00, edit ignored weekday (1 -> 5) and use_triage_agent: next slot must stay Wed 09:00 (not Thu)!
	now2 = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	if outcomes, err := a2.applySettingsParts(ctx, Settings{SystemSummary: &SettingsSystemSummary{EveryDays: intPtr(2), Weekday: intPtr(5), Hour: intPtr(9), Minute: intPtr(0), UseTriageAgent: boolPtr(false)}}, nil, []settingsFilePart{settingsSystemSummaryPart}); err != nil || outcomes[0].State != "applied" {
		t.Fatalf("reapply every 2 days: %+v %v", outcomes, err)
	}
	now2 = time.Date(2026, 12, 16, 9, 5, 0, 0, time.UTC) // Wed 09:05
	if err := a2.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	a2.systemSummaries.wg.Wait()
	summaries2, _, _, _, err := a2.SystemSummaries(ctx, admin2)
	if err != nil || len(summaries2) != 2 {
		t.Fatalf("expected 2nd every-2-days summary on Wednesday despite Tuesday ignored-weekday edit, got %d (%v)", len(summaries2), err)
	}
	if summaries2[0].ScheduleSlot != "2026-12-16T09:00:00Z" || !strings.Contains(summaries2[0].FullText, "Last 2 days:") {
		t.Fatalf("unexpected 2-day summary: slot=%q text=%s", summaries2[0].ScheduleSlot, summaries2[0].FullText)
	}

	// 3. Biweekly (every_days: 14, weekday: 1): anchors to Monday, steps +14 days, and preserves exact fortnight across timezone shift.
	chicago, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Fatal(err)
	}
	biweekly := SystemSummarySchedule{EveryDays: 14, Weekday: 1, Hour: 0, Minute: 30, UseTriageAgent: false}
	// Enabled Dec 7 01:00 UTC; first slot ran Monday 2026-12-14 00:30 UTC; now team switches time_zone to America/Chicago (where 00:30 UTC is Sunday 18:30 CST!).
	// Must preserve the established fortnight: latest = Mon Dec 14 00:30 CST, next = Mon Dec 28 00:30 CST (NOT Dec 21!).
	lastUTCSlot := time.Date(2026, 12, 14, 0, 30, 0, 0, time.UTC)
	appliedEarlier := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	checkTime := time.Date(2026, 12, 14, 10, 0, 0, 0, chicago)
	latest, next := systemSummarySlotTimes(checkTime, chicago, biweekly, appliedEarlier, lastUTCSlot)
	if got := latest.In(chicago).Format("2006-01-02 15:04"); got != "2026-12-14 00:30" {
		t.Fatalf("biweekly latest after timezone shift = %s, want 2026-12-14 00:30", got)
	}
	if got := next.In(chicago).Format("2006-01-02 15:04"); got != "2026-12-28 00:30" {
		t.Fatalf("biweekly next after timezone shift = %s, want 2026-12-28 00:30 (fortnight preserved)", got)
	}
	if latest.Sub(lastUTCSlot) >= biweekly.missWindow() {
		t.Fatalf("expected shifted same-day slot within missWindow of lastUTCSlot: diff=%s", latest.Sub(lastUTCSlot))
	}

	// 4. Writer-only edit (use_triage_agent: true -> false) while a summary is deferred preserves schedule_effective_at and still delivers that slot!
	aDef, adminDef, _ := coverageFixture(t)
	nowDef := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC) // Monday 08:00
	aDef.Now = func() time.Time { return nowDef }
	if outcomes, err := aDef.applySettingsParts(ctx, Settings{SystemSummary: &SettingsSystemSummary{EveryDays: intPtr(7), Weekday: intPtr(1), Hour: intPtr(9), Minute: intPtr(0), UseTriageAgent: boolPtr(true)}}, nil, []settingsFilePart{settingsSystemSummaryPart}); err != nil || outcomes[0].State != "applied" {
		t.Fatalf("apply deferred setup: %+v %v", outcomes, err)
	}
	// Simulate busy triage agent at 09:00 so Monday 09:00 is deferred.
	nowDef = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	aDef.triageAgent.mu.Lock()
	aDef.triageAgent.activeRun = &triageAgentActiveRun{id: "busy-def", purpose: "triage_session", done: make(chan struct{})}
	aDef.triageAgent.mu.Unlock()
	t.Cleanup(func() {
		aDef.triageAgent.mu.Lock()
		aDef.triageAgent.activeRun = nil
		aDef.triageAgent.mu.Unlock()
	})
	if err := aDef.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	aDef.systemSummaries.wg.Wait()
	// At 09:05, owner toggles use_triage_agent=false; Monday 09:00 must NOT be discarded and must now run immediately!
	nowDef = time.Date(2026, 12, 14, 9, 5, 0, 0, time.UTC)
	if outcomes, err := aDef.applySettingsParts(ctx, Settings{SystemSummary: &SettingsSystemSummary{EveryDays: intPtr(7), Weekday: intPtr(1), Hour: intPtr(9), Minute: intPtr(0), UseTriageAgent: boolPtr(false)}}, nil, []settingsFilePart{settingsSystemSummaryPart}); err != nil || outcomes[0].State != "applied" {
		t.Fatalf("toggle use_triage_agent=false: %+v %v", outcomes, err)
	}
	// Re-applying unchanged settings must report unchanged (fingerprint stable!).
	nowDef = time.Date(2026, 12, 14, 9, 6, 0, 0, time.UTC)
	if outcomes, err := aDef.applySettingsParts(ctx, Settings{SystemSummary: &SettingsSystemSummary{EveryDays: intPtr(7), Weekday: intPtr(1), Hour: intPtr(9), Minute: intPtr(0), UseTriageAgent: boolPtr(false)}}, nil, []settingsFilePart{settingsSystemSummaryPart}); err != nil || outcomes[0].State != "unchanged" {
		t.Fatalf("unchanged reapply should report unchanged, got %+v %v", outcomes, err)
	}
	if err := aDef.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	aDef.systemSummaries.wg.Wait()
	defSummaries, _, _, _, err := aDef.SystemSummaries(ctx, adminDef)
	if err != nil || len(defSummaries) != 1 || defSummaries[0].ScheduleSlot != "2026-12-14T09:00:00Z" || defSummaries[0].WrittenBy != "mmhotline" {
		t.Fatalf("expected deferred 09:00 summary to fire immediately after use_triage_agent=false, got %+v err=%v", defSummaries, err)
	}

	// 5. 30-day cadence lookback window covers 30 days.
	a30, admin30, _ := coverageFixture(t)
	now30 := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	a30.Now = func() time.Time { return now30 }
	if outcomes, err := a30.applySettingsParts(ctx, Settings{SystemSummary: &SettingsSystemSummary{EveryDays: intPtr(30), Hour: intPtr(9), Minute: intPtr(0), UseTriageAgent: boolPtr(false)}}, nil, []settingsFilePart{settingsSystemSummaryPart}); err != nil || outcomes[0].State != "applied" {
		t.Fatalf("apply 30-day: %+v %v", outcomes, err)
	}
	preview30, err := a30.PreviewSystemSummary(ctx, admin30, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview30.FullText, "Last 30 days:") || preview30.PeriodStart.Format("2006-01-02") != "2026-12-01" {
		t.Fatalf("expected 30-day lookback starting 2026-12-01, got start=%s text:\n%s", preview30.PeriodStart, preview30.FullText)
	}
}

func TestSystemSummaryChecksRecordRemoveAndOverdue(t *testing.T) {
	t.Parallel()
	a, admin, _ := coverageFixture(t)
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }
	ctx := context.Background()

	// Invalid inputs rejected.
	if _, err := a.RecordSystemSummaryCheck(ctx, admin, SystemSummaryCheckInput{CheckID: "Bad ID", Label: "x", Status: "ok", Summary: "y"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad check_id: %v", err)
	}
	if _, err := a.RecordSystemSummaryCheck(ctx, admin, SystemSummaryCheckInput{CheckID: "drill", Label: "Restore drill", Status: "bogus", Summary: "y"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad status: %v", err)
	}

	recorded, err := a.RecordSystemSummaryCheck(ctx, admin, SystemSummaryCheckInput{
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
	preview, err := a.PreviewSystemSummary(ctx, admin, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview.FullText, "Scheduled checks:") || !strings.Contains(preview.FullText, "Restore drill: OVERDUE") || !strings.Contains(preview.FullText, "Waiting on you:") || !strings.Contains(preview.FullText, "Next step: Ask your laptop coding agent") {
		t.Fatalf("expected overdue warning and next step in summary:\n%s", preview.FullText)
	}

	// Remove check: no longer listed.
	if err := a.RemoveSystemSummaryCheck(ctx, admin, "restore_drill"); err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveSystemSummaryCheck(ctx, admin, "restore_drill"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing absent check: %v", err)
	}
}

func TestSystemSummaryContactMethodOptInAndUpgrade(t *testing.T) {
	t.Parallel()
	a, admin, _ := coverageFixture(t)
	ctx := context.Background()

	// Automated voice call rejects receive_system_summary=true.
	_, err := a.SaveContactMethod(ctx, admin, ContactMethodInput{
		ContactMethodType:    "automated_voice_call",
		Fields:               map[string]string{"phone_number_to_call": "+14155550100"},
		Subscriptions:        []string{"sos"},
		ReceiveSystemSummary: boolPtr(true),
	})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for voice call system summary, got %v", err)
	}

	// Non-voice contact method defaults receive_system_summary=true.
	email, err := a.SaveContactMethod(ctx, admin, ContactMethodInput{
		ContactMethodType: "email",
		Fields:            map[string]string{"email_address": "founder@example.com"},
		Subscriptions:     []string{"sos", "warn"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !email.ReceiveSystemSummary {
		t.Fatal("expected email contact method to default receive_system_summary=true")
	}

	// Turning it off cancels an already queued system summary before dispatch.
	summary, queued, err := a.SendSystemSummaryNow(ctx, admin, true)
	if err != nil || queued != 1 {
		t.Fatalf("send-now: queued=%d err=%v", queued, err)
	}
	if _, err := a.SaveContactMethod(ctx, admin, ContactMethodInput{
		ID:                   email.ID,
		ContactMethodType:    "email",
		Fields:               map[string]string{"email_address": "founder@example.com"},
		ExpectedRevision:     email.Revision,
		Subscriptions:        []string{"sos", "warn"},
		ReceiveSystemSummary: boolPtr(false),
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
	_, deliveries, err := a.SystemSummaryByID(ctx, admin, summary.ID)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("deliveries=%+v err=%v", deliveries, err)
	}
	if deliveries[0].State != "cancelled" || !strings.Contains(deliveries[0].Reason, "system summaries turned off") {
		t.Fatalf("expected cancelled delivery, got state=%s reason=%q", deliveries[0].State, deliveries[0].Reason)
	}
}

func TestSystemSummaryScheduledRunIdempotencyAndMissWindow(t *testing.T) {
	t.Parallel()
	a, admin, _ := coverageFixture(t)
	ctx := context.Background()
	// Enable system summary on Monday 2026-12-14 at 14:00 UTC (5 hours AFTER Mon 09:00).
	now := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }

	if _, err := a.SaveContactMethod(ctx, admin, ContactMethodInput{
		ContactMethodType: "email",
		Fields:            map[string]string{"email_address": "founder@example.com"},
		Subscriptions:     []string{"sos", "warn"},
	}); err != nil {
		t.Fatal(err)
	}
	if outcomes, err := a.applySettingsParts(ctx, Settings{SystemSummary: &SettingsSystemSummary{}}, nil, []settingsFilePart{settingsSystemSummaryPart}); err != nil || outcomes[0].State != "applied" {
		t.Fatalf("apply system_summary: %+v %v", outcomes, err)
	}

	// Must NOT fire retroactively for Monday 09:00 that already passed before enabling.
	if err := a.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	a.systemSummaries.wg.Wait()
	summaries, _, _, _, err := a.SystemSummaries(ctx, admin)
	if err != nil || len(summaries) != 0 {
		t.Fatalf("expected 0 summaries before next Monday, got %d (%v)", len(summaries), err)
	}

	// Advance to next Monday 09:15 UTC (within 24h recovery window): fires once.
	now = time.Date(2026, 12, 21, 9, 15, 0, 0, time.UTC)
	if err := a.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	a.systemSummaries.wg.Wait()
	// Running again immediately must NOT create a duplicate.
	if err := a.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	a.systemSummaries.wg.Wait()
	summaries, _, _, _, err = a.SystemSummaries(ctx, admin)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("expected exactly 1 scheduled summary, got %d (%v)", len(summaries), err)
	}
	if summaries[0].ScheduleSlot != "2026-12-21T09:00:00Z" || summaries[0].TriggeredBy != "scheduled" {
		t.Fatalf("unexpected scheduled summary metadata: %+v", summaries[0])
	}

	// Simulate 3-week outage: jump to Jan 13 (Wednesday, >24h past Jan 11 Monday 09:00).
	// Must NOT replay missed slots.
	now = time.Date(2027, 1, 13, 12, 0, 0, 0, time.UTC)
	if err := a.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	a.systemSummaries.wg.Wait()
	summaries, _, _, _, err = a.SystemSummaries(ctx, admin)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("expected stale slots skipped after >24h outage, got %d (%v)", len(summaries), err)
	}
}

func TestSystemSummaryDeliveriesPushoverChatWebhookAndLegacyCompatibility(t *testing.T) {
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
	if !po.ReceiveSystemSummary {
		t.Fatal("Pushover contact method should opt into system summaries by default")
	}

	// Set up a webhook that receives JSON and verify system_summary fields.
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

	// Record a passing restore drill and send system summary.
	if _, err := r.a.RecordSystemSummaryCheck(ctx, r.s.Principal, SystemSummaryCheckInput{
		CheckID: "restore_drill",
		Label:   "Restore drill",
		Status:  "ok",
		Summary: "Passed in 2m 14s, at most 11s writes",
	}); err != nil {
		t.Fatal(err)
	}

	summary, queued, err := r.a.SendSystemSummaryNow(ctx, r.s.Principal, true)
	if err != nil || queued != 2 {
		t.Fatalf("send-now: queued=%d err=%v", queued, err)
	}
	for i := 0; i < 4; i++ {
		if _, err := r.a.DispatchOne(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// Verify Pushover received silent priority (-1), full text, and direct summary URL.
	msgs := r.fake.PushoverMessages()
	var summaryPO *fakesendingservices.PushoverMessage
	for i := range msgs {
		if strings.HasPrefix(msgs[i].Title, "System summary:") {
			summaryPO = &msgs[i]
		}
	}
	if summaryPO == nil {
		t.Fatalf("no Pushover system summary message sent: %+v", msgs)
	}
	if summaryPO.Priority != -1 {
		t.Fatalf("Pushover system summary priority = %d, want -1 (silent)", summaryPO.Priority)
	}
	if utf8.RuneCountInString(summaryPO.Message) > 1024 {
		t.Fatalf("Pushover system summary exceeded 1024 runes: %d", utf8.RuneCountInString(summaryPO.Message))
	}
	wantURL := "https://hotline.example.com/summaries/" + summary.ID
	if summaryPO.URL != wantURL {
		t.Fatalf("Pushover URL = %q, want %q", summaryPO.URL, wantURL)
	}
	if !strings.Contains(summaryPO.Message, "Restore drill") {
		t.Fatalf("Pushover message missing recorded check:\n%s", summaryPO.Message)
	}

	// Verify webhook received system_summary purpose and URL.
	if len(webhookPayloads) != 1 {
		t.Fatalf("expected 1 webhook payload, got %d", len(webhookPayloads))
	}
	if webhookPayloads[0]["delivery_purpose"] != "system_summary" || webhookPayloads[0]["mmhotline_system_summary_id"] != summary.ID || webhookPayloads[0]["system_summary_url"] != wantURL {
		t.Fatalf("unexpected webhook payload: %+v", webhookPayloads[0])
	}

	// Verify historical 'weekly_report' purpose normalizes to 'system_summary' in webhook JSON and displays as "System summary".
	rawLegacy, err := webhookBody(ContactMethodSend{
		DeliveryID:      "legacy-delivery",
		Purpose:         "weekly_report",
		SystemSummaryID: summary.ID,
		PublicURL:       "https://hotline.example.com",
		Title:           "Legacy summary",
		AlertMessage:    "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawLegacy), `"delivery_purpose":"system_summary"`) || !strings.Contains(string(rawLegacy), `"system_summary_url":"`+wantURL+`"`) {
		t.Fatalf("legacy webhook payload did not normalize: %s", rawLegacy)
	}
	if (Delivery{Purpose: "weekly_report"}).PurposeLabel() != "System summary" || (Delivery{Purpose: "system_summary"}).PurposeLabel() != "System summary" {
		t.Fatal("PurposeLabel must render System summary for both system_summary and legacy weekly_report rows")
	}

	// Verify failing-webhook backlog cancellation never drops either new system_summary or historical weekly_report rows.
	err = r.a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE contact_methods SET failures_in_a_row=?, failing_since=? WHERE id=?`, failuresBeforeKeepingOnlyNewest, now.Unix(), wh.ID); err != nil {
			return err
		}
		warn1 := Delivery{ID: NewID(), NotificationKey: "w1", ContactMethodID: wh.ID, ContactMethodRevision: wh.Revision, MemberID: "", ContactMethodType: "outgoing_webhook", SentTo: wh.SentTo, Purpose: "subscribed_alert", Severity: "warn", Subject: "w1", Message: "w1", State: "queued", CreatedAt: now, NextAttempt: now}
		warn2 := Delivery{ID: NewID(), NotificationKey: "w2", ContactMethodID: wh.ID, ContactMethodRevision: wh.Revision, MemberID: "", ContactMethodType: "outgoing_webhook", SentTo: wh.SentTo, Purpose: "subscribed_alert", Severity: "warn", Subject: "w2", Message: "w2", State: "queued", CreatedAt: now.Add(time.Second), NextAttempt: now.Add(time.Second)}
		ss := Delivery{ID: NewID(), NotificationKey: "ss1", SystemSummaryID: summary.ID, ContactMethodID: wh.ID, ContactMethodRevision: wh.Revision, MemberID: "", ContactMethodType: "outgoing_webhook", SentTo: wh.SentTo, Purpose: "system_summary", Severity: "info", Subject: "ss", Message: "ss", State: "queued", CreatedAt: now.Add(2 * time.Second), NextAttempt: now.Add(2 * time.Second)}
		legacy := Delivery{ID: NewID(), NotificationKey: "wk1", SystemSummaryID: summary.ID, ContactMethodID: wh.ID, ContactMethodRevision: wh.Revision, MemberID: "", ContactMethodType: "outgoing_webhook", SentTo: wh.SentTo, Purpose: "weekly_report", Severity: "info", Subject: "wk", Message: "wk", State: "queued", CreatedAt: now.Add(3 * time.Second), NextAttempt: now.Add(3 * time.Second)}
		for _, d := range []Delivery{warn1, warn2, ss, legacy} {
			if err := insertDelivery(ctx, tx, d); err != nil {
				return err
			}
		}
		if err := recordContactMethodOutcome(ctx, tx, warn1, false, now); err != nil {
			return err
		}
		var stateWarn1, stateWarn2, stateSS, stateLegacy string
		_ = tx.QueryRowContext(ctx, `SELECT state FROM deliveries WHERE id=?`, warn1.ID).Scan(&stateWarn1)
		_ = tx.QueryRowContext(ctx, `SELECT state FROM deliveries WHERE id=?`, warn2.ID).Scan(&stateWarn2)
		_ = tx.QueryRowContext(ctx, `SELECT state FROM deliveries WHERE id=?`, ss.ID).Scan(&stateSS)
		_ = tx.QueryRowContext(ctx, `SELECT state FROM deliveries WHERE id=?`, legacy.ID).Scan(&stateLegacy)
		if stateWarn1 != "cancelled" || stateWarn2 != "queued" || stateSS != "queued" || stateLegacy != "queued" {
			t.Fatalf("unexpected states after failing webhook cleanup: warn1=%s warn2=%s ss=%s legacy=%s", stateWarn1, stateWarn2, stateSS, stateLegacy)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSystemSummaryFleetViewOpenFindingsAndPages(t *testing.T) {
	t.Parallel()
	a, admin, _ := coverageFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }
	a.WebURL = "https://hotline.example.com"

	// Start a fake Unix fleet view socket returning 1 healthy server and 1 server needing attention.
	sockDir, err := os.MkdirTemp("/tmp", "mmh-ss-")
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

	summary, _, err := a.SendSystemSummaryNow(ctx, admin, true)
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
		if !strings.Contains(summary.FullText, want) {
			t.Fatalf("summary missing %q:\n%s", want, summary.FullText)
		}
	}
	if strings.Contains(summary.FullText, "**") {
		t.Fatalf("summary should clean raw markdown bold:\n%s", summary.FullText)
	}
	if strings.Contains(summary.FullText, "ignored item") {
		t.Fatalf("summary should not include 'Flaws with no fix yet':\n%s", summary.FullText)
	}

	// Verify /summaries and /summaries/{id} HTTP pages render cleanly with clickable links.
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

	for _, path := range []string{"/summaries", "/summaries/" + summary.ID} {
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
		if !strings.Contains(body, summary.Title) {
			t.Fatalf("GET %s missing summary title %q", path, summary.Title)
		}
		if path == "/summaries/"+summary.ID && !strings.Contains(body, `href="https://hotline.example.com/dashboard"`) {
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

func TestSystemSummaryWrittenByTriageAgentProxyIsolationAndFallback(t *testing.T) {
	t.Parallel()
	r := newTriageSessionRig(t, true)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	r.a.Now = func() time.Time { return now }
	r.a.WebURL = "https://ops.example.com"

	// Put custom system_summary_task.md and talking_with_the_team.md in the systems repository.
	repoDir := filepath.Join(r.a.Store.Dir, "systems_repository")
	if err := os.WriteFile(filepath.Join(repoDir, systemSummaryTaskFile), []byte("Keep it warm and concise for the founder.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, systemSummaryTalkingRulesFile), []byte("Write plain English.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Enable any_site internet access to prove summary proxy STILL restricts to model provider hosts only!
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

	// Run SendSystemSummaryNow in a goroutine while we drive the fake triage sandbox.
	type sendOutcome struct {
		summary SystemSummary
		queued  int
		err     error
	}
	done := make(chan sendOutcome, 1)
	go func() {
		rep, q, err := r.a.SendSystemSummaryNow(ctx, r.p, false)
		done <- sendOutcome{rep, q, err}
	}()

	run := r.nextRun(t)
	if run.request.AgentRole != triageagent.ReviewAgentRole || !run.request.NewEmptyHome || run.request.SystemsRepositoryBaseCommitID != "" {
		t.Fatalf("system summary run must use isolated review sandbox with fresh empty home and no repo bundle: %+v", run.request)
	}
	if !strings.Contains(run.request.Prompt, "Keep it warm and concise for the founder.") || !strings.Contains(run.request.Prompt, "Write plain English.") {
		t.Fatalf("prompt missing custom task or talking rules:\n%s", run.request.Prompt)
	}

	// Verify proxy refuses arbitrary hosts for system summary even under any_site!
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
		t.Fatalf("expected proxy 403 for non-provider host on system summary even with any_site, got %q (%q)", proxyResp, proxyBody)
	}

	// Complete the agent run with a fenced response that repeats the title (both should be cleaned).
	r.end(t, run, triageagent.Event{
		Event:  "finished",
		Answer: "```\nSystem summary: Fixture team (Dec 7 to Dec 14)\n\nEverything is healthy and quiet. Nothing needs your attention.\n```",
	})

	out := <-done
	if out.err != nil {
		t.Fatal(out.err)
	}
	if out.summary.WrittenBy != "triage_agent" || out.summary.TriageRunID == "" {
		t.Fatalf("expected triage_agent writer, got %+v", out.summary)
	}
	if out.summary.FullText != "Everything is healthy and quiet. Nothing needs your attention." {
		t.Fatalf("unexpected cleaned agent text: %q", out.summary.FullText)
	}
	if out.summary.FactsText == "" || out.summary.FactsText == out.summary.FullText {
		t.Fatalf("expected underlying FactsText to be stored separately: %q", out.summary.FactsText)
	}

	// Now verify fallback when the triage agent fails.
	go func() {
		rep, q, err := r.a.SendSystemSummaryNow(ctx, r.p, false)
		done <- sendOutcome{rep, q, err}
	}()
	failRun := r.nextRun(t)
	r.end(t, failRun, triageagent.Event{Event: "failed", Reason: "503 model provider unavailable"})
	failOut := <-done
	if failOut.err != nil {
		t.Fatal(failOut.err)
	}
	if failOut.summary.WrittenBy != "mmhotline" || !strings.Contains(failOut.summary.FallbackReason, "503 model provider unavailable") {
		t.Fatalf("expected mmhotline fallback, got %+v", failOut.summary)
	}
	if !strings.Contains(failOut.summary.FullText, "Note: MMHotline wrote this summary directly") || !strings.Contains(failOut.summary.FullText, "All quiet.") {
		t.Fatalf("fallback summary missing notice or facts:\n%s", failOut.summary.FullText)
	}

	// Verify scheduled DriveSystemSummary defers while another run is active,
	// then falls back cleanly after 30 minutes even if triage stays busy.
	schedNow := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	r.a.Now = func() time.Time { return schedNow }
	if outcomes, err := r.a.applySettingsParts(ctx, Settings{SystemSummary: &SettingsSystemSummary{}}, nil, []settingsFilePart{settingsSystemSummaryPart}); err != nil || outcomes[0].State != "applied" {
		t.Fatalf("apply system_summary: %+v %v", outcomes, err)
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
	if err := r.a.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	r.a.systemSummaries.wg.Wait()
	// Still deferred at t+0.
	var count int
	if err := r.a.Store.db.QueryRow(`SELECT count(*) FROM weekly_reports WHERE schedule_slot='2026-12-28T09:00:00Z'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected deferral at t+0 while triage is busy, got count=%d err=%v", count, err)
	}
	// Advance 31 minutes past deferral start while triage is STILL busy: fallback runs!
	schedNow = schedNow.Add(31 * time.Minute)
	if err := r.a.DriveSystemSummary(ctx); err != nil {
		t.Fatal(err)
	}
	r.a.systemSummaries.wg.Wait()
	var writtenBy, fallbackReason string
	if err := r.a.Store.db.QueryRow(`SELECT written_by, fallback_reason FROM weekly_reports WHERE schedule_slot='2026-12-28T09:00:00Z'`).Scan(&writtenBy, &fallbackReason); err != nil {
		t.Fatalf("expected deterministic fallback summary after 30m while triage stayed busy: %v", err)
	}
	if writtenBy != "mmhotline" || !strings.Contains(fallbackReason, "busy") {
		t.Fatalf("unexpected fallback metadata: writtenBy=%q reason=%q", writtenBy, fallbackReason)
	}
}

func TestSystemSummaryMultipartPushoverOrderingAcrossRetriesAndSlackBlocks(t *testing.T) {
	t.Parallel()
	// 1. Unit check: clean paragraph splitting and UTF-16 budget with emoji.
	longText := strings.Repeat("Paragraph one with complete sentences about server health and restore drills.\n\n", 25)
	parts := splitSystemSummaryMessage(longText, systemSummaryPushoverPartMaxRunes, systemSummaryPushoverMaxParts, utf8.RuneCountInString)
	if len(parts) < 2 || len(parts) > systemSummaryPushoverMaxParts {
		t.Fatalf("expected 2..%d Pushover parts, got %d", systemSummaryPushoverMaxParts, len(parts))
	}
	for i, part := range parts {
		if utf8.RuneCountInString(part) > systemSummaryPushoverPartMaxRunes {
			t.Fatalf("part %d exceeded limit: %d", i+1, utf8.RuneCountInString(part))
		}
	}
	emojiText := strings.Repeat("All servers healthy ✅ 🎉 and backups verified.\n\n", 120)
	tgParts := splitSystemSummaryMessage(emojiText, 1200, systemSummaryTelegramMaxParts, utf16Len)
	for i, part := range tgParts {
		if utf16Len(part) > 1200 {
			t.Fatalf("telegram part %d exceeded UTF-16 budget: %d", i+1, utf16Len(part))
		}
	}

	// 2. Verify Slack renders >3000-rune summaries across multiple blocks without truncation (both system_summary and legacy weekly_report).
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
	slackSummaryURL := "https://hotline.example.com/summaries/0123456789abcdef0123456789abcdef"
	bigSummary := strings.Repeat("Summary detail paragraph that must not be cut off mid-sentence.\n\n", 600) + "\n\n" + slackSummaryURL
	for _, purpose := range []string{"system_summary", "weekly_report"} {
		slackBody.Blocks = nil
		res := slack.Send(context.Background(), ContactMethodSend{
			Purpose:         purpose,
			SystemSummaryID: "0123456789abcdef0123456789abcdef",
			PublicURL:       "https://hotline.example.com",
			Settings:        `{"slack_workspace_id":"T12345","slack_conversation_id":"C12345"}`,
			Text:            bigSummary,
		})
		if res.State != "accepted" || len(slackBody.Blocks) < 2 {
			t.Fatalf("purpose=%s: expected multi-block accepted Slack summary, got state=%s blocks=%d", purpose, res.State, len(slackBody.Blocks))
		}
		lastSlackBlock := slackBody.Blocks[len(slackBody.Blocks)-1].Text.Text
		if lastSlackBlock != slackSummaryURL {
			t.Fatalf("purpose=%s: expected Slack final block to preserve summary URL %q, got %q", purpose, slackSummaryURL, lastSlackBlock)
		}
	}

	// 3. Verify multipart system summary strictly preserves order across retries.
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

	// Queue a 2-part system summary directly.
	rep := SystemSummary{
		ID:          NewID(),
		PeriodStart: now.Add(-7 * 24 * time.Hour),
		PeriodEnd:   now,
		CreatedAt:   now,
		TriggeredBy: "manual",
		Title:       "System summary: Team (Dec 7 to Dec 14)",
		FullText:    strings.Repeat("Section with complete sentences and clear instructions for the team.\n\n", 20),
	}
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO weekly_reports(id,schedule_slot,period_start,period_end,created_at,triggered_by,title,full_text,short_text,facts_text,written_by,triage_run_id,fallback_reason) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			rep.ID, "", rep.PeriodStart.Unix(), rep.PeriodEnd.Unix(), rep.CreatedAt.Unix(), rep.TriggeredBy, rep.Title, rep.FullText, rep.FullText, rep.FullText, "mmhotline", "", ""); err != nil {
			return err
		}
		_, err := a.queueSystemSummaryDeliveries(ctx, tx, rep, time.UTC)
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
	// Confirm the 'weekly_report' purpose is accepted by the rebuilt CHECK constraint.
	if _, err := store.db.Exec(`INSERT INTO triage_agent_runs(id,purpose,coding_agent,credential_type,state,started_at,started_by) VALUES('run2','weekly_report','codex','api_key','finished',200,'MMHotline')`); err != nil {
		t.Fatalf("insert weekly_report run after upgrade failed: %v", err)
	}
}
