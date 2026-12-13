package app

import (
	"context"
	"fmt"
)

// SystemSummaryCommandRequest is the input of the system-summary command group.
type SystemSummaryCommandRequest struct {
	CheckID           string `json:"check_id,omitempty"`
	Label             string `json:"label,omitempty"`
	Status            string `json:"status,omitempty"`
	Summary           string `json:"summary,omitempty"`
	ExpectedEveryDays *int   `json:"expected_every_days,omitempty"`
	FactsOnly         bool   `json:"facts_only,omitempty"`
}

// CommandSystemSummaryResult is returned by system-summary preview and send-now.
type CommandSystemSummaryResult struct {
	SystemSummary   SystemSummary `json:"system_summary"`
	QueuedCount     int           `json:"queued_deliveries"`
	SystemSummaryID string        `json:"system_summary_id,omitempty"`
	URL             string        `json:"system_summary_url,omitempty"`
}

func (a *App) systemSummaryCommand(ctx context.Context, p Principal, action string, request SystemSummaryCommandRequest, result *CommandResult) error {
	switch action {
	case "record":
		check, err := a.RecordSystemSummaryCheck(ctx, p, SystemSummaryCheckInput{
			CheckID:           request.CheckID,
			Label:             request.Label,
			Status:            request.Status,
			Summary:           request.Summary,
			ExpectedEveryDays: request.ExpectedEveryDays,
		})
		if err != nil {
			return err
		}
		result.SystemSummaryCheck = &check
		result.Message = fmt.Sprintf("Recorded system summary check %s (%s).", check.CheckID, check.Status)
		return nil
	case "remove-check":
		if err := a.RemoveSystemSummaryCheck(ctx, p, request.CheckID); err != nil {
			return err
		}
		result.Message = fmt.Sprintf("Removed system summary check %s.", request.CheckID)
		return nil
	case "preview":
		summary, err := a.PreviewSystemSummary(ctx, p, request.FactsOnly)
		if err != nil {
			return err
		}
		result.SystemSummary = &CommandSystemSummaryResult{
			SystemSummary: summary,
			URL:           systemSummaryPageLink(a.WebURL, "/summaries"),
		}
		result.Message = "Previewed system summary (nothing saved or sent)."
		return nil
	case "send-now":
		summary, queued, err := a.SendSystemSummaryNow(ctx, p, request.FactsOnly)
		if err != nil {
			return err
		}
		result.SystemSummary = &CommandSystemSummaryResult{
			SystemSummary:   summary,
			QueuedCount:     queued,
			SystemSummaryID: summary.ID,
			URL:             systemSummaryPageLink(a.WebURL, "/summaries/"+summary.ID),
		}
		result.Message = fmt.Sprintf("System summary saved and queued for %s.", countedNoun(queued, "contact method", "contact methods"))
		return nil
	default:
		return ErrNotFound
	}
}
