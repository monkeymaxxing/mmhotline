package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"mmhotline/internal/triageagent"
)

const triageAgentRunsTableColumnsFormat9 = ` id TEXT PRIMARY KEY, purpose TEXT NOT NULL CHECK(purpose IN ('setup_test','sign_in_check','triage_session','software_review','commit_review','review_agent_setup_test','review_agent_sign_in_check','playbook_review','weekly_report')),
 coding_agent TEXT NOT NULL, credential_type TEXT NOT NULL, coding_agent_session_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('running','finished','stopped','failed')),
 started_at INTEGER NOT NULL, started_by TEXT NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0,
 answer TEXT NOT NULL DEFAULT '', failure_reason TEXT NOT NULL DEFAULT '', cost_in_us_dollars REAL,
 input_tokens INTEGER NOT NULL DEFAULT 0, cached_input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
 coding_agent_session_total_cost_in_us_dollars REAL,
 coding_agent_session_total_input_tokens INTEGER NOT NULL DEFAULT 0,
 coding_agent_session_total_cached_input_tokens INTEGER NOT NULL DEFAULT 0,
 coding_agent_session_total_output_tokens INTEGER NOT NULL DEFAULT 0,
 triage_session_id TEXT NOT NULL DEFAULT '',
 inventory_servers_not_listed_because TEXT NOT NULL DEFAULT '',
 vendor_page_hosts_not_listed_because TEXT NOT NULL DEFAULT '',
 ` + runEndCauseColumn

const triageAgentRunsTableColumnsFormat10 = ` id TEXT PRIMARY KEY, purpose TEXT NOT NULL CHECK(purpose IN ('setup_test','sign_in_check','triage_session','software_review','commit_review','review_agent_setup_test','review_agent_sign_in_check','playbook_review','weekly_report','proposal_prep')),
 coding_agent TEXT NOT NULL, credential_type TEXT NOT NULL, coding_agent_session_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('running','finished','stopped','failed')),
 started_at INTEGER NOT NULL, started_by TEXT NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0,
 answer TEXT NOT NULL DEFAULT '', failure_reason TEXT NOT NULL DEFAULT '', cost_in_us_dollars REAL,
 input_tokens INTEGER NOT NULL DEFAULT 0, cached_input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
 coding_agent_session_total_cost_in_us_dollars REAL,
 coding_agent_session_total_input_tokens INTEGER NOT NULL DEFAULT 0,
 coding_agent_session_total_cached_input_tokens INTEGER NOT NULL DEFAULT 0,
 coding_agent_session_total_output_tokens INTEGER NOT NULL DEFAULT 0,
 triage_session_id TEXT NOT NULL DEFAULT '',
 inventory_servers_not_listed_because TEXT NOT NULL DEFAULT '',
 vendor_page_hosts_not_listed_because TEXT NOT NULL DEFAULT '',
 ` + runEndCauseColumn

const triageAgentRunsTableColumns = ` id TEXT PRIMARY KEY, purpose TEXT NOT NULL CHECK(purpose IN ('setup_test','sign_in_check','triage_session','software_review','commit_review','review_agent_setup_test','review_agent_sign_in_check','playbook_review','weekly_report','proposal_prep','auto_update_smoke_check')),
 coding_agent TEXT NOT NULL, credential_type TEXT NOT NULL, coding_agent_session_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('running','finished','stopped','failed')),
 started_at INTEGER NOT NULL, started_by TEXT NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0,
 answer TEXT NOT NULL DEFAULT '', failure_reason TEXT NOT NULL DEFAULT '', cost_in_us_dollars REAL,
 input_tokens INTEGER NOT NULL DEFAULT 0, cached_input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
 coding_agent_session_total_cost_in_us_dollars REAL,
 coding_agent_session_total_input_tokens INTEGER NOT NULL DEFAULT 0,
 coding_agent_session_total_cached_input_tokens INTEGER NOT NULL DEFAULT 0,
 coding_agent_session_total_output_tokens INTEGER NOT NULL DEFAULT 0,
 triage_session_id TEXT NOT NULL DEFAULT '',
 inventory_servers_not_listed_because TEXT NOT NULL DEFAULT '',
 vendor_page_hosts_not_listed_because TEXT NOT NULL DEFAULT '',
 ` + runEndCauseColumn

const triageAgentRunsColumnNames = `id,purpose,coding_agent,credential_type,coding_agent_session_id,state,started_at,started_by,ended_at,answer,failure_reason,cost_in_us_dollars,input_tokens,cached_input_tokens,output_tokens,coding_agent_session_total_cost_in_us_dollars,coding_agent_session_total_input_tokens,coding_agent_session_total_cached_input_tokens,coding_agent_session_total_output_tokens,triage_session_id,inventory_servers_not_listed_because,vendor_page_hosts_not_listed_because,end_cause`

// SQLite tables and columns keep their original format 8/9 names per store.go's
// schema compatibility rule so existing installations upgrade without migration.
const weeklyReportSchemaFormat8 = `
CREATE TABLE weekly_report_checks (
 check_id TEXT PRIMARY KEY,
 label TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('ok','warn','failed','skipped')),
 summary TEXT NOT NULL,
 expected_every_days INTEGER NOT NULL DEFAULT 8,
 recorded_at INTEGER NOT NULL,
 recorded_by TEXT NOT NULL
);
CREATE TABLE weekly_reports (
 id TEXT PRIMARY KEY,
 schedule_slot TEXT NOT NULL DEFAULT '',
 period_start INTEGER NOT NULL,
 period_end INTEGER NOT NULL,
 created_at INTEGER NOT NULL,
 triggered_by TEXT NOT NULL,
 title TEXT NOT NULL,
 full_text TEXT NOT NULL,
 short_text TEXT NOT NULL
);
CREATE UNIQUE INDEX weekly_reports_schedule_slot ON weekly_reports(schedule_slot) WHERE schedule_slot != '';
CREATE INDEX weekly_reports_created_at ON weekly_reports(created_at DESC);
`

const weeklyReportSchema = `
CREATE TABLE weekly_report_checks (
 check_id TEXT PRIMARY KEY,
 label TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('ok','warn','failed','skipped')),
 summary TEXT NOT NULL,
 expected_every_days INTEGER NOT NULL DEFAULT 8,
 recorded_at INTEGER NOT NULL,
 recorded_by TEXT NOT NULL
);
CREATE TABLE weekly_reports (
 id TEXT PRIMARY KEY,
 schedule_slot TEXT NOT NULL DEFAULT '',
 period_start INTEGER NOT NULL,
 period_end INTEGER NOT NULL,
 created_at INTEGER NOT NULL,
 triggered_by TEXT NOT NULL,
 title TEXT NOT NULL,
 full_text TEXT NOT NULL,
 short_text TEXT NOT NULL,
 facts_text TEXT NOT NULL DEFAULT '',
 written_by TEXT NOT NULL DEFAULT 'mmhotline',
 triage_run_id TEXT NOT NULL DEFAULT '',
 fallback_reason TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX weekly_reports_schedule_slot ON weekly_reports(schedule_slot) WHERE schedule_slot != '';
CREATE INDEX weekly_reports_created_at ON weekly_reports(created_at DESC);
`

const (
	systemSummaryPartName                = "system_summary"
	systemSummaryTaskFile                = "system_summary_task.md"
	systemSummaryTalkingRulesFile        = "talking_with_the_team.md"
	defaultSystemSummaryEveryDays        = 7
	minSystemSummaryEveryDays            = 1
	maxSystemSummaryEveryDays            = 365
	defaultSystemSummaryWeekday          = 1 // Monday (ISO 1=Monday..7=Sunday)
	defaultSystemSummaryHour             = 9
	defaultSystemSummaryMinute           = 0
	defaultSystemSummaryExpectedDays     = 8
	maxSystemSummaryChecks               = 100
	maxSystemSummariesRetained           = 60
	systemSummaryTriageDeferLimit        = 30 * time.Minute
	systemSummaryPushoverPartMaxRunes    = 960
	systemSummaryPushoverMaxParts        = 4
	systemSummaryTelegramMaxParts        = 4
	systemSummaryMaxAnswerRunes          = 16000
	systemSummaryPromptFileMaxBytes      = 32 * 1024
	openSoftwareFindingsMaxBytes         = 64 * 1024
	systemSummaryStoppedForTriageSession = "MMHotline stopped the system summary run because a triage session needed the agent."
)

var (
	systemSummaryCheckIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	// systemSummaryRunTimeLimit bounds one triage-agent summary run so a hung
	// model call falls back to MMHotline's deterministic facts summary.
	systemSummaryRunTimeLimit = 5 * time.Minute
)

// systemSummaryRuntime guards background system summary generation so it runs
// off the main scheduler loop without overlapping itself or blocking fallback.
type systemSummaryRuntime struct {
	mu            sync.Mutex
	inFlight      bool
	deferredSlot  string
	deferredSince time.Time
	wg            sync.WaitGroup
}

// addWeeklyReports is database format 8: adds system summary opt-in on contact
// methods, weekly_report_id on deliveries, and the weekly_report_checks and
// weekly_reports tables. Existing non-voice contact methods opt in so upgraded
// installations start receiving summaries without recreating methods.
func addWeeklyReports(tx *sql.Tx) error {
	for _, statement := range []string{
		`ALTER TABLE contact_methods ADD COLUMN receive_weekly_report INTEGER NOT NULL DEFAULT 0`,
		`UPDATE contact_methods SET receive_weekly_report=1 WHERE contact_method_type != 'automated_voice_call'`,
		`ALTER TABLE deliveries ADD COLUMN weekly_report_id TEXT NOT NULL DEFAULT ''`,
		weeklyReportSchemaFormat8,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

// upgradeWeeklyReportsForTriageAgent is database format 9: widens
// triage_agent_runs.purpose to allow 'weekly_report' and adds writer metadata
// columns to weekly_reports.
func upgradeWeeklyReportsForTriageAgent(tx *sql.Tx) error {
	for _, statement := range []string{
		`CREATE TABLE triage_agent_runs_new (` + triageAgentRunsTableColumnsFormat9 + `)`,
		`INSERT INTO triage_agent_runs_new(` + triageAgentRunsColumnNames + `) SELECT ` + triageAgentRunsColumnNames + ` FROM triage_agent_runs`,
		`DROP TABLE triage_agent_runs`,
		`ALTER TABLE triage_agent_runs_new RENAME TO triage_agent_runs`,
		triageAgentRunsStartedAtIndex,
		`ALTER TABLE weekly_reports ADD COLUMN facts_text TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE weekly_reports ADD COLUMN written_by TEXT NOT NULL DEFAULT 'mmhotline'`,
		`ALTER TABLE weekly_reports ADD COLUMN triage_run_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE weekly_reports ADD COLUMN fallback_reason TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

// SystemSummarySchedule is the normalized system summary schedule kept in
// settings_file_parts. EveryDays is 1 to 365 (default 7). Weekday uses 1
// (Monday) through 7 (Sunday) and anchors the day when EveryDays is a multiple
// of 7. ScheduleEffectiveAt records when the effective cadence (every_days,
// active weekday, hour, minute) took effect so writer-only or ignored-weekday
// edits do not discard a deferred summary.
type SystemSummarySchedule struct {
	EveryDays           int   `json:"every_days"`
	Weekday             int   `json:"weekday"`
	Hour                int   `json:"hour"`
	Minute              int   `json:"minute"`
	UseTriageAgent      bool  `json:"use_triage_agent"`
	ScheduleEffectiveAt int64 `json:"schedule_effective_at,omitempty"`
}

func (s SystemSummarySchedule) effectiveWeekday() int {
	if s.normalizedEveryDays()%7 == 0 {
		return s.Weekday
	}
	return 0
}

func (s SystemSummarySchedule) sameEffectiveCadence(other SystemSummarySchedule) bool {
	return s.normalizedEveryDays() == other.normalizedEveryDays() &&
		s.effectiveWeekday() == other.effectiveWeekday() &&
		s.Hour == other.Hour &&
		s.Minute == other.Minute
}

func (s SystemSummarySchedule) normalizedEveryDays() int {
	if s.EveryDays < minSystemSummaryEveryDays || s.EveryDays > maxSystemSummaryEveryDays {
		return defaultSystemSummaryEveryDays
	}
	return s.EveryDays
}

func (s SystemSummarySchedule) missWindow() time.Duration {
	every := s.normalizedEveryDays()
	window := time.Duration(every) * 12 * time.Hour
	if window > 24*time.Hour {
		return 24 * time.Hour
	}
	return window
}

func (s SystemSummarySchedule) Description(zone *time.Location) string {
	tz := "UTC"
	if zone != nil {
		tz = zone.String()
	}
	writer := "written by the triage agent when set up"
	if !s.UseTriageAgent {
		writer = "written directly by MMHotline"
	}
	every := s.normalizedEveryDays()
	weekday := isoWeekdayToTimeWeekday(s.Weekday).String()
	switch {
	case every == 1:
		return fmt.Sprintf("Every day at %02d:%02d (%s), %s", s.Hour, s.Minute, tz, writer)
	case every == 7:
		return fmt.Sprintf("Every %s at %02d:%02d (%s), %s", weekday, s.Hour, s.Minute, tz, writer)
	case every%7 == 0:
		return fmt.Sprintf("Every %d days (%ss) at %02d:%02d (%s), %s", every, weekday, s.Hour, s.Minute, tz, writer)
	default:
		return fmt.Sprintf("Every %d days at %02d:%02d (%s), %s", every, s.Hour, s.Minute, tz, writer)
	}
}

func normalizedSystemSummarySettings(s *SettingsSystemSummary) *SystemSummarySchedule {
	if s == nil {
		return nil
	}
	out := &SystemSummarySchedule{
		EveryDays:      defaultSystemSummaryEveryDays,
		Weekday:        defaultSystemSummaryWeekday,
		Hour:           defaultSystemSummaryHour,
		Minute:         defaultSystemSummaryMinute,
		UseTriageAgent: true,
	}
	if s.EveryDays != nil {
		out.EveryDays = *s.EveryDays
	}
	if s.Weekday != nil {
		out.Weekday = *s.Weekday
	}
	if s.Hour != nil {
		out.Hour = *s.Hour
	}
	if s.Minute != nil {
		out.Minute = *s.Minute
	}
	if s.UseTriageAgent != nil {
		out.UseTriageAgent = *s.UseTriageAgent
	}
	return out
}

func checkSystemSummarySettings(s SettingsSystemSummary, problems *settingsProblems) {
	if s.EveryDays != nil && (*s.EveryDays < minSystemSummaryEveryDays || *s.EveryDays > maxSystemSummaryEveryDays) {
		problems.add("system_summary.every_days", fmt.Sprintf("must be a whole number from %d to %d", minSystemSummaryEveryDays, maxSystemSummaryEveryDays))
	}
	if s.Weekday != nil && (*s.Weekday < 1 || *s.Weekday > 7) {
		problems.add("system_summary.weekday", "must be a whole number from 1 (Monday) to 7 (Sunday)")
	}
	if s.Hour != nil && (*s.Hour < 0 || *s.Hour > 23) {
		problems.add("system_summary.hour", "must be a whole number from 0 to 23")
	}
	if s.Minute != nil && (*s.Minute < 0 || *s.Minute > 59) {
		problems.add("system_summary.minute", "must be a whole number from 0 to 59")
	}
}

// settingsSystemSummaryPart stores the applied system_summary schedule in
// settings_file_parts; ScheduleEffectiveAt keeps the effective cadence start
// time across edits that only change use_triage_agent or an ignored weekday.
var settingsSystemSummaryPart = settingsFilePart{
	name:        systemSummaryPartName,
	value:       systemSummarySettingsValue,
	apply:       func(context.Context, *App, Settings) error { return nil },
	keepsValues: true,
}

func systemSummarySettingsValue(ctx context.Context, a *App, s Settings) (any, error) {
	sched := normalizedSystemSummarySettings(s.SystemSummary)
	if sched == nil {
		return nil, nil
	}
	if a != nil && a.Store != nil {
		var prev SystemSummarySchedule
		var prevEffective time.Time
		var hasPrev bool
		err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
			var e error
			prev, prevEffective, hasPrev, e = readAppliedSystemSummarySchedule(ctx, tx)
			return e
		})
		if err != nil {
			return nil, err
		}
		if hasPrev && sched.sameEffectiveCadence(prev) && !prevEffective.IsZero() {
			sched.ScheduleEffectiveAt = prevEffective.UTC().Unix()
		} else {
			sched.ScheduleEffectiveAt = a.Now().UTC().Unix()
		}
	}
	return sched, nil
}

func readAppliedSystemSummarySchedule(ctx context.Context, tx rowQuerier) (SystemSummarySchedule, time.Time, bool, error) {
	var values string
	var appliedAt int64
	err := tx.QueryRowContext(ctx, `SELECT applied_values, applied_at FROM settings_file_parts WHERE part=?`, systemSummaryPartName).Scan(&values, &appliedAt)
	if errors.Is(err, sql.ErrNoRows) || values == "" || values == "null" {
		return SystemSummarySchedule{}, time.Time{}, false, nil
	}
	if err != nil {
		return SystemSummarySchedule{}, time.Time{}, false, err
	}
	var raw struct {
		EveryDays           *int  `json:"every_days"`
		Weekday             int   `json:"weekday"`
		Hour                int   `json:"hour"`
		Minute              int   `json:"minute"`
		UseTriageAgent      *bool `json:"use_triage_agent"`
		ScheduleEffectiveAt int64 `json:"schedule_effective_at"`
	}
	if err = json.Unmarshal([]byte(values), &raw); err != nil {
		return SystemSummarySchedule{}, time.Time{}, false, err
	}
	schedule := SystemSummarySchedule{
		EveryDays:           defaultSystemSummaryEveryDays,
		Weekday:             raw.Weekday,
		Hour:                raw.Hour,
		Minute:              raw.Minute,
		UseTriageAgent:      true,
		ScheduleEffectiveAt: raw.ScheduleEffectiveAt,
	}
	if raw.EveryDays != nil && *raw.EveryDays >= minSystemSummaryEveryDays && *raw.EveryDays <= maxSystemSummaryEveryDays {
		schedule.EveryDays = *raw.EveryDays
	}
	if raw.UseTriageAgent != nil {
		schedule.UseTriageAgent = *raw.UseTriageAgent
	}
	if schedule.Weekday < 1 || schedule.Weekday > 7 {
		schedule.Weekday = defaultSystemSummaryWeekday
	}
	effectiveAt := deadlineTime(appliedAt)
	if schedule.ScheduleEffectiveAt > 0 {
		effectiveAt = deadlineTime(schedule.ScheduleEffectiveAt)
	}
	return schedule, effectiveAt, true, nil
}

func isoWeekdayToTimeWeekday(isoWeekday int) time.Weekday {
	if isoWeekday == 7 {
		return time.Sunday
	}
	return time.Weekday(isoWeekday)
}

// calendarNoonUTC returns a pure calendar date token at 12:00 UTC so AddDate
// day arithmetic never suffers DST 23h/25h drift or carries a normalized DST
// gap hour forward to subsequent dates.
func calendarNoonUTC(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, time.UTC)
}

// slotAtCalendarDate reconstructs the configured wall-clock hour:minute in zone
// on anchorDateUTC + offsetDays. On a DST spring-forward gap or fall-back fold,
// time.Date resolves one deterministic instant for that calendar date without
// affecting any other date.
func slotAtCalendarDate(anchorDateUTC time.Time, offsetDays, hour, minute int, zone *time.Location) time.Time {
	target := anchorDateUTC.AddDate(0, 0, offsetDays)
	return time.Date(target.Year(), target.Month(), target.Day(), hour, minute, 0, 0, zone)
}

// systemSummarySlotTimes returns the latest scheduled slot <= now and the
// strictly future next slot > now in UTC for schedule in zone.
//
// For every_days == 7, slots pin directly to the configured weekday.
// For other every_days values, a compatible lastSlot (matching weekday when
// every_days is a multiple of 7) preserves cadence across edits to ignored
// fields like use_triage_agent or an unused weekday; otherwise anchoring starts
// from appliedAt (or now if appliedAt is zero).
func systemSummarySlotTimes(now time.Time, zone *time.Location, schedule SystemSummarySchedule, appliedAt, lastSlot time.Time) (latestPast, nextFuture time.Time) {
	if zone == nil {
		zone = time.UTC
	}
	everyDays := schedule.normalizedEveryDays()
	localNow := now.In(zone)
	targetWeekday := isoWeekdayToTimeWeekday(schedule.Weekday)
	slotAt := func(anchorDateUTC time.Time, offsetDays int) time.Time {
		return slotAtCalendarDate(anchorDateUTC, offsetDays, schedule.Hour, schedule.Minute, zone)
	}

	var anchorDateUTC time.Time
	if everyDays == 7 {
		daysSince := (int(localNow.Weekday()) - int(targetWeekday) + 7) % 7
		anchorDateUTC = calendarNoonUTC(localNow).AddDate(0, 0, -daysSince)
	} else if !lastSlot.IsZero() {
		lastLocal := lastSlot.In(zone)
		anchorDateUTC = calendarNoonUTC(lastLocal)
		if everyDays%7 == 0 && lastLocal.Weekday() != targetWeekday {
			// Snap to the nearest targetWeekday (within +/-3 days) so a
			// time-zone shift preserves the established fortnight/multi-week cycle.
			delta := (int(targetWeekday) - int(lastLocal.Weekday()) + 7) % 7
			if delta > 3 {
				delta -= 7
			}
			anchorDateUTC = anchorDateUTC.AddDate(0, 0, delta)
		}
	} else {
		ref := appliedAt
		if ref.IsZero() {
			ref = now
		}
		refLocal := ref.In(zone)
		anchorDateUTC = calendarNoonUTC(refLocal)
		if everyDays%7 == 0 {
			daysUntil := (int(targetWeekday) - int(refLocal.Weekday()) + 7) % 7
			anchorDateUTC = anchorDateUTC.AddDate(0, 0, daysUntil)
			if slotAt(anchorDateUTC, 0).Before(ref) {
				anchorDateUTC = anchorDateUTC.AddDate(0, 0, 7)
			}
		} else if slotAt(anchorDateUTC, 0).Before(ref) {
			anchorDateUTC = anchorDateUTC.AddDate(0, 0, 1)
		}
	}

	diffDays := int(calendarNoonUTC(localNow).Sub(anchorDateUTC) / (24 * time.Hour))
	k := diffDays / everyDays
	for slotAt(anchorDateUTC, k*everyDays).After(now) {
		k--
	}
	for !slotAt(anchorDateUTC, (k+1)*everyDays).After(now) {
		k++
	}
	latestPast = slotAt(anchorDateUTC, k*everyDays).UTC()
	nextFuture = slotAt(anchorDateUTC, (k+1)*everyDays).UTC()
	return latestPast, nextFuture
}

func readLatestScheduledSummarySlot(ctx context.Context, tx *sql.Tx) (time.Time, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT schedule_slot FROM weekly_reports WHERE schedule_slot != '' ORDER BY created_at DESC, id DESC LIMIT 1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || raw == "" {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, nil
	}
	return parsed.UTC(), nil
}

// systemSummarySlotDue checks whether a scheduled system summary slot is due as
// of now and has not yet been generated. Returns (slot, true, nextCheck, schedule, nil)
// when due, or (zero, false, nextFuture, schedule, nil) when waiting for the next slot.
func systemSummarySlotDue(ctx context.Context, tx *sql.Tx, now time.Time) (slot time.Time, due bool, next time.Time, schedule SystemSummarySchedule, err error) {
	var appliedAt time.Time
	var enabled bool
	schedule, appliedAt, enabled, err = readAppliedSystemSummarySchedule(ctx, tx)
	if err != nil || !enabled {
		return time.Time{}, false, time.Time{}, SystemSummarySchedule{}, err
	}
	zone, err := teamTimeZone(ctx, tx)
	if err != nil {
		return time.Time{}, false, time.Time{}, SystemSummarySchedule{}, err
	}
	lastSlot, err := readLatestScheduledSummarySlot(ctx, tx)
	if err != nil {
		return time.Time{}, false, time.Time{}, SystemSummarySchedule{}, err
	}
	latestPast, nextFuture := systemSummarySlotTimes(now, zone, schedule, appliedAt, lastSlot)
	missWindow := schedule.missWindow()
	// Never retroactively send a slot from before the schedule took effect,
	// older than the miss window, or within one miss window of the most recent
	// scheduled summary (for example after a time-zone or same-day hour change).
	if latestPast.Before(appliedAt) || now.Sub(latestPast) > missWindow {
		return time.Time{}, false, nextFuture, schedule, nil
	}
	if !lastSlot.IsZero() && latestPast.Sub(lastSlot) < missWindow {
		return time.Time{}, false, nextFuture, schedule, nil
	}
	slotKey := latestPast.UTC().Format(time.RFC3339)
	var exists int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM weekly_reports WHERE schedule_slot=?`, slotKey).Scan(&exists); err != nil {
		return time.Time{}, false, time.Time{}, SystemSummarySchedule{}, err
	}
	if exists > 0 {
		return time.Time{}, false, nextFuture, schedule, nil
	}
	return latestPast, true, latestPast, schedule, nil
}

func (a *App) triageRunBusy() bool {
	a.triageAgent.mu.Lock()
	defer a.triageAgent.mu.Unlock()
	return a.triageAgent.activeRun != nil || a.triageAgent.backgroundRunStarting || a.triageAgent.triageSessionWaitsForTheRun
}

func (a *App) nextSystemSummaryDeadline(ctx context.Context, tx *sql.Tx, now time.Time) (time.Time, error) {
	slot, due, next, sched, err := systemSummarySlotDue(ctx, tx, now)
	if err != nil {
		return time.Time{}, err
	}
	if !due {
		return next, nil
	}
	slotKey := slot.UTC().Format(time.RFC3339)
	a.systemSummaries.mu.Lock()
	inFlight := a.systemSummaries.inFlight
	deferredSlot := a.systemSummaries.deferredSlot
	deferredSince := a.systemSummaries.deferredSince
	a.systemSummaries.mu.Unlock()
	if inFlight {
		// Generation is already running on its own goroutine; wake at the
		// deferral deadline as a safety bound (completion wakes immediately).
		return now.Add(systemSummaryTriageDeferLimit), nil
	}
	if sched.UseTriageAgent && a.triageRunBusy() && deferredSlot == slotKey && !deferredSince.IsZero() {
		fallbackAt := deferredSince.Add(systemSummaryTriageDeferLimit)
		if now.Before(fallbackAt) {
			// Wait for the active triage run to finish (which wakes via DB
			// change) or for the deferral deadline to trigger fallback.
			return fallbackAt, nil
		}
	}
	return slot, nil
}

// SystemSummaryCheck is one recorded scheduled-job outcome included in system summaries.
type SystemSummaryCheck struct {
	CheckID           string    `json:"check_id"`
	Label             string    `json:"label"`
	Status            string    `json:"status"`
	Summary           string    `json:"summary"`
	ExpectedEveryDays int       `json:"expected_every_days"`
	RecordedAt        time.Time `json:"recorded_at"`
	RecordedBy        string    `json:"recorded_by"`
	Overdue           bool      `json:"overdue"`
}

// SystemSummaryCheckInput is the input to RecordSystemSummaryCheck.
type SystemSummaryCheckInput struct {
	CheckID           string `json:"check_id"`
	Label             string `json:"label"`
	Status            string `json:"status"`
	Summary           string `json:"summary"`
	ExpectedEveryDays *int   `json:"expected_every_days,omitempty"`
}

// SystemSummary is one persisted periodic system summary.
type SystemSummary struct {
	ID             string    `json:"system_summary_id"`
	ScheduleSlot   string    `json:"schedule_slot,omitempty"`
	PeriodStart    time.Time `json:"period_start"`
	PeriodEnd      time.Time `json:"period_end"`
	CreatedAt      time.Time `json:"created_at"`
	TriggeredBy    string    `json:"triggered_by"`
	Title          string    `json:"title"`
	FullText       string    `json:"full_text"`
	ShortText      string    `json:"short_text"`
	FactsText      string    `json:"facts_text,omitempty"`
	WrittenBy      string    `json:"written_by"`
	TriageRunID    string    `json:"triage_run_id,omitempty"`
	FallbackReason string    `json:"fallback_reason,omitempty"`
}

func cleanSingleLineText(raw string, field string, minRunes, maxRunes int) (string, error) {
	text := strings.TrimSpace(raw)
	if !utf8.ValidString(text) {
		return "", fmt.Errorf("%w: %s must be valid UTF-8", ErrInvalid, field)
	}
	if strings.ContainsFunc(text, unicode.IsControl) {
		return "", fmt.Errorf("%w: %s must be on one line with no control characters", ErrInvalid, field)
	}
	n := utf8.RuneCountInString(text)
	if n < minRunes || n > maxRunes {
		return "", fmt.Errorf("%w: %s must contain %d to %d characters", ErrInvalid, field, minRunes, maxRunes)
	}
	return text, nil
}

// RecordSystemSummaryCheck validates and upserts one check's latest outcome.
func (a *App) RecordSystemSummaryCheck(ctx context.Context, p Principal, in SystemSummaryCheckInput) (SystemSummaryCheck, error) {
	var out SystemSummaryCheck
	checkID := strings.TrimSpace(in.CheckID)
	if !systemSummaryCheckIDPattern.MatchString(checkID) {
		return out, fmt.Errorf("%w: check_id must be 1 to 64 lower-case letters, digits, hyphens, or underscores, starting with a letter or digit", ErrInvalid)
	}
	label, err := cleanSingleLineText(in.Label, "label", 1, 80)
	if err != nil {
		return out, err
	}
	status := strings.TrimSpace(in.Status)
	switch status {
	case "ok", "warn", "failed", "skipped":
	default:
		return out, fmt.Errorf("%w: status must be ok, warn, failed, or skipped", ErrInvalid)
	}
	summary, err := cleanSingleLineText(in.Summary, "summary", 1, 300)
	if err != nil {
		return out, err
	}
	expectedDays := defaultSystemSummaryExpectedDays
	if in.ExpectedEveryDays != nil {
		expectedDays = *in.ExpectedEveryDays
	}
	if expectedDays < 0 || expectedDays > 366 {
		return out, fmt.Errorf("%w: expected_every_days must be from 0 to 366", ErrInvalid)
	}
	now := a.Now().UTC()
	err = a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		m, err := RequireMember(ctx, tx, p, true)
		if err != nil {
			return err
		}
		var exists int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM weekly_report_checks WHERE check_id=?`, checkID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			var total int
			if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM weekly_report_checks`).Scan(&total); err != nil {
				return err
			}
			if total >= maxSystemSummaryChecks {
				return fmt.Errorf("%w: at most %d system summary checks can be recorded", ErrRateLimited, maxSystemSummaryChecks)
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO weekly_report_checks(check_id,label,status,summary,expected_every_days,recorded_at,recorded_by) VALUES(?,?,?,?,?,?,?) ON CONFLICT(check_id) DO UPDATE SET label=excluded.label,status=excluded.status,summary=excluded.summary,expected_every_days=excluded.expected_every_days,recorded_at=excluded.recorded_at,recorded_by=excluded.recorded_by`, checkID, label, status, summary, expectedDays, now.Unix(), m.Name); err != nil {
			return err
		}
		out = SystemSummaryCheck{
			CheckID:           checkID,
			Label:             label,
			Status:            status,
			Summary:           summary,
			ExpectedEveryDays: expectedDays,
			RecordedAt:        now,
			RecordedBy:        m.Name,
		}
		return nil
	})
	return out, err
}

// RemoveSystemSummaryCheck removes a recorded check so disabled jobs no longer
// appear as overdue in system summaries.
func (a *App) RemoveSystemSummaryCheck(ctx context.Context, p Principal, checkID string) error {
	checkID = strings.TrimSpace(checkID)
	if !systemSummaryCheckIDPattern.MatchString(checkID) {
		return fmt.Errorf("%w: check_id must be 1 to 64 lower-case letters, digits, hyphens, or underscores", ErrInvalid)
	}
	return a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := RequireMember(ctx, tx, p, true); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM weekly_report_checks WHERE check_id=?`, checkID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: no system summary check has ID %s", ErrNotFound, checkID)
		}
		return nil
	})
}

func readSystemSummaryChecks(ctx context.Context, tx *sql.Tx, now time.Time) ([]SystemSummaryCheck, error) {
	rows, err := tx.QueryContext(ctx, `SELECT check_id,label,status,summary,expected_every_days,recorded_at,recorded_by FROM weekly_report_checks ORDER BY check_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SystemSummaryCheck
	for rows.Next() {
		var c SystemSummaryCheck
		var recordedAt int64
		if err = rows.Scan(&c.CheckID, &c.Label, &c.Status, &c.Summary, &c.ExpectedEveryDays, &recordedAt, &c.RecordedBy); err != nil {
			return nil, err
		}
		c.RecordedAt = deadlineTime(recordedAt)
		if c.ExpectedEveryDays > 0 && now.Sub(c.RecordedAt) > time.Duration(c.ExpectedEveryDays)*24*time.Hour {
			c.Overdue = true
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type systemSummaryExternalData struct {
	HasFleetView         bool
	FleetView            fleetView
	FleetViewError       string
	OpenSoftwareFindings []string
}

// gatherSystemSummaryExternalData performs bounded external reads (fleet view
// socket and open_software_findings.md) outside any database transaction.
func (a *App) gatherSystemSummaryExternalData(ctx context.Context) systemSummaryExternalData {
	var data systemSummaryExternalData
	if a.FleetViewSocket != "" {
		data.HasFleetView = true
		view, err := readFleetView(ctx, a.FleetViewSocket)
		if err != nil {
			data.FleetViewError = "Could not read fleet health (" + truncateRunes(err.Error(), 240) + ")."
		} else {
			data.FleetView = view
		}
	}
	if a.Store != nil && a.Store.Dir != "" {
		path := filepath.Join(a.Store.Dir, "systems_repository", "triage_agent_notes", "open_software_findings.md")
		data.OpenSoftwareFindings = readOpenSoftwareFindings(path)
	}
	return data
}

var (
	numberedListPrefixPattern = regexp.MustCompile(`^\d+[.)]\s+`)
	markdownTableSepPattern   = regexp.MustCompile(`^\|?(\s*:?-{2,}:?\s*\|)+\s*:?-{2,}:?\s*\|?$`)
	markdownLinkPattern       = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
)

// cleanMarkdownInline converts common inline markdown into plain readable text,
// preserving real http(s) URLs and dropping relative repository links.
func cleanMarkdownInline(text string) string {
	text = markdownLinkPattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := markdownLinkPattern.FindStringSubmatch(match)
		if len(parts) != 3 {
			return match
		}
		label, target := strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])
		if strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "http://") {
			if label == "" {
				return target
			}
			return label + " (" + target + ")"
		}
		return label
	})
	text = strings.ReplaceAll(text, "**", "")
	text = strings.ReplaceAll(text, "__", "")
	text = strings.ReplaceAll(text, "`", "")
	// Drop dangling bullet separators left over after removing relative links.
	text = strings.TrimSpace(text)
	text = strings.TrimRight(text, " ·")
	return strings.TrimSpace(text)
}

func readOpenSoftwareFindings(path string) []string {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, openSoftwareFindingsMaxBytes))
	if err != nil {
		return nil
	}
	return parseOpenSoftwareFindingsText(string(raw))
}

func readOptionalSystemsRepoText(storeDir, relativePath string, maxBytes int64) string {
	if storeDir == "" {
		return ""
	}
	path := filepath.Join(storeDir, "systems_repository", relativePath)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes))
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(raw))
	if !utf8.ValidString(text) {
		return ""
	}
	return text
}

type systemSummaryIncidentHighlight struct {
	ID       string
	Title    string
	Status   string
	Duration time.Duration
}

type systemSummaryPendingApproval struct {
	ID       string
	Playbook string
}

type systemSummaryDBData struct {
	TeamName                 string
	TimeZone                 *time.Location
	PeriodDays               int
	PeriodStart, PeriodEnd   time.Time
	Checks                   []SystemSummaryCheck
	SOSCount                 int
	SOSHighlights            []systemSummaryIncidentHighlight
	OpenSOSCount             int
	OpenSOSItems             []systemSummaryIncidentHighlight
	WarningCount             int
	TriageSessionsCount      int
	TriageUsage              TriageAgentUsage
	PlaybooksRan             int
	PlaybooksFailed          int
	TriageReportHighlights   []string
	PendingApprovalsCount    int
	PendingApprovals         []systemSummaryPendingApproval
	AlertSourceIssuesCount   int
	AlertSourceIssueLatest   string
	SoftwareReviewsFinished  int
	SoftwareReviewsFailed    int
	CredentialIssues         []string
	OpenProposalsCount       int
	OpenProposals            []AgentProposal
	CoveredSoftwareIDs       map[string]bool
	CoveredFleetCheckIDs     map[string]bool
	PeriodAutoUpdates        []CodingAgentAutoUpdate
	LatestAppliedAutoUpdates map[string]*CodingAgentAutoUpdate
}

func systemSummaryPeriodStart(periodEnd time.Time, zone *time.Location, periodDays int) time.Time {
	if zone == nil {
		zone = time.UTC
	}
	if periodDays < minSystemSummaryEveryDays {
		periodDays = defaultSystemSummaryEveryDays
	}
	return periodEnd.In(zone).AddDate(0, 0, -periodDays).UTC()
}

func readSystemSummaryDBData(ctx context.Context, tx *sql.Tx, periodEnd time.Time, periodDays int) (systemSummaryDBData, error) {
	if periodDays < minSystemSummaryEveryDays {
		periodDays = defaultSystemSummaryEveryDays
	}
	data := systemSummaryDBData{
		PeriodDays: periodDays,
		PeriodEnd:  periodEnd.UTC(),
	}
	if err := tx.QueryRowContext(ctx, `SELECT name FROM team_info`).Scan(&data.TeamName); err != nil {
		return data, err
	}
	zone, err := teamTimeZone(ctx, tx)
	if err != nil {
		return data, err
	}
	if zone == nil {
		zone = time.UTC
	}
	data.TimeZone = zone
	data.PeriodStart = systemSummaryPeriodStart(periodEnd, zone, periodDays)
	if data.Checks, err = readSystemSummaryChecks(ctx, tx, periodEnd); err != nil {
		return data, err
	}
	sinceUnix := data.PeriodStart.UTC().Unix()
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM incidents WHERE created_at>=? AND source_id!=?`, sinceUnix, testAlertSourceID).Scan(&data.SOSCount); err != nil {
		return data, err
	}
	if data.SOSCount > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT i.id, a.title, i.status, i.created_at, i.resolved_at FROM incidents i JOIN alerts a ON a.id=i.opening_alert_id WHERE i.created_at>=? AND i.source_id!=? ORDER BY i.created_at DESC LIMIT 5`, sinceUnix, testAlertSourceID)
		if err != nil {
			return data, err
		}
		for rows.Next() {
			var id, title, status string
			var createdAt, resolvedAt int64
			if err = rows.Scan(&id, &title, &status, &createdAt, &resolvedAt); err != nil {
				rows.Close()
				return data, err
			}
			var dur time.Duration
			if resolvedAt > createdAt {
				dur = time.Duration(resolvedAt-createdAt) * time.Second
			}
			data.SOSHighlights = append(data.SOSHighlights, systemSummaryIncidentHighlight{
				ID:       id,
				Title:    humanizeAlertTitle(title),
				Status:   status,
				Duration: dur,
			})
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return data, err
		}
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM incidents WHERE status!='resolved' AND source_id!=?`, testAlertSourceID).Scan(&data.OpenSOSCount); err != nil {
		return data, err
	}
	if data.OpenSOSCount > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT i.id, a.title, i.status FROM incidents i JOIN alerts a ON a.id=i.opening_alert_id WHERE i.status!='resolved' AND i.source_id!=? ORDER BY i.created_at ASC LIMIT 5`, testAlertSourceID)
		if err != nil {
			return data, err
		}
		for rows.Next() {
			var id, title, status string
			if err = rows.Scan(&id, &title, &status); err != nil {
				rows.Close()
				return data, err
			}
			data.OpenSOSItems = append(data.OpenSOSItems, systemSummaryIncidentHighlight{
				ID:     id,
				Title:  humanizeAlertTitle(title),
				Status: status,
			})
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return data, err
		}
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM alerts WHERE severity='warn' AND source_id!='system' AND source_id!=? AND received_at>=?`, testAlertSourceID, sinceUnix).Scan(&data.WarningCount); err != nil {
		return data, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM triage_sessions WHERE started_at>=?`, sinceUnix).Scan(&data.TriageSessionsCount); err != nil {
		return data, err
	}
	if data.TriageUsage, err = readTriageAgentUsage(ctx, tx, data.PeriodStart, periodEnd); err != nil {
		return data, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT coalesce(sum(outcome IN ('ran_and_succeeded','ran_and_failed')),0), coalesce(sum(outcome='ran_and_failed'),0) FROM triage_agent_requests WHERE kind='playbook_run' AND requested_at>=?`, sinceUnix).Scan(&data.PlaybooksRan, &data.PlaybooksFailed); err != nil {
		return data, err
	}
	reportRows, err := tx.QueryContext(ctx, `SELECT report_text FROM triage_agent_requests WHERE kind='report' AND requested_at>=? AND report_text!='' ORDER BY requested_at DESC LIMIT 5`, sinceUnix)
	if err != nil {
		return data, err
	}
	for reportRows.Next() {
		var text string
		if err = reportRows.Scan(&text); err != nil {
			reportRows.Close()
			return data, err
		}
		line := firstSummaryLine(text, 600)
		if line != "" {
			data.TriageReportHighlights = append(data.TriageReportHighlights, line)
		}
	}
	if err = errors.Join(reportRows.Err(), reportRows.Close()); err != nil {
		return data, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM triage_agent_playbook_runs_waiting_for_a_person WHERE state='open'`).Scan(&data.PendingApprovalsCount); err != nil {
		return data, err
	}
	if data.PendingApprovalsCount > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT id, playbook FROM triage_agent_playbook_runs_waiting_for_a_person WHERE state='open' ORDER BY judged_at ASC, id ASC LIMIT 5`)
		if err != nil {
			return data, err
		}
		for rows.Next() {
			var p systemSummaryPendingApproval
			if err = rows.Scan(&p.ID, &p.Playbook); err != nil {
				rows.Close()
				return data, err
			}
			data.PendingApprovals = append(data.PendingApprovals, p)
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return data, err
		}
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM alerts WHERE source_id='system' AND actor='system' AND severity IN ('warn','sos') AND received_at>=?`, sinceUnix).Scan(&data.AlertSourceIssuesCount); err != nil {
		return data, err
	}
	if data.AlertSourceIssuesCount > 0 {
		_ = tx.QueryRowContext(ctx, `SELECT title FROM alerts WHERE source_id='system' AND actor='system' AND severity IN ('warn','sos') AND received_at>=? ORDER BY received_at DESC LIMIT 1`, sinceUnix).Scan(&data.AlertSourceIssueLatest)
	}
	if err = tx.QueryRowContext(ctx, `SELECT coalesce(sum(state='finished'),0), coalesce(sum(state='failed'),0) FROM triage_agent_runs WHERE purpose='software_review' AND started_at>=?`, sinceUnix).Scan(&data.SoftwareReviewsFinished, &data.SoftwareReviewsFailed); err != nil {
		return data, err
	}
	if data.CredentialIssues, err = readCodingAgentCredentialIssues(ctx, tx, periodEnd); err != nil {
		return data, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM agent_proposals WHERE status IN ('open','approved','applying')`).Scan(&data.OpenProposalsCount); err != nil {
		return data, err
	}
	if data.OpenProposals, err = readAgentProposals(ctx, tx, `status IN ('open','approved','applying') ORDER BY created_at DESC, id DESC LIMIT 10`); err != nil {
		return data, err
	}
	data.CoveredSoftwareIDs = map[string]bool{}
	data.CoveredFleetCheckIDs = map[string]bool{}
	// Every shown open/approved/applying proposal covers its finding.
	for _, prop := range data.OpenProposals {
		if prop.FindingID == "" {
			continue
		}
		if strings.HasPrefix(prop.FindingID, "fleet_check:") {
			data.CoveredFleetCheckIDs[prop.FindingID] = true
		} else {
			data.CoveredSoftwareIDs[prop.FindingID] = true
		}
	}
	// Dismissed proposals suppress their exact finding ID (both software and
	// specific fleet-check occurrences). Applied proposals suppress software
	// findings (which may still be in notes) but NEVER suppress a still-active
	// live fleet_check (e.g., a reboot playbook that skipped a single-server
	// pool outside its maintenance window).
	coveredRows, err := tx.QueryContext(ctx, `SELECT finding_id, status FROM agent_proposals WHERE finding_id != '' AND status IN ('dismissed','applied')`)
	if err != nil {
		return data, err
	}
	for coveredRows.Next() {
		var fid, status string
		if err = coveredRows.Scan(&fid, &status); err != nil {
			coveredRows.Close()
			return data, err
		}
		if strings.HasPrefix(fid, "fleet_check:") {
			if status == proposalStatusDismissed {
				data.CoveredFleetCheckIDs[fid] = true
			}
		} else {
			data.CoveredSoftwareIDs[fid] = true
		}
	}
	if err = errors.Join(coveredRows.Err(), coveredRows.Close()); err != nil {
		return data, err
	}
	if data.PeriodAutoUpdates, err = periodCodingAgentAutoUpdates(ctx, tx, data.PeriodStart, data.PeriodEnd); err != nil {
		return data, err
	}
	if data.LatestAppliedAutoUpdates, err = latestAppliedCodingAgentAutoUpdates(ctx, tx); err != nil {
		return data, err
	}
	return data, nil
}

func readCodingAgentCredentialIssues(ctx context.Context, tx *sql.Tx, now time.Time) ([]string, error) {
	var issues []string
	for _, spec := range []struct {
		label string
		table string
	}{
		{"Triage agent", "triage_agent_setup"},
		{"Review agent", "review_agent_setup"},
	} {
		var codingAgent, credentialType, expiresOn string
		var setUpAt int64
		var signInFailing int
		err := tx.QueryRowContext(ctx, `SELECT coding_agent,credential_type,credential_expires_on,set_up_at,sign_in_failing_alert_sent FROM `+spec.table+` WHERE id=1`).Scan(&codingAgent, &credentialType, &expiresOn, &setUpAt, &signInFailing)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if signInFailing != 0 {
			issues = append(issues, spec.label+" sign-in check is failing.")
		}
		var expiresAt time.Time
		if credentialType == "subscription_token" && setUpAt > 0 {
			expiresAt = time.Unix(setUpAt, 0).UTC().Add(subscriptionTokenLifetime)
		} else if credentialType == "access_token" && expiresOn != "" {
			if parsed, parseErr := time.Parse("2006-01-02", expiresOn); parseErr == nil {
				expiresAt = parsed.UTC()
			}
		}
		if !expiresAt.IsZero() && expiresAt.Sub(now) <= 30*24*time.Hour {
			days := int(expiresAt.Sub(now).Hours() / 24)
			if days <= 0 {
				issues = append(issues, fmt.Sprintf("%s credential (%s) has expired.", spec.label, codingAgent))
			} else {
				issues = append(issues, fmt.Sprintf("%s credential (%s) expires in %s.", spec.label, codingAgent, countedNoun(days, "day", "days")))
			}
		}
	}
	return issues, nil
}

func firstSummaryLine(text string, maxRunes int) string {
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		line = strings.TrimLeft(line, "#-* ")
		line = cleanMarkdownInline(strings.TrimSpace(line))
		if line != "" {
			return truncateRunes(line, maxRunes)
		}
	}
	return ""
}

func formatShortDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", max(1, int(d.Seconds())))
	}
	mins := int(d.Minutes())
	if mins < 60 {
		secs := int(d.Seconds()) % 60
		if secs == 0 {
			return fmt.Sprintf("%dm", mins)
		}
		return fmt.Sprintf("%dm %ds", mins, secs)
	}
	hours := mins / 60
	remMins := mins % 60
	if remMins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh %dm", hours, remMins)
}

func formatSystemSummaryCheckTime(recordedAt time.Time, zone *time.Location) string {
	if recordedAt.IsZero() {
		return "not recorded"
	}
	if zone == nil {
		zone = time.UTC
	}
	return recordedAt.In(zone).Format("Mon 15:04 MST")
}

func systemSummaryPageLink(webURL, path string) string {
	base := strings.TrimRight(strings.TrimSpace(webURL), "/")
	if base == "" {
		return ""
	}
	return base + path
}

func systemSummaryPeriodLabel(periodDays int) string {
	if periodDays <= 1 {
		return "Last 1 day"
	}
	return fmt.Sprintf("Last %d days", periodDays)
}

type waitingItem struct {
	Summary  string
	NextStep string
}

func renderSystemSummaryFacts(db systemSummaryDBData, ext systemSummaryExternalData, webURL string) (title, factsText string) {
	startLocal := db.PeriodStart.In(db.TimeZone)
	endLocal := db.PeriodEnd.In(db.TimeZone)
	periodDates := startLocal.Format("Jan 2") + " to " + endLocal.Format("Jan 2")
	title = fmt.Sprintf("System summary: %s (%s)", db.TeamName, periodDates)
	periodHeading := systemSummaryPeriodLabel(db.PeriodDays)

	// Classify fleet health.
	var healthyCount, attentionCount int
	var attentionServers []string
	var fleetLine string
	if ext.HasFleetView {
		if ext.FleetViewError != "" {
			fleetLine = ext.FleetViewError
		} else {
			for _, node := range ext.FleetView.Nodes {
				if node.ExitCode == 0 && node.State != "silent" {
					healthyCount++
					continue
				}
				attentionCount++
				if node.State == "silent" {
					attentionServers = append(attentionServers, node.Name+" (silent)")
					continue
				}
				if node.Report != nil && len(node.Report.Summary.Attention) > 0 {
					var uncoveredLabels []string
					for _, att := range node.Report.Summary.Attention {
						if att.Check != "" && db.CoveredFleetCheckIDs[canonicalFleetCheckID(node.Name, att.Check, att.Since)] {
							continue
						}
						label := att.WhatIsChecked
						if label == "" {
							label = att.Check
						}
						if label != "" {
							uncoveredLabels = append(uncoveredLabels, label)
						}
					}
					if len(uncoveredLabels) == 0 {
						// Every attention check on this server is already covered
						// by a 1-click proposal or dismissed by an administrator.
						continue
					}
					attentionServers = append(attentionServers, node.Name+" ("+uncoveredLabels[0]+")")
				} else {
					attentionServers = append(attentionServers, node.Name)
				}
			}
			total := healthyCount + attentionCount
			switch {
			case total == 0:
				fleetLine = "No servers reported in the fleet view."
			case attentionCount == 0:
				fleetLine = fmt.Sprintf("All %s healthy.", countedNoun(total, "server", "servers"))
			default:
				fleetLine = fmt.Sprintf("%d of %s need attention.", attentionCount, countedNoun(total, "server", "servers"))
			}
		}
	}

	// Collect items waiting on a person, each paired with a concrete next step.
	var waiting []waitingItem
	for _, inc := range db.OpenSOSItems {
		step := "Open the incident in MMHotline to review or resolve it."
		if link := systemSummaryPageLink(webURL, "/incidents/"+inc.ID); link != "" {
			step = "Open " + link
		}
		waiting = append(waiting, waitingItem{
			Summary:  fmt.Sprintf("Open SOS incident: %s (%s)", inc.Title, inc.Status),
			NextStep: step,
		})
	}
	if db.OpenSOSCount > len(db.OpenSOSItems) {
		step := "Review all open incidents in MMHotline."
		if link := systemSummaryPageLink(webURL, "/dashboard"); link != "" {
			step = "Open " + link
		}
		waiting = append(waiting, waitingItem{
			Summary:  fmt.Sprintf("%d additional open SOS incidents", db.OpenSOSCount-len(db.OpenSOSItems)),
			NextStep: step,
		})
	}
	for _, ap := range db.PendingApprovals {
		step := "Review and approve or decline in MMHotline under Approvals."
		if link := systemSummaryPageLink(webURL, "/approvals/"+ap.ID); link != "" {
			step = "Review at " + link
		}
		waiting = append(waiting, waitingItem{
			Summary:  fmt.Sprintf("Playbook waiting for approval: %s", ap.Playbook),
			NextStep: step,
		})
	}
	if db.PendingApprovalsCount > len(db.PendingApprovals) {
		step := "Review remaining approvals in MMHotline."
		if link := systemSummaryPageLink(webURL, "/approvals"); link != "" {
			step = "Open " + link
		}
		waiting = append(waiting, waitingItem{
			Summary:  fmt.Sprintf("%d additional playbooks waiting for approval", db.PendingApprovalsCount-len(db.PendingApprovals)),
			NextStep: step,
		})
	}
	for _, srv := range attentionServers {
		step := "Check fleet health in MMHotline on the Dashboard."
		if link := systemSummaryPageLink(webURL, "/dashboard"); link != "" {
			step = "Check fleet health at " + link
		}
		waiting = append(waiting, waitingItem{
			Summary:  "Server needs attention: " + srv,
			NextStep: step,
		})
	}
	for _, check := range db.Checks {
		if check.Overdue {
			days := int(db.PeriodEnd.Sub(check.RecordedAt).Hours() / 24)
			waiting = append(waiting, waitingItem{
				Summary:  fmt.Sprintf("%s is overdue (last recorded %s ago)", check.Label, countedNoun(days, "day", "days")),
				NextStep: fmt.Sprintf("Ask your laptop coding agent to check why %s has not run on util01.", check.Label),
			})
		} else if check.Status == "failed" || check.Status == "warn" {
			waiting = append(waiting, waitingItem{
				Summary:  fmt.Sprintf("%s reported %s: %s", check.Label, check.Status, check.Summary),
				NextStep: fmt.Sprintf("Ask your laptop coding agent to inspect %s on util01.", check.Label),
			})
		}
	}
	for _, finding := range ext.OpenSoftwareFindings {
		if db.CoveredSoftwareIDs[canonicalSoftwareFindingID(finding)] {
			continue
		}
		if isFindingSupersededByAnyAutoUpdate(finding, db.LatestAppliedAutoUpdates) {
			continue
		}
		waiting = append(waiting, waitingItem{
			Summary:  "Software finding: " + finding,
			NextStep: "Ask your laptop coding agent to review triage_agent_notes/open_software_findings.md in your systems repository (update, keep, or clear this finding).",
		})
	}
	for _, issue := range db.CredentialIssues {
		step := "Ask your laptop coding agent to update the coding agent credential in mmhotline_settings.yml."
		if link := systemSummaryPageLink(webURL, "/triage-agent"); link != "" {
			step = "Check " + link + " and ask your laptop coding agent to update the credential."
		}
		waiting = append(waiting, waitingItem{
			Summary:  issue,
			NextStep: step,
		})
	}

	// Triage runs & cost summary (count operational runs only, not sign-in
	// checks, setup tests, or previous summary writer runs).
	totalRuns := 0
	for _, r := range db.TriageUsage.Runs {
		switch r.Purpose {
		case "triage_session", "software_review", "commit_review", "playbook_review":
			totalRuns += r.Runs
		}
	}
	var totalCost float64
	hasCost := false
	var totalTokens int64
	for _, agent := range db.TriageUsage.CodingAgents {
		totalTokens += agent.InputTokens + agent.OutputTokens
		if agent.CostInUSDollars != nil {
			totalCost += *agent.CostInUSDollars
			hasCost = true
		}
	}
	triageLine := "0 runs"
	if totalRuns > 0 || db.TriageSessionsCount > 0 {
		parts := []string{}
		if db.TriageSessionsCount > 0 {
			parts = append(parts, countedNoun(db.TriageSessionsCount, "session", "sessions"))
		}
		parts = append(parts, countedNoun(totalRuns, "run", "runs"))
		if db.PlaybooksRan > 0 {
			pb := countedNoun(db.PlaybooksRan, "playbook run", "playbook runs")
			if db.PlaybooksFailed > 0 {
				pb += fmt.Sprintf(" (%d failed)", db.PlaybooksFailed)
			}
			parts = append(parts, pb)
		}
		if hasCost {
			parts = append(parts, fmt.Sprintf("$%.2f", totalCost))
		} else if totalTokens > 0 {
			parts = append(parts, fmt.Sprintf("%s tokens", wholeNumberText(totalTokens)))
		}
		triageLine = strings.Join(parts, ", ")
	}

	openProposalsCount := max(db.OpenProposalsCount, len(db.OpenProposals))
	totalActionable := openProposalsCount + len(waiting)
	quietPeriod := db.SOSCount == 0 && db.WarningCount == 0 && totalRuns == 0 && totalActionable == 0 && ext.FleetViewError == ""

	// Headline.
	var headline string
	switch {
	case quietPeriod && fleetLine != "":
		headline = "All quiet. " + fleetLine
	case quietPeriod:
		headline = "All quiet."
	case openProposalsCount > 0 && len(waiting) == 0 && fleetLine != "":
		headline = fmt.Sprintf("%s %s ready for 1-click approval.", fleetLine, countedNoun(openProposalsCount, "recommendation", "recommendations"))
	case openProposalsCount > 0 && len(waiting) == 0:
		headline = fmt.Sprintf("%s ready for 1-click approval.", countedNoun(openProposalsCount, "recommendation", "recommendations"))
	case totalActionable > 0 && fleetLine != "":
		headline = fmt.Sprintf("%s %s waiting on you.", fleetLine, countedNoun(totalActionable, "item", "items"))
	case totalActionable > 0:
		headline = fmt.Sprintf("%s waiting on you.", countedNoun(totalActionable, "item", "items"))
	case fleetLine != "":
		headline = fleetLine
	default:
		headline = fmt.Sprintf("Summary for the %s.", strings.ToLower(periodHeading))
	}

	// Build full deterministic facts text (no arbitrary mid-sentence cuts).
	var full []string
	full = append(full, headline)
	if ext.HasFleetView && ext.FleetViewError == "" && ext.FleetView.SetAsideFindingCount > 0 {
		full = append(full, fmt.Sprintf("Set aside after investigation: %s on %s.",
			countedNoun(ext.FleetView.SetAsideFindingCount, "finding", "findings"),
			countedNoun(ext.FleetView.NodesWithSetAsideFindings, "server", "servers")))
	}

	if len(db.Checks) > 0 {
		full = append(full, "", "Scheduled checks:")
		for _, c := range db.Checks {
			when := formatSystemSummaryCheckTime(c.RecordedAt, db.TimeZone)
			if c.Overdue {
				full = append(full, fmt.Sprintf("- %s: OVERDUE (last recorded %s: %s)", c.Label, when, c.Summary))
			} else {
				full = append(full, fmt.Sprintf("- %s: %s (%s) - %s", c.Label, c.Status, when, c.Summary))
			}
		}
	}

	full = append(full, "", periodHeading+":")
	warnDetail := countedNoun(db.WarningCount, "warning", "warnings")
	handledQuietly := db.TriageUsage.HeldWarnings.TakenOver + db.TriageUsage.HeldWarnings.Resolved
	if handledQuietly > 0 {
		warnDetail += fmt.Sprintf(" (%d handled quietly by triage agent)", handledQuietly)
	}
	full = append(full, fmt.Sprintf("- Alerts: %s, %s", countedNoun(db.SOSCount, "SOS incident", "SOS incidents"), warnDetail))
	for _, inc := range db.SOSHighlights {
		dur := ""
		if inc.Duration > 0 {
			dur = ", " + formatShortDuration(inc.Duration)
		}
		line := fmt.Sprintf("  * %s (%s%s)", inc.Title, inc.Status, dur)
		if link := systemSummaryPageLink(webURL, "/incidents/"+inc.ID); link != "" {
			line += " " + link
		}
		full = append(full, line)
	}
	full = append(full, "- Triage agent: "+triageLine)
	if db.TriageUsage.TimesTheRunLimitWasReached > 0 {
		full = append(full, fmt.Sprintf("  * Run limit reached %s", countedNoun(db.TriageUsage.TimesTheRunLimitWasReached, "time", "times")))
	}
	for _, summary := range db.TriageReportHighlights {
		full = append(full, "  * "+summary)
	}
	if db.SoftwareReviewsFinished > 0 || db.SoftwareReviewsFailed > 0 {
		full = append(full, fmt.Sprintf("- Software reviews: %d finished, %d failed", db.SoftwareReviewsFinished, db.SoftwareReviewsFailed))
	}
	for _, upd := range db.PeriodAutoUpdates {
		title := autoUpdateProgramTitle(upd.Program)
		switch upd.Status {
		case autoUpdateStatusApplied:
			full = append(full, fmt.Sprintf("- Auto-updated %s from %s to %s; smoke check passed", title, upd.FromVersion, upd.ToVersion))
		case autoUpdateStatusRolledBack:
			full = append(full, fmt.Sprintf("- Rolled back automatic %s update from %s to %s (%s)", title, upd.ToVersion, upd.FromVersion, truncateRunes(upd.ErrorMessage, 200)))
		}
	}
	if db.AlertSourceIssuesCount > 0 {
		line := fmt.Sprintf("- Alert source notices: %d", db.AlertSourceIssuesCount)
		if db.AlertSourceIssueLatest != "" {
			line += " (latest: " + truncateRunes(db.AlertSourceIssueLatest, 240) + ")"
		}
		full = append(full, line)
	}

	if len(db.OpenProposals) > 0 {
		full = append(full, "", "Recommendations ready for 1-click approval:")
		for _, prop := range db.OpenProposals {
			full = append(full, fmt.Sprintf("- %s (%s)", prop.Title, prop.RecommendationLabel()))
			if line := firstSummaryLine(prop.Summary, 400); line != "" {
				full = append(full, "  "+line)
			}
			if link := systemSummaryPageLink(webURL, prop.URL()); link != "" {
				full = append(full, "  Approve or dismiss: "+link)
			}
		}
		if openProposalsCount > len(db.OpenProposals) {
			extra := openProposalsCount - len(db.OpenProposals)
			line := fmt.Sprintf("- %s more ready for 1-click approval", countedNoun(extra, "recommendation", "recommendations"))
			if link := systemSummaryPageLink(webURL, "/approvals"); link != "" {
				line += ": " + link
			}
			full = append(full, line)
		}
	}

	if len(waiting) > 0 {
		full = append(full, "", "Waiting on you:")
		for _, item := range waiting {
			full = append(full, "- "+item.Summary)
			if item.NextStep != "" {
				full = append(full, "  Next step: "+item.NextStep)
			}
		}
	} else if len(db.OpenProposals) == 0 {
		full = append(full, "", "Nothing needs your attention.")
	}

	factsText = strings.Join(full, "\n")
	return title, factsText
}

const defaultSystemSummaryTaskInstructions = `Write a calm, plain-English periodic system summary for the system owner based strictly on the verified facts below.

Goals:
- Start with 1 to 2 short sentences confirming whether the servers are healthy and whether scheduled checks (such as the database restore drill, weekly maintenance, and uploads backup) succeeded.
- Lead any action items with "Recommendations ready for 1-click approval", giving each item a crisp 1-line explanation, a clear recommendation (Approve, Optional, or Dismiss), and its exact MMHotline approval URL.
- For any remaining item under "Waiting on you" that does not have a 1-click approval link, keep it to one tiny, plain-English sentence stating what it is, whether it can wait, and the exact URL or one short sentence for the owner's laptop coding agent.
- Briefly summarize notable period activity (incidents, warnings, or what the triage agent handled quietly). Skip raw token counts, internal plumbing notes (like sign-in limits on version checks), PR numbers, release-note dumps, and security jargon like GHSA IDs unless they change a decision.
- If nothing needs the owner's attention, end with one reassuring line saying nothing needs action.
- Keep it concise and easy to scan on a phone or in email.`

func buildSystemSummaryPrompt(title, factsText, teamTask, talkingRules string) string {
	instructions := strings.TrimSpace(teamTask)
	if instructions == "" {
		instructions = defaultSystemSummaryTaskInstructions
	}
	var b strings.Builder
	b.WriteString("You are writing MMHotline's periodic system summary message for the team.\n")
	b.WriteString("Hard rules:\n")
	b.WriteString("- Use ONLY the verified system facts below. Never invent checks, server states, durations, incidents, or URLs.\n")
	b.WriteString("- Do not run commands, read files, or browse the web. Reply directly with the final plain-text message body only.\n")
	b.WriteString("- Do not repeat the title line (MMHotline sets the subject/title separately: \"" + title + "\").\n")
	b.WriteString("- Write plain text only: no markdown headings with #, no **bold** markers, no code fences, and no em dashes.\n")
	b.WriteString("- Keep every item listed under \"Waiting on you\" and preserve its exact MMHotline URL or next step so the owner knows what to do without hunting.\n\n")
	b.WriteString("Team instructions:\n")
	b.WriteString(instructions)
	if strings.TrimSpace(talkingRules) != "" {
		b.WriteString("\n\nTeam writing rules (from talking_with_the_team.md):\n")
		b.WriteString(strings.TrimSpace(talkingRules))
	}
	b.WriteString("\n\nVerified system facts for " + title + ":\n")
	b.WriteString("----- start of verified facts -----\n")
	b.WriteString(factsText)
	b.WriteString("\n----- end of verified facts -----\n")
	return b.String()
}

func cleanSystemSummaryAgentAnswer(answer, title string) string {
	text := strings.TrimSpace(answer)
	// Strip accidental outer markdown code fence.
	if strings.HasPrefix(text, "```") {
		if nl := strings.IndexByte(text, '\n'); nl >= 0 {
			inner := text[nl+1:]
			if end := strings.LastIndex(inner, "```"); end >= 0 {
				text = strings.TrimSpace(inner[:end])
			}
		}
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	// Strip duplicate leading title line if the model echoed it.
	if title != "" {
		lines := strings.SplitN(text, "\n", 2)
		first := strings.TrimSpace(strings.TrimLeft(lines[0], "# "))
		if strings.EqualFold(first, strings.TrimSpace(title)) && len(lines) == 2 {
			text = strings.TrimSpace(lines[1])
		}
	}
	return strings.TrimSpace(text)
}

type systemSummaryWriteOutcome struct {
	text           string
	writtenBy      string
	triageRunID    string
	fallbackReason string
	preempted      bool
}

// writeSystemSummaryWithTriageAgent asks the configured triage agent to turn the
// verified facts snapshot into a calm, plain-English summary. When the agent is
// unavailable or fails, it returns a deterministic fallback outcome.
func (a *App) writeSystemSummaryWithTriageAgent(ctx context.Context, startedBy, title, factsText string) systemSummaryWriteOutcome {
	fallback := func(reason string) systemSummaryWriteOutcome {
		notice := "Note: MMHotline wrote this summary directly because the triage agent was unavailable (" + reason + ")."
		return systemSummaryWriteOutcome{
			text:           notice + "\n\n" + factsText,
			writtenBy:      "mmhotline",
			fallbackReason: reason,
		}
	}
	if ctx.Err() != nil {
		return fallback("MMHotline stopped before the summary ran")
	}
	a.triageAgent.mu.Lock()
	sandboxReady := a.triageAgent.runSocketPath != "" && a.triageAgent.proxySocketPath != ""
	a.triageAgent.mu.Unlock()
	if !sandboxReady {
		return systemSummaryWriteOutcome{
			text:      factsText,
			writtenBy: "mmhotline",
		}
	}
	request, err := a.savedAgentRequest(ctx, triageAgentRole, "", "")
	if errors.Is(err, ErrInvalid) {
		// Triage agent is not configured: send clean facts without a scary error note.
		return systemSummaryWriteOutcome{
			text:      factsText,
			writtenBy: "mmhotline",
		}
	}
	if err != nil {
		return fallback("could not read the triage agent setup")
	}
	if startedBy == "MMHotline" {
		var limitHolds bool
		err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
			var e error
			limitHolds, e = runLimitHolds(ctx, tx)
			return e
		})
		if err != nil {
			return fallback("could not check the triage agent run limit")
		}
		if limitHolds {
			return fallback("the triage agent reached its 24-hour run limit")
		}
	}
	var storeDir string
	if a.Store != nil {
		storeDir = a.Store.Dir
	}
	teamTask := readOptionalSystemsRepoText(storeDir, systemSummaryTaskFile, systemSummaryPromptFileMaxBytes)
	talkingRules := readOptionalSystemsRepoText(storeDir, systemSummaryTalkingRulesFile, systemSummaryPromptFileMaxBytes)
	request.Action = "start"
	request.Prompt = buildSystemSummaryPrompt(title, factsText, teamTask, talkingRules)

	// Keeps internal SQLite purpose 'weekly_report' to match triage_agent_runs CHECK constraint.
	run, err := a.startTriageAgentRun(ctx, "weekly_report", startedBy, request, nil, func(*sql.Tx, string) error { return nil })
	if errors.Is(err, ErrConflict) {
		return systemSummaryWriteOutcome{
			text:           "Note: MMHotline wrote this summary directly because the triage agent was busy with another run.\n\n" + factsText,
			writtenBy:      "mmhotline",
			fallbackReason: "the triage agent was busy with another run",
			preempted:      true,
		}
	}
	if err != nil {
		return fallback(publicError(err))
	}
	stop := context.AfterFunc(ctx, func() {
		a.finishTriageAgentRun(run, triageagent.Event{Event: "failed", Reason: "The system summary request ended before the triage agent finished."})
	})
	<-run.done
	stop()

	a.triageAgent.mu.Lock()
	preempted := run.stoppedForTriageSession
	a.triageAgent.mu.Unlock()
	if preempted {
		return systemSummaryWriteOutcome{
			text:           "Note: MMHotline wrote this summary directly because a triage session needed the triage agent.\n\n" + factsText,
			writtenBy:      "mmhotline",
			triageRunID:    run.id,
			fallbackReason: "a triage session needed the triage agent",
			preempted:      true,
		}
	}
	if run.result.Event != "finished" {
		reason := strings.TrimSpace(run.result.Reason)
		if reason == "" {
			reason = "the triage agent run did not finish"
		}
		out := fallback(reason)
		out.triageRunID = run.id
		return out
	}
	answer := cleanSystemSummaryAgentAnswer(run.redact(run.result.Answer), title)
	if answer == "" || !utf8.ValidString(answer) || utf8.RuneCountInString(answer) > systemSummaryMaxAnswerRunes {
		out := fallback("the triage agent returned an empty or oversized summary")
		out.triageRunID = run.id
		return out
	}
	return systemSummaryWriteOutcome{
		text:        answer,
		writtenBy:   "triage_agent",
		triageRunID: run.id,
	}
}

func (a *App) buildSystemSummaryContent(ctx context.Context, now time.Time, periodDays int, useTriageAgent bool, startedBy string) (title, fullText, factsText, writtenBy, triageRunID, fallbackReason string, preempted bool, periodStart time.Time, zone *time.Location, err error) {
	ext := a.gatherSystemSummaryExternalData(ctx)
	var dbData systemSummaryDBData
	err = a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		var e error
		dbData, e = readSystemSummaryDBData(ctx, tx, now, periodDays)
		return e
	})
	if err != nil {
		return "", "", "", "", "", "", false, time.Time{}, nil, err
	}
	periodStart = dbData.PeriodStart
	zone = dbData.TimeZone
	title, factsText = renderSystemSummaryFacts(dbData, ext, a.WebURL)
	if !useTriageAgent {
		return title, factsText, factsText, "mmhotline", "", "", false, periodStart, zone, nil
	}
	outcome := a.writeSystemSummaryWithTriageAgent(ctx, startedBy, title, factsText)
	return title, outcome.text, factsText, outcome.writtenBy, outcome.triageRunID, outcome.fallbackReason, outcome.preempted, periodStart, zone, nil
}

// PreviewSystemSummary compiles the system summary as of now without saving or
// queueing any deliveries.
func (a *App) PreviewSystemSummary(ctx context.Context, p Principal, factsOnly bool) (SystemSummary, error) {
	now := a.Now().UTC()
	var actorName string
	var useAgent bool
	periodDays := defaultSystemSummaryEveryDays
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		m, err := RequireMember(ctx, tx, p, true)
		if err != nil {
			return err
		}
		actorName = m.Name
		sched, _, enabled, err := readAppliedSystemSummarySchedule(ctx, tx)
		if err != nil {
			return err
		}
		if enabled {
			periodDays = sched.normalizedEveryDays()
		}
		useAgent = !factsOnly && (!enabled || sched.UseTriageAgent)
		return nil
	}); err != nil {
		return SystemSummary{}, err
	}
	title, fullText, factsText, writtenBy, triageRunID, fallbackReason, _, periodStart, _, err := a.buildSystemSummaryContent(ctx, now, periodDays, useAgent, actorName)
	if err != nil {
		return SystemSummary{}, err
	}
	return SystemSummary{
		PeriodStart:    periodStart,
		PeriodEnd:      now,
		CreatedAt:      now,
		TriggeredBy:    "preview",
		Title:          title,
		FullText:       fullText,
		ShortText:      fullText,
		FactsText:      factsText,
		WrittenBy:      writtenBy,
		TriageRunID:    triageRunID,
		FallbackReason: fallbackReason,
	}, nil
}

// SendSystemSummaryNow builds, persists, and queues a system summary immediately.
func (a *App) SendSystemSummaryNow(ctx context.Context, p Principal, factsOnly bool) (SystemSummary, int, error) {
	var actorName string
	var useAgent bool
	periodDays := defaultSystemSummaryEveryDays
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		m, err := RequireMember(ctx, tx, p, true)
		if err != nil {
			return err
		}
		actorName = m.Name
		sched, _, enabled, err := readAppliedSystemSummarySchedule(ctx, tx)
		if err != nil {
			return err
		}
		if enabled {
			periodDays = sched.normalizedEveryDays()
		}
		useAgent = !factsOnly && (!enabled || sched.UseTriageAgent)
		return nil
	}); err != nil {
		return SystemSummary{}, 0, err
	}
	summary, queued, _, err := a.createAndQueueSystemSummary(ctx, "", actorName, actorName, a.Now().UTC(), periodDays, useAgent, false)
	return summary, queued, err
}

// DriveSystemSummary checks whether a scheduled system summary slot is due and,
// if so, launches generation off the scheduler loop so slow agent calls never
// delay alerts or deliveries.
func (a *App) DriveSystemSummary(ctx context.Context) error {
	now := a.Now().UTC()
	var slot time.Time
	var due bool
	var sched SystemSummarySchedule
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		var e error
		slot, due, _, sched, e = systemSummarySlotDue(ctx, tx, now)
		return e
	})
	if err != nil || !due {
		return err
	}
	slotKey := slot.UTC().Format(time.RFC3339)

	a.systemSummaries.mu.Lock()
	if a.systemSummaries.inFlight {
		a.systemSummaries.mu.Unlock()
		return nil
	}
	if a.systemSummaries.deferredSlot != slotKey {
		a.systemSummaries.deferredSlot = slotKey
		a.systemSummaries.deferredSince = now
	}
	allowDefer := sched.UseTriageAgent && now.Sub(a.systemSummaries.deferredSince) < systemSummaryTriageDeferLimit
	if allowDefer && a.triageRunBusy() {
		a.systemSummaries.mu.Unlock()
		return nil
	}
	a.systemSummaries.inFlight = true
	a.systemSummaries.wg.Add(1)
	a.systemSummaries.mu.Unlock()

	runCtx := a.mmhotlineStopping()
	if runCtx.Err() != nil {
		a.systemSummaries.mu.Lock()
		a.systemSummaries.inFlight = false
		a.systemSummaries.mu.Unlock()
		a.systemSummaries.wg.Done()
		return nil
	}
	periodDays := sched.normalizedEveryDays()
	go func() {
		defer func() {
			a.systemSummaries.mu.Lock()
			a.systemSummaries.inFlight = false
			a.systemSummaries.mu.Unlock()
			a.systemSummaries.wg.Done()
		}()
		if sched.UseTriageAgent {
			if _, _, prepErr := a.PrepareProposalsForSummary(runCtx, "MMHotline"); prepErr != nil && runCtx.Err() == nil && !errors.Is(prepErr, ErrConflict) {
				fmt.Fprintf(os.Stderr, "mmhotline: could not prepare proposals before system summary: %s\n", prepErr)
			}
		}
		_, _, _, genErr := a.createAndQueueSystemSummary(runCtx, slotKey, "scheduled", "MMHotline", a.Now().UTC(), periodDays, sched.UseTriageAgent, allowDefer)
		if genErr != nil && runCtx.Err() == nil {
			fmt.Fprintf(os.Stderr, "mmhotline: could not generate the system summary: %s\n", genErr)
		}
	}()
	return nil
}

func (a *App) createAndQueueSystemSummary(ctx context.Context, scheduleSlot, triggeredBy, startedBy string, now time.Time, periodDays int, useTriageAgent, allowDefer bool) (SystemSummary, int, bool, error) {
	if scheduleSlot != "" {
		var existing int
		if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT count(*) FROM weekly_reports WHERE schedule_slot=?`, scheduleSlot).Scan(&existing)
		}); err != nil || existing > 0 {
			return SystemSummary{}, 0, false, err
		}
	}
	title, fullText, factsText, writtenBy, triageRunID, fallbackReason, preempted, periodStart, zone, err := a.buildSystemSummaryContent(ctx, now, periodDays, useTriageAgent, startedBy)
	if err != nil {
		return SystemSummary{}, 0, false, err
	}
	if preempted && allowDefer {
		return SystemSummary{}, 0, true, nil
	}
	var summary SystemSummary
	queued := 0
	err = a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if scheduleSlot != "" {
			var existing int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM weekly_reports WHERE schedule_slot=?`, scheduleSlot).Scan(&existing); err != nil {
				return err
			}
			if existing > 0 {
				return nil
			}
		}
		summary = SystemSummary{
			ID:             NewID(),
			ScheduleSlot:   scheduleSlot,
			PeriodStart:    periodStart,
			PeriodEnd:      now,
			CreatedAt:      now,
			TriggeredBy:    triggeredBy,
			Title:          title,
			FullText:       fullText,
			ShortText:      fullText,
			FactsText:      factsText,
			WrittenBy:      writtenBy,
			TriageRunID:    triageRunID,
			FallbackReason: fallbackReason,
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO weekly_reports(id,schedule_slot,period_start,period_end,created_at,triggered_by,title,full_text,short_text,facts_text,written_by,triage_run_id,fallback_reason) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			summary.ID, summary.ScheduleSlot, summary.PeriodStart.Unix(), summary.PeriodEnd.Unix(), summary.CreatedAt.Unix(), summary.TriggeredBy, summary.Title, summary.FullText, summary.ShortText, summary.FactsText, summary.WrittenBy, summary.TriageRunID, summary.FallbackReason); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM weekly_reports WHERE id NOT IN (SELECT id FROM weekly_reports ORDER BY created_at DESC, id DESC LIMIT ?)`, maxSystemSummariesRetained); err != nil {
			return err
		}
		queued, err = a.queueSystemSummaryDeliveries(ctx, tx, summary, zone)
		return err
	})
	return summary, queued, false, err
}

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// splitSystemSummaryMessage splits text into clean chunks within maxUnits (using
// measure, e.g. utf8.RuneCountInString or utf16Len) on paragraph, line, or word
// boundaries so messages never cut mid-word. If text exceeds maxParts chunks,
// the final chunk ends cleanly at a boundary with a note pointing to MMHotline.
func splitSystemSummaryMessage(text string, maxUnits, maxParts int, measure func(string) int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return []string{""}
	}
	if maxUnits < 40 {
		maxUnits = 40
	}
	if maxParts < 1 {
		maxParts = 1
	}
	if measure(text) <= maxUnits {
		return []string{text}
	}

	// Flatten text into atomic units (paragraphs split into lines when a single
	// paragraph exceeds maxUnits, and words if a single line exceeds maxUnits).
	type segment struct {
		text string
		sep  string // separator before this segment when joining onto the current chunk
	}
	var segments []segment
	paragraphs := strings.Split(text, "\n\n")
	for _, rawPara := range paragraphs {
		para := strings.TrimSpace(rawPara)
		if para == "" {
			continue
		}
		paraSep := "\n\n"
		if len(segments) == 0 {
			paraSep = ""
		}
		if measure(para) <= maxUnits {
			segments = append(segments, segment{text: para, sep: paraSep})
			continue
		}
		lines := strings.Split(para, "\n")
		for lIdx, rawLine := range lines {
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			sep := "\n"
			if lIdx == 0 {
				sep = paraSep
			}
			if measure(line) <= maxUnits {
				segments = append(segments, segment{text: line, sep: sep})
				continue
			}
			words := strings.Fields(line)
			for wIdx, word := range words {
				wSep := " "
				if wIdx == 0 {
					wSep = sep
				}
				if measure(word) <= maxUnits {
					segments = append(segments, segment{text: word, sep: wSep})
					continue
				}
				// Single unbroken token (e.g. very long URL): split by runes.
				var cur strings.Builder
				first := true
				for _, r := range word {
					cand := cur.String() + string(r)
					if cur.Len() > 0 && measure(cand) > maxUnits {
						sSep := ""
						if first {
							sSep = wSep
							first = false
						}
						segments = append(segments, segment{text: cur.String(), sep: sSep})
						cur.Reset()
					}
					cur.WriteRune(r)
				}
				if cur.Len() > 0 {
					sSep := ""
					if first {
						sSep = wSep
					}
					segments = append(segments, segment{text: cur.String(), sep: sSep})
				}
			}
		}
	}

	var parts []string
	var cur strings.Builder
	overflowed := false
	for idx, seg := range segments {
		if cur.Len() == 0 {
			cur.WriteString(seg.text)
			continue
		}
		candidate := cur.String() + seg.sep + seg.text
		if measure(candidate) <= maxUnits {
			cur.WriteString(seg.sep)
			cur.WriteString(seg.text)
			continue
		}
		parts = append(parts, cur.String())
		cur.Reset()
		if len(parts) >= maxParts {
			overflowed = idx < len(segments)
			break
		}
		cur.WriteString(seg.text)
	}
	if cur.Len() > 0 && len(parts) < maxParts {
		parts = append(parts, cur.String())
	} else if cur.Len() > 0 {
		overflowed = true
	}

	if overflowed && len(parts) > 0 {
		const moreNote = "\n\nOpen the full summary in MMHotline for the rest."
		last := parts[len(parts)-1]
		noteUnits := measure(moreNote)
		budget := maxUnits - noteUnits
		if budget < 20 {
			budget = 20
		}
		for measure(last) > budget {
			if cut := strings.LastIndex(last, "\n"); cut > 0 {
				last = strings.TrimSpace(last[:cut])
				continue
			}
			if cut := strings.LastIndex(last, " "); cut > 0 {
				last = strings.TrimSpace(last[:cut])
				continue
			}
			runes := []rune(last)
			if len(runes) <= 1 {
				break
			}
			last = string(runes[:len(runes)-1])
		}
		parts[len(parts)-1] = strings.TrimSpace(last) + moreNote
	}
	return parts
}

func (a *App) queueSystemSummaryDeliveries(ctx context.Context, tx *sql.Tx, summary SystemSummary, zone *time.Location) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+contactMethodColumns+` FROM contact_methods WHERE deleted=0 AND receive_weekly_report=1 ORDER BY id`)
	if err != nil {
		return 0, err
	}
	var methods []ContactMethod
	for rows.Next() {
		c, scanErr := scanContactMethod(rows)
		if scanErr != nil {
			rows.Close()
			return 0, scanErr
		}
		methods = append(methods, c)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	if zone == nil {
		zone = time.UTC
	}
	summaryURL := systemSummaryPageLink(a.WebURL, "/summaries/"+summary.ID)
	queued := 0
	for _, c := range methods {
		facts, known := contactMethodTypeFacts(c.ContactMethodType)
		if !known || facts.SOSOnly {
			continue
		}
		reason := ""
		allowed, why, err := DeliveryAllowed(ctx, tx, c.MemberID, c.ContactMethodType, c.SendWhileUnavailableOrMuted, false, summary.CreatedAt)
		if err != nil {
			return queued, err
		}
		if !allowed {
			reason = why
		}

		var parts []string
		switch c.ContactMethodType {
		case "pushover_notification":
			parts = splitSystemSummaryMessage(summary.FullText, systemSummaryPushoverPartMaxRunes, systemSummaryPushoverMaxParts, utf8.RuneCountInString)
		case "telegram_message":
			// Reserve UTF-16 budget for title + "(4/4)\n\n" + "\n\nOpen: <url>".
			overhead := utf16Len(summary.Title+" (4/4)\n\n") + 32
			if summaryURL != "" {
				overhead += utf16Len("\n\nOpen: " + summaryURL)
			}
			budget := telegramMaximumMessageRunes - overhead
			if budget < 500 {
				budget = 500
			}
			parts = splitSystemSummaryMessage(summary.FullText, budget, systemSummaryTelegramMaxParts, utf16Len)
		default:
			parts = []string{summary.FullText}
		}

		for idx, partText := range parts {
			partTitle := summary.Title
			notificationKey := "system_summary/" + summary.ID
			if len(parts) > 1 {
				partTitle = fmt.Sprintf("%s (%d/%d)", summary.Title, idx+1, len(parts))
				notificationKey = fmt.Sprintf("system_summary/%s/%d", summary.ID, idx+1)
			}
			body := partTitle + "\n\n" + partText
			alertMessage := partText
			if c.ContactMethodType == "email" {
				body = appendNotificationParagraph(partText, "Time: "+formatTeamTime(summary.CreatedAt, summary.CreatedAt, zone))
			}
			d := Delivery{
				ID:                    NewID(),
				NotificationKey:       notificationKey,
				SystemSummaryID:       summary.ID,
				ContactMethodID:       c.ID,
				ContactMethodRevision: c.Revision,
				MemberID:              c.MemberID,
				ContactMethodType:     c.ContactMethodType,
				SentTo:                c.SentTo,
				Purpose:               "system_summary",
				Severity:              "info",
				Subject:               partTitle,
				Message:               body,
				Title:                 partTitle,
				AlertMessage:          alertMessage,
				State:                 "queued",
				CreatedAt:             summary.CreatedAt,
				NextAttempt:           summary.CreatedAt,
			}
			if reason != "" {
				d.State = "suppressed"
				d.Reason = reason
				d.NextAttempt = time.Time{}
			}
			if err = insertDelivery(ctx, tx, d); err != nil {
				return queued, err
			}
			if d.State == "queued" {
				queued++
			}
		}
	}
	return queued, nil
}

const systemSummarySelectColumns = `id,schedule_slot,period_start,period_end,created_at,triggered_by,title,full_text,short_text,facts_text,written_by,triage_run_id,fallback_reason`

func scanSystemSummary(row scanner) (SystemSummary, error) {
	var r SystemSummary
	var start, end, created int64
	err := row.Scan(&r.ID, &r.ScheduleSlot, &start, &end, &created, &r.TriggeredBy, &r.Title, &r.FullText, &r.ShortText, &r.FactsText, &r.WrittenBy, &r.TriageRunID, &r.FallbackReason)
	if err != nil {
		return r, err
	}
	r.PeriodStart = deadlineTime(start)
	r.PeriodEnd = deadlineTime(end)
	r.CreatedAt = deadlineTime(created)
	return r, nil
}

// SystemSummaries lists the newest saved system summaries and current checks for
// the web interface.
func (a *App) SystemSummaries(ctx context.Context, p Principal) (summaries []SystemSummary, checks []SystemSummaryCheck, schedule *SystemSummarySchedule, zone *time.Location, err error) {
	now := a.Now().UTC()
	err = a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := RequireMember(ctx, tx, p, false); err != nil {
			return err
		}
		if zone, err = teamTimeZone(ctx, tx); err != nil {
			return err
		}
		if zone == nil {
			zone = time.UTC
		}
		if sched, _, enabled, err := readAppliedSystemSummarySchedule(ctx, tx); err != nil {
			return err
		} else if enabled {
			schedule = &sched
		}
		if checks, err = readSystemSummaryChecks(ctx, tx, now); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+systemSummarySelectColumns+` FROM weekly_reports ORDER BY created_at DESC, id DESC LIMIT ?`, maxSystemSummariesRetained)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, scanErr := scanSystemSummary(rows)
			if scanErr != nil {
				return scanErr
			}
			summaries = append(summaries, r)
		}
		return rows.Err()
	})
	return summaries, checks, schedule, zone, err
}

// SystemSummaryByID returns one persisted system summary and its deliveries.
func (a *App) SystemSummaryByID(ctx context.Context, p Principal, id string) (SystemSummary, []Delivery, error) {
	if !recordIDPattern.MatchString(id) {
		return SystemSummary{}, nil, ErrNotFound
	}
	var summary SystemSummary
	var deliveries []Delivery
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := RequireMember(ctx, tx, p, false); err != nil {
			return err
		}
		var err error
		summary, err = scanSystemSummary(tx.QueryRowContext(ctx, `SELECT `+systemSummarySelectColumns+` FROM weekly_reports WHERE id=?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+deliveryColumns+` FROM deliveries WHERE weekly_report_id=? ORDER BY created_at DESC, id DESC LIMIT 200`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			d, scanErr := scanDelivery(rows)
			if scanErr != nil {
				return scanErr
			}
			deliveries = append(deliveries, d)
		}
		return rows.Err()
	})
	return summary, deliveries, err
}
