package app

import (
	"context"
	"fmt"
)

// WeeklyReportCommandRequest is the input of the weekly-report command group.
type WeeklyReportCommandRequest struct {
	CheckID           string `json:"check_id,omitempty"`
	Label             string `json:"label,omitempty"`
	Status            string `json:"status,omitempty"`
	Summary           string `json:"summary,omitempty"`
	ExpectedEveryDays *int   `json:"expected_every_days,omitempty"`
	FactsOnly         bool   `json:"facts_only,omitempty"`
}

// CommandWeeklyReportResult is returned by weekly-report preview and send-now.
type CommandWeeklyReportResult struct {
	WeeklyReport   WeeklyReport `json:"weekly_report"`
	QueuedCount    int          `json:"queued_deliveries"`
	WeeklyReportID string       `json:"weekly_report_id,omitempty"`
	URL            string       `json:"weekly_report_url,omitempty"`
}

func (a *App) weeklyReportCommand(ctx context.Context, p Principal, action string, request WeeklyReportCommandRequest, result *CommandResult) error {
	switch action {
	case "record":
		check, err := a.RecordWeeklyReportCheck(ctx, p, WeeklyReportCheckInput{
			CheckID:           request.CheckID,
			Label:             request.Label,
			Status:            request.Status,
			Summary:           request.Summary,
			ExpectedEveryDays: request.ExpectedEveryDays,
		})
		if err != nil {
			return err
		}
		result.WeeklyReportCheck = &check
		result.Message = fmt.Sprintf("Recorded weekly report check %s (%s).", check.CheckID, check.Status)
		return nil
	case "remove-check":
		if err := a.RemoveWeeklyReportCheck(ctx, p, request.CheckID); err != nil {
			return err
		}
		result.Message = fmt.Sprintf("Removed weekly report check %s.", request.CheckID)
		return nil
	case "preview":
		report, err := a.PreviewWeeklyReport(ctx, p, request.FactsOnly)
		if err != nil {
			return err
		}
		result.WeeklyReport = &CommandWeeklyReportResult{
			WeeklyReport: report,
			URL:          weeklyReportPageLink(a.WebURL, "/weekly-reports"),
		}
		result.Message = "Previewed weekly report (nothing saved or sent)."
		return nil
	case "send-now":
		report, queued, err := a.SendWeeklyReportNow(ctx, p, request.FactsOnly)
		if err != nil {
			return err
		}
		result.WeeklyReport = &CommandWeeklyReportResult{
			WeeklyReport:   report,
			QueuedCount:    queued,
			WeeklyReportID: report.ID,
			URL:            weeklyReportPageLink(a.WebURL, "/weekly-reports/"+report.ID),
		}
		result.Message = fmt.Sprintf("Weekly report saved and queued for %s.", countedNoun(queued, "contact method", "contact methods"))
		return nil
	default:
		return ErrNotFound
	}
}
