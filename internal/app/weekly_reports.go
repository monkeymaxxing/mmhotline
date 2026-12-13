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
	"time"
	"unicode"
	"unicode/utf8"
)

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
 short_text TEXT NOT NULL
);
CREATE UNIQUE INDEX weekly_reports_schedule_slot ON weekly_reports(schedule_slot) WHERE schedule_slot != '';
CREATE INDEX weekly_reports_created_at ON weekly_reports(created_at DESC);
`

const (
	weeklyReportPartName            = "weekly_report"
	defaultWeeklyReportWeekday      = 1 // Monday (ISO 1=Monday..7=Sunday)
	defaultWeeklyReportHour         = 9
	defaultWeeklyReportMinute       = 0
	defaultWeeklyReportExpectedDays = 8
	maxWeeklyReportChecks           = 100
	maxWeeklyReportsRetained        = 52
	weeklyReportMissWindow          = 24 * time.Hour
	weeklyReportShortMaxRunes       = 900
	openSoftwareFindingsMaxBytes    = 64 * 1024
)

var weeklyReportCheckIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// addWeeklyReports is database format 8: adds weekly report opt-in on contact
// methods, weekly_report_id on deliveries, and the weekly_report_checks and
// weekly_reports tables. Existing non-voice contact methods opt in so upgraded
// installations start receiving weekly reports without recreating methods.
func addWeeklyReports(tx *sql.Tx) error {
	for _, statement := range []string{
		`ALTER TABLE contact_methods ADD COLUMN receive_weekly_report INTEGER NOT NULL DEFAULT 0`,
		`UPDATE contact_methods SET receive_weekly_report=1 WHERE contact_method_type != 'automated_voice_call'`,
		`ALTER TABLE deliveries ADD COLUMN weekly_report_id TEXT NOT NULL DEFAULT ''`,
		weeklyReportSchema,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

// WeeklyReportSchedule is the normalized weekly report schedule kept in
// settings_file_parts. Weekday uses 1 (Monday) through 7 (Sunday).
type WeeklyReportSchedule struct {
	Weekday int `json:"weekday"`
	Hour    int `json:"hour"`
	Minute  int `json:"minute"`
}

func (s WeeklyReportSchedule) Description(zone *time.Location) string {
	weekday := isoWeekdayToTimeWeekday(s.Weekday).String()
	tz := "UTC"
	if zone != nil {
		tz = zone.String()
	}
	return fmt.Sprintf("Every %s at %02d:%02d (%s)", weekday, s.Hour, s.Minute, tz)
}

func normalizedWeeklyReportSettings(s *SettingsWeeklyReport) *WeeklyReportSchedule {
	if s == nil {
		return nil
	}
	out := &WeeklyReportSchedule{
		Weekday: defaultWeeklyReportWeekday,
		Hour:    defaultWeeklyReportHour,
		Minute:  defaultWeeklyReportMinute,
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
	return out
}

func checkWeeklyReportSettings(s SettingsWeeklyReport, problems *settingsProblems) {
	if s.Weekday != nil && (*s.Weekday < 1 || *s.Weekday > 7) {
		problems.add("weekly_report.weekday", "must be a whole number from 1 (Monday) to 7 (Sunday)")
	}
	if s.Hour != nil && (*s.Hour < 0 || *s.Hour > 23) {
		problems.add("weekly_report.hour", "must be a whole number from 0 to 23")
	}
	if s.Minute != nil && (*s.Minute < 0 || *s.Minute > 59) {
		problems.add("weekly_report.minute", "must be a whole number from 0 to 59")
	}
}

// settingsWeeklyReportPart stores the applied weekly_report schedule in
// settings_file_parts; applied_at records when the current schedule took effect.
var settingsWeeklyReportPart = settingsFilePart{
	name: weeklyReportPartName,
	value: fileValue(func(s Settings) any {
		return normalizedWeeklyReportSettings(s.WeeklyReport)
	}),
	apply:       func(context.Context, *App, Settings) error { return nil },
	keepsValues: true,
}

func readAppliedWeeklyReportSchedule(ctx context.Context, tx rowQuerier) (WeeklyReportSchedule, time.Time, bool, error) {
	var values string
	var appliedAt int64
	err := tx.QueryRowContext(ctx, `SELECT applied_values, applied_at FROM settings_file_parts WHERE part=?`, weeklyReportPartName).Scan(&values, &appliedAt)
	if errors.Is(err, sql.ErrNoRows) || values == "" || values == "null" {
		return WeeklyReportSchedule{}, time.Time{}, false, nil
	}
	if err != nil {
		return WeeklyReportSchedule{}, time.Time{}, false, err
	}
	var schedule WeeklyReportSchedule
	if err = json.Unmarshal([]byte(values), &schedule); err != nil {
		return WeeklyReportSchedule{}, time.Time{}, false, err
	}
	if schedule.Weekday < 1 || schedule.Weekday > 7 {
		schedule.Weekday = defaultWeeklyReportWeekday
	}
	return schedule, deadlineTime(appliedAt), true, nil
}

func isoWeekdayToTimeWeekday(isoWeekday int) time.Weekday {
	if isoWeekday == 7 {
		return time.Sunday
	}
	return time.Weekday(isoWeekday)
}

// weeklyReportSlots returns the latest scheduled occurrence at or before now
// and the next occurrence strictly after now, in UTC, respecting calendar days
// in zone across daylight saving changes.
func weeklyReportSlots(s WeeklyReportSchedule, zone *time.Location, now time.Time) (latest, next time.Time) {
	if zone == nil {
		zone = time.UTC
	}
	localNow := now.In(zone)
	targetWeekday := isoWeekdayToTimeWeekday(s.Weekday)
	diff := int(localNow.Weekday()) - int(targetWeekday)
	if diff < 0 {
		diff += 7
	}
	candidate := time.Date(localNow.Year(), localNow.Month(), localNow.Day()-diff, s.Hour, s.Minute, 0, 0, zone)
	if candidate.After(localNow) {
		prev := candidate.AddDate(0, 0, -7)
		latestLocal := time.Date(prev.Year(), prev.Month(), prev.Day(), s.Hour, s.Minute, 0, 0, zone)
		return latestLocal.UTC(), candidate.UTC()
	}
	nextDate := candidate.AddDate(0, 0, 7)
	nextLocal := time.Date(nextDate.Year(), nextDate.Month(), nextDate.Day(), s.Hour, s.Minute, 0, 0, zone)
	return candidate.UTC(), nextLocal.UTC()
}

func weeklyReportSlotDue(ctx context.Context, tx *sql.Tx, now time.Time) (slot time.Time, due bool, nextDeadline time.Time, err error) {
	schedule, enabledAt, enabled, err := readAppliedWeeklyReportSchedule(ctx, tx)
	if err != nil || !enabled {
		return time.Time{}, false, time.Time{}, err
	}
	zone, err := teamTimeZone(ctx, tx)
	if err != nil {
		return time.Time{}, false, time.Time{}, err
	}
	latest, next := weeklyReportSlots(schedule, zone, now)
	if !latest.Before(enabledAt) && now.Sub(latest) <= weeklyReportMissWindow {
		slotKey := latest.UTC().Format(time.RFC3339)
		var existing int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM weekly_reports WHERE schedule_slot=?`, slotKey).Scan(&existing); err != nil {
			return time.Time{}, false, time.Time{}, err
		}
		if existing == 0 {
			return latest, true, latest, nil
		}
	}
	return time.Time{}, false, next, nil
}

func nextWeeklyReportDeadline(ctx context.Context, tx *sql.Tx, now time.Time) (time.Time, error) {
	_, _, next, err := weeklyReportSlotDue(ctx, tx, now)
	return next, err
}

// WeeklyReportCheck is the latest recorded outcome of one scheduled job or
// check that reports into MMHotline's weekly report.
type WeeklyReportCheck struct {
	CheckID           string    `json:"check_id"`
	Label             string    `json:"label"`
	Status            string    `json:"status"`
	Summary           string    `json:"summary"`
	ExpectedEveryDays int       `json:"expected_every_days"`
	RecordedAt        time.Time `json:"recorded_at"`
	RecordedBy        string    `json:"recorded_by"`
	Overdue           bool      `json:"overdue"`
}

// WeeklyReportCheckInput is the input to RecordWeeklyReportCheck.
type WeeklyReportCheckInput struct {
	CheckID           string `json:"check_id"`
	Label             string `json:"label"`
	Status            string `json:"status"`
	Summary           string `json:"summary"`
	ExpectedEveryDays *int   `json:"expected_every_days,omitempty"`
}

// WeeklyReport is one persisted weekly report.
type WeeklyReport struct {
	ID           string    `json:"weekly_report_id"`
	ScheduleSlot string    `json:"schedule_slot,omitempty"`
	PeriodStart  time.Time `json:"period_start"`
	PeriodEnd    time.Time `json:"period_end"`
	CreatedAt    time.Time `json:"created_at"`
	TriggeredBy  string    `json:"triggered_by"`
	Title        string    `json:"title"`
	FullText     string    `json:"full_text"`
	ShortText    string    `json:"short_text"`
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

// RecordWeeklyReportCheck validates and upserts one check's latest outcome.
func (a *App) RecordWeeklyReportCheck(ctx context.Context, p Principal, in WeeklyReportCheckInput) (WeeklyReportCheck, error) {
	var out WeeklyReportCheck
	checkID := strings.TrimSpace(in.CheckID)
	if !weeklyReportCheckIDPattern.MatchString(checkID) {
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
	expectedDays := defaultWeeklyReportExpectedDays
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
			if total >= maxWeeklyReportChecks {
				return fmt.Errorf("%w: at most %d weekly report checks can be recorded", ErrRateLimited, maxWeeklyReportChecks)
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO weekly_report_checks(check_id,label,status,summary,expected_every_days,recorded_at,recorded_by) VALUES(?,?,?,?,?,?,?) ON CONFLICT(check_id) DO UPDATE SET label=excluded.label,status=excluded.status,summary=excluded.summary,expected_every_days=excluded.expected_every_days,recorded_at=excluded.recorded_at,recorded_by=excluded.recorded_by`, checkID, label, status, summary, expectedDays, now.Unix(), m.Name); err != nil {
			return err
		}
		out = WeeklyReportCheck{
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

// RemoveWeeklyReportCheck removes a recorded check so disabled jobs no longer
// appear as overdue in weekly reports.
func (a *App) RemoveWeeklyReportCheck(ctx context.Context, p Principal, checkID string) error {
	checkID = strings.TrimSpace(checkID)
	if !weeklyReportCheckIDPattern.MatchString(checkID) {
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
			return fmt.Errorf("%w: no weekly report check has ID %s", ErrNotFound, checkID)
		}
		return nil
	})
}

func readWeeklyReportChecks(ctx context.Context, tx *sql.Tx, now time.Time) ([]WeeklyReportCheck, error) {
	rows, err := tx.QueryContext(ctx, `SELECT check_id,label,status,summary,expected_every_days,recorded_at,recorded_by FROM weekly_report_checks ORDER BY check_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WeeklyReportCheck
	for rows.Next() {
		var c WeeklyReportCheck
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

type weeklyReportExternalData struct {
	HasFleetView         bool
	FleetView            fleetView
	FleetViewError       string
	OpenSoftwareFindings []string
}

// gatherWeeklyReportExternalData performs bounded external reads (fleet view
// socket and open_software_findings.md) outside any database transaction.
func (a *App) gatherWeeklyReportExternalData(ctx context.Context) weeklyReportExternalData {
	var data weeklyReportExternalData
	if a.FleetViewSocket != "" {
		data.HasFleetView = true
		view, err := readFleetView(ctx, a.FleetViewSocket)
		if err != nil {
			data.FleetViewError = "Could not read fleet health (" + truncateRunes(err.Error(), 120) + ")."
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
)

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
	lines := strings.Split(string(raw), "\n")
	inSection := false
	var findings []string
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "#") {
			heading := strings.TrimLeft(trimmed, "#")
			if strings.HasPrefix(heading, " ") {
				normalized := strings.ToLower(strings.TrimRight(strings.TrimSpace(heading), ":"))
				if strings.HasPrefix(normalized, "findings a person must act on") {
					inSection = true
					continue
				}
				if inSection {
					break
				}
				continue
			}
		}
		if !inSection || trimmed == "" || trimmed == "---" || trimmed == "***" {
			continue
		}
		if strings.EqualFold(trimmed, "No open findings.") || strings.EqualFold(trimmed, "None.") || strings.EqualFold(trimmed, "None") {
			continue
		}
		// Skip markdown table separator rows and header rows immediately above them.
		if markdownTableSepPattern.MatchString(trimmed) {
			continue
		}
		if strings.Contains(trimmed, "|") && i+1 < len(lines) && markdownTableSepPattern.MatchString(strings.TrimSpace(lines[i+1])) {
			continue
		}
		item := trimmed
		switch {
		case strings.HasPrefix(item, "- ") || strings.HasPrefix(item, "* "):
			item = strings.TrimSpace(item[2:])
		case numberedListPrefixPattern.MatchString(item):
			item = strings.TrimSpace(numberedListPrefixPattern.ReplaceAllString(item, ""))
		case strings.HasPrefix(item, "|") && strings.HasSuffix(item, "|"):
			cells := strings.Split(strings.Trim(item, "|"), "|")
			var cleaned []string
			for _, cell := range cells {
				if c := strings.TrimSpace(cell); c != "" {
					cleaned = append(cleaned, c)
				}
			}
			item = strings.Join(cleaned, " - ")
		}
		if item == "" || strings.EqualFold(item, "No open findings.") || strings.EqualFold(item, "None.") {
			continue
		}
		findings = append(findings, truncateRunes(item, 160))
		if len(findings) >= 10 {
			break
		}
	}
	return findings
}

type weeklyReportIncidentHighlight struct {
	Title    string
	Status   string
	Duration time.Duration
}

type weeklyReportDBData struct {
	TeamName                string
	TimeZone                *time.Location
	PeriodStart, PeriodEnd  time.Time
	Checks                  []WeeklyReportCheck
	SOSCount                int
	SOSHighlights           []weeklyReportIncidentHighlight
	OpenSOSCount            int
	OpenSOSTitles           []string
	WarningCount            int
	TriageSessionsCount     int
	TriageUsage             TriageAgentUsage
	PlaybooksRan            int
	PlaybooksFailed         int
	TriageReportHighlights  []string
	PendingApprovalsCount   int
	AlertSourceIssuesCount  int
	AlertSourceIssueLatest  string
	SoftwareReviewsFinished int
	SoftwareReviewsFailed   int
	CredentialIssues        []string
}

func readWeeklyReportDBData(ctx context.Context, tx *sql.Tx, periodStart, periodEnd time.Time) (weeklyReportDBData, error) {
	data := weeklyReportDBData{
		PeriodStart: periodStart.UTC(),
		PeriodEnd:   periodEnd.UTC(),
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
	if data.Checks, err = readWeeklyReportChecks(ctx, tx, periodEnd); err != nil {
		return data, err
	}
	sinceUnix := periodStart.UTC().Unix()
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM incidents WHERE created_at>=? AND source_id!=?`, sinceUnix, testAlertSourceID).Scan(&data.SOSCount); err != nil {
		return data, err
	}
	if data.SOSCount > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT a.title, i.status, i.created_at, i.resolved_at FROM incidents i JOIN alerts a ON a.id=i.opening_alert_id WHERE i.created_at>=? AND i.source_id!=? ORDER BY i.created_at DESC LIMIT 5`, sinceUnix, testAlertSourceID)
		if err != nil {
			return data, err
		}
		for rows.Next() {
			var title, status string
			var createdAt, resolvedAt int64
			if err = rows.Scan(&title, &status, &createdAt, &resolvedAt); err != nil {
				rows.Close()
				return data, err
			}
			var dur time.Duration
			if resolvedAt > createdAt {
				dur = time.Duration(resolvedAt-createdAt) * time.Second
			}
			data.SOSHighlights = append(data.SOSHighlights, weeklyReportIncidentHighlight{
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
		rows, err := tx.QueryContext(ctx, `SELECT a.title FROM incidents i JOIN alerts a ON a.id=i.opening_alert_id WHERE i.status!='resolved' AND i.source_id!=? ORDER BY i.created_at ASC LIMIT 3`, testAlertSourceID)
		if err != nil {
			return data, err
		}
		for rows.Next() {
			var title string
			if err = rows.Scan(&title); err != nil {
				rows.Close()
				return data, err
			}
			data.OpenSOSTitles = append(data.OpenSOSTitles, humanizeAlertTitle(title))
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
	if data.TriageUsage, err = readTriageAgentUsage(ctx, tx, periodStart, periodEnd); err != nil {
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
		line := firstSummaryLine(text, 120)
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
		line = strings.TrimSpace(line)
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

func formatWeeklyReportCheckTime(recordedAt time.Time, zone *time.Location) string {
	if recordedAt.IsZero() {
		return "not recorded"
	}
	if zone == nil {
		zone = time.UTC
	}
	return recordedAt.In(zone).Format("Mon 15:04 MST")
}

func renderWeeklyReport(db weeklyReportDBData, ext weeklyReportExternalData) (title, fullText, shortText string) {
	startLocal := db.PeriodStart.In(db.TimeZone)
	endLocal := db.PeriodEnd.In(db.TimeZone)
	periodLabel := startLocal.Format("Jan 2") + " to " + endLocal.Format("Jan 2")
	title = fmt.Sprintf("Weekly summary: %s (%s)", db.TeamName, periodLabel)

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
				detail := node.Name
				if node.State == "silent" {
					detail += " (silent)"
				} else if node.Report != nil && len(node.Report.Summary.Attention) > 0 {
					first := node.Report.Summary.Attention[0]
					label := first.WhatIsChecked
					if label == "" {
						label = first.Check
					}
					if label != "" {
						detail += " (" + label + ")"
					}
				}
				attentionServers = append(attentionServers, detail)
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

	// Collect items waiting on a person.
	var waiting []string
	if db.OpenSOSCount > 0 {
		line := countedNoun(db.OpenSOSCount, "open SOS incident", "open SOS incidents")
		if len(db.OpenSOSTitles) > 0 {
			line += ": " + strings.Join(db.OpenSOSTitles, "; ")
		}
		waiting = append(waiting, line)
	}
	if db.PendingApprovalsCount > 0 {
		waiting = append(waiting, countedNoun(db.PendingApprovalsCount, "playbook waiting for approval", "playbooks waiting for approval"))
	}
	for _, srv := range attentionServers {
		waiting = append(waiting, "Server needs attention: "+srv)
	}
	for _, check := range db.Checks {
		if check.Overdue {
			days := int(db.PeriodEnd.Sub(check.RecordedAt).Hours() / 24)
			waiting = append(waiting, fmt.Sprintf("%s is overdue (last recorded %s ago)", check.Label, countedNoun(days, "day", "days")))
		} else if check.Status == "failed" || check.Status == "warn" {
			waiting = append(waiting, fmt.Sprintf("%s reported %s: %s", check.Label, check.Status, check.Summary))
		}
	}
	for _, finding := range ext.OpenSoftwareFindings {
		waiting = append(waiting, "Software finding: "+finding)
	}
	waiting = append(waiting, db.CredentialIssues...)

	// Triage runs & cost summary.
	totalRuns := 0
	for _, r := range db.TriageUsage.Runs {
		totalRuns += r.Runs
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
			parts = append(parts, fmt.Sprintf("%d tokens", totalTokens))
		}
		triageLine = strings.Join(parts, ", ")
	}

	quietWeek := db.SOSCount == 0 && db.WarningCount == 0 && totalRuns == 0 && len(waiting) == 0 && ext.FleetViewError == ""

	// Headline.
	var headline string
	switch {
	case quietWeek && fleetLine != "":
		headline = "All quiet. " + fleetLine
	case quietWeek:
		headline = "All quiet."
	case len(waiting) > 0 && fleetLine != "":
		headline = fmt.Sprintf("%s %s waiting on you.", fleetLine, countedNoun(len(waiting), "item", "items"))
	case len(waiting) > 0:
		headline = fmt.Sprintf("%s waiting on you.", countedNoun(len(waiting), "item", "items"))
	case fleetLine != "":
		headline = fleetLine
	default:
		headline = "Summary for the last 7 days."
	}

	// Build full_text.
	var full []string
	full = append(full, headline)
	if ext.HasFleetView && ext.FleetViewError == "" && ext.FleetView.SetAsideFindingCount > 0 {
		full = append(full, fmt.Sprintf("Set aside after investigation: %s on %s.",
			countedNoun(ext.FleetView.SetAsideFindingCount, "finding", "findings"),
			countedNoun(ext.FleetView.NodesWithSetAsideFindings, "server", "servers")))
	}

	if len(db.Checks) > 0 {
		full = append(full, "", "Weekly checks:")
		for _, c := range db.Checks {
			when := formatWeeklyReportCheckTime(c.RecordedAt, db.TimeZone)
			if c.Overdue {
				full = append(full, fmt.Sprintf("- %s: OVERDUE (last recorded %s: %s)", c.Label, when, c.Summary))
			} else {
				full = append(full, fmt.Sprintf("- %s: %s (%s) - %s", c.Label, c.Status, when, c.Summary))
			}
		}
	}

	full = append(full, "", "Last 7 days:")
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
		full = append(full, fmt.Sprintf("  * %s (%s%s)", inc.Title, inc.Status, dur))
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
	if db.AlertSourceIssuesCount > 0 {
		line := fmt.Sprintf("- Alert source notices: %d", db.AlertSourceIssuesCount)
		if db.AlertSourceIssueLatest != "" {
			line += " (latest: " + truncateRunes(db.AlertSourceIssueLatest, 100) + ")"
		}
		full = append(full, line)
	}

	if len(waiting) > 0 {
		full = append(full, "", "Waiting on you:")
		for _, item := range waiting {
			full = append(full, "- "+item)
		}
	} else {
		full = append(full, "", "Nothing needs your attention.")
	}

	fullText = strings.Join(full, "\n")

	// Build short_text (guaranteed <= weeklyReportShortMaxRunes for Pushover).
	var short []string
	short = append(short, headline)
	if len(db.Checks) > 0 {
		short = append(short, "", "Checks:")
		for i, c := range db.Checks {
			if i >= 6 {
				short = append(short, fmt.Sprintf("- And %d more checks", len(db.Checks)-i))
				break
			}
			if c.Overdue {
				short = append(short, fmt.Sprintf("- %s: OVERDUE", c.Label))
			} else {
				short = append(short, fmt.Sprintf("- %s: %s - %s", c.Label, c.Status, truncateRunes(c.Summary, 80)))
			}
		}
	}
	short = append(short, "", fmt.Sprintf("Last 7 days: %d SOS, %d warnings, triage %s.", db.SOSCount, db.WarningCount, triageLine))
	if len(waiting) > 0 {
		short = append(short, "", "Waiting on you:")
		for i, item := range waiting {
			if i >= 4 {
				short = append(short, fmt.Sprintf("- And %d more", len(waiting)-i))
				break
			}
			short = append(short, "- "+truncateRunes(item, 90))
		}
	} else {
		short = append(short, "", "Nothing needs your attention.")
	}
	shortText = truncateRunes(strings.Join(short, "\n"), weeklyReportShortMaxRunes)
	return title, fullText, shortText
}

// PreviewWeeklyReport compiles the weekly report as of now without saving or
// queueing any deliveries.
func (a *App) PreviewWeeklyReport(ctx context.Context, p Principal) (WeeklyReport, error) {
	now := a.Now().UTC()
	var authorized bool
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		_, err := RequireMember(ctx, tx, p, true)
		authorized = err == nil
		return err
	}); err != nil || !authorized {
		return WeeklyReport{}, err
	}
	ext := a.gatherWeeklyReportExternalData(ctx)
	var report WeeklyReport
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		periodStart := now.Add(-7 * 24 * time.Hour)
		dbData, err := readWeeklyReportDBData(ctx, tx, periodStart, now)
		if err != nil {
			return err
		}
		title, fullText, shortText := renderWeeklyReport(dbData, ext)
		report = WeeklyReport{
			PeriodStart: periodStart,
			PeriodEnd:   now,
			CreatedAt:   now,
			TriggeredBy: "preview",
			Title:       title,
			FullText:    fullText,
			ShortText:   shortText,
		}
		return nil
	})
	return report, err
}

// SendWeeklyReportNow builds, persists, and queues a weekly report immediately.
func (a *App) SendWeeklyReportNow(ctx context.Context, p Principal) (WeeklyReport, int, error) {
	var actorName string
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		m, err := RequireMember(ctx, tx, p, true)
		if err != nil {
			return err
		}
		actorName = m.Name
		return nil
	}); err != nil {
		return WeeklyReport{}, 0, err
	}
	return a.createAndQueueWeeklyReport(ctx, "", actorName, a.Now().UTC())
}

// DriveWeeklyReport checks whether a scheduled weekly report slot is due and,
// if so, compiles, saves, and queues it once.
func (a *App) DriveWeeklyReport(ctx context.Context) error {
	now := a.Now().UTC()
	var slot time.Time
	var due bool
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		var err error
		slot, due, _, err = weeklyReportSlotDue(ctx, tx, now)
		return err
	})
	if err != nil || !due {
		return err
	}
	_, _, err = a.createAndQueueWeeklyReport(ctx, slot.UTC().Format(time.RFC3339), "scheduled", now)
	return err
}

func (a *App) createAndQueueWeeklyReport(ctx context.Context, scheduleSlot, triggeredBy string, now time.Time) (WeeklyReport, int, error) {
	ext := a.gatherWeeklyReportExternalData(ctx)
	var report WeeklyReport
	queued := 0
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if scheduleSlot != "" {
			var existing int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM weekly_reports WHERE schedule_slot=?`, scheduleSlot).Scan(&existing); err != nil {
				return err
			}
			if existing > 0 {
				return nil
			}
		}
		periodStart := now.Add(-7 * 24 * time.Hour)
		dbData, err := readWeeklyReportDBData(ctx, tx, periodStart, now)
		if err != nil {
			return err
		}
		title, fullText, shortText := renderWeeklyReport(dbData, ext)
		report = WeeklyReport{
			ID:           NewID(),
			ScheduleSlot: scheduleSlot,
			PeriodStart:  periodStart,
			PeriodEnd:    now,
			CreatedAt:    now,
			TriggeredBy:  triggeredBy,
			Title:        title,
			FullText:     fullText,
			ShortText:    shortText,
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO weekly_reports(id,schedule_slot,period_start,period_end,created_at,triggered_by,title,full_text,short_text) VALUES(?,?,?,?,?,?,?,?,?)`,
			report.ID, report.ScheduleSlot, report.PeriodStart.Unix(), report.PeriodEnd.Unix(), report.CreatedAt.Unix(), report.TriggeredBy, report.Title, report.FullText, report.ShortText); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM weekly_reports WHERE id NOT IN (SELECT id FROM weekly_reports ORDER BY created_at DESC, id DESC LIMIT ?)`, maxWeeklyReportsRetained); err != nil {
			return err
		}
		queued, err = queueWeeklyReportDeliveries(ctx, tx, report, dbData.TimeZone)
		return err
	})
	return report, queued, err
}

func queueWeeklyReportDeliveries(ctx context.Context, tx *sql.Tx, report WeeklyReport, zone *time.Location) (int, error) {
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
	queued := 0
	notificationKey := "weekly_report/" + report.ID
	for _, c := range methods {
		facts, known := contactMethodTypeFacts(c.ContactMethodType)
		if !known || facts.SOSOnly {
			continue
		}
		reason := ""
		allowed, why, err := DeliveryAllowed(ctx, tx, c.MemberID, c.ContactMethodType, c.SendWhileUnavailableOrMuted, false, report.CreatedAt)
		if err != nil {
			return queued, err
		}
		if !allowed {
			reason = why
		}
		// Keep Title + "\n\n" + AlertMessage in Message for chat adapters so
		// fitChatMessage always preserves both the title and the trailing
		// report URL if a long week's report hits a chat length limit.
		body := report.Title + "\n\n" + report.FullText
		alertMessage := report.FullText
		switch c.ContactMethodType {
		case "email":
			body = appendNotificationParagraph(report.FullText, "Time: "+formatTeamTime(report.CreatedAt, report.CreatedAt, zone))
		case "pushover_notification":
			body = report.Title + "\n\n" + report.ShortText
			alertMessage = report.ShortText
		}
		d := Delivery{
			ID:                    NewID(),
			NotificationKey:       notificationKey,
			WeeklyReportID:        report.ID,
			ContactMethodID:       c.ID,
			ContactMethodRevision: c.Revision,
			MemberID:              c.MemberID,
			ContactMethodType:     c.ContactMethodType,
			SentTo:                c.SentTo,
			Purpose:               "weekly_report",
			Severity:              "info",
			Subject:               report.Title,
			Message:               body,
			Title:                 report.Title,
			AlertMessage:          alertMessage,
			State:                 "queued",
			CreatedAt:             report.CreatedAt,
			NextAttempt:           report.CreatedAt,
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
	return queued, nil
}

// WeeklyReports lists the newest saved weekly reports and current checks for
// the web interface.
func (a *App) WeeklyReports(ctx context.Context, p Principal) (reports []WeeklyReport, checks []WeeklyReportCheck, schedule *WeeklyReportSchedule, zone *time.Location, err error) {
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
		if sched, _, enabled, err := readAppliedWeeklyReportSchedule(ctx, tx); err != nil {
			return err
		} else if enabled {
			schedule = &sched
		}
		if checks, err = readWeeklyReportChecks(ctx, tx, now); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,schedule_slot,period_start,period_end,created_at,triggered_by,title,full_text,short_text FROM weekly_reports ORDER BY created_at DESC, id DESC LIMIT ?`, maxWeeklyReportsRetained)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r WeeklyReport
			var start, end, created int64
			if err = rows.Scan(&r.ID, &r.ScheduleSlot, &start, &end, &created, &r.TriggeredBy, &r.Title, &r.FullText, &r.ShortText); err != nil {
				return err
			}
			r.PeriodStart = deadlineTime(start)
			r.PeriodEnd = deadlineTime(end)
			r.CreatedAt = deadlineTime(created)
			reports = append(reports, r)
		}
		return rows.Err()
	})
	return reports, checks, schedule, zone, err
}

// WeeklyReportByID returns one persisted weekly report and its deliveries.
func (a *App) WeeklyReportByID(ctx context.Context, p Principal, id string) (WeeklyReport, []Delivery, error) {
	if !recordIDPattern.MatchString(id) {
		return WeeklyReport{}, nil, ErrNotFound
	}
	var report WeeklyReport
	var deliveries []Delivery
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := RequireMember(ctx, tx, p, false); err != nil {
			return err
		}
		var start, end, created int64
		err := tx.QueryRowContext(ctx, `SELECT id,schedule_slot,period_start,period_end,created_at,triggered_by,title,full_text,short_text FROM weekly_reports WHERE id=?`, id).
			Scan(&report.ID, &report.ScheduleSlot, &start, &end, &created, &report.TriggeredBy, &report.Title, &report.FullText, &report.ShortText)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		report.PeriodStart = deadlineTime(start)
		report.PeriodEnd = deadlineTime(end)
		report.CreatedAt = deadlineTime(created)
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
	return report, deliveries, err
}
