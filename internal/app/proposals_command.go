package app

import (
	"context"
	"fmt"
)

// ProposalsCommandRequest is the input of the proposals command group.
type ProposalsCommandRequest struct {
	ProposalID string `json:"proposal_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// CommandProposalsPrepareResult is returned by proposals prepare.
type CommandProposalsPrepareResult struct {
	CreatedCount int    `json:"created_count"`
	RunID        string `json:"run_id,omitempty"`
}

func (a *App) proposalsCommand(ctx context.Context, p Principal, action string, request ProposalsCommandRequest, result *CommandResult) error {
	switch action {
	case "list":
		open, decided, err := a.Proposals(ctx, p)
		if err != nil {
			return err
		}
		if open == nil {
			open = []AgentProposal{}
		}
		if decided == nil {
			decided = []AgentProposal{}
		}
		result.OpenProposals = open
		result.DecidedProposals = decided
		result.Message = fmt.Sprintf("%s open, %s recent.", countedNoun(len(open), "proposal", "proposals"), countedNoun(len(decided), "proposal", "proposals"))
		return nil
	case "show":
		prop, err := a.ProposalByID(ctx, p, request.ProposalID)
		if err != nil {
			return err
		}
		result.Proposal = &prop
		result.Message = prop.Title
		return nil
	case "approve":
		prop, err := a.ApproveProposal(ctx, p, request.ProposalID)
		if err != nil {
			return err
		}
		result.Proposal = &prop
		result.Message = fmt.Sprintf("Approved proposal %s (%s). MMHotline is applying it now.", prop.ID, prop.Title)
		return nil
	case "dismiss":
		prop, err := a.DismissProposal(ctx, p, request.ProposalID, request.Reason)
		if err != nil {
			return err
		}
		result.Proposal = &prop
		result.Message = fmt.Sprintf("Dismissed proposal %s (%s).", prop.ID, prop.Title)
		return nil
	case "prepare":
		created, runID, err := a.PrepareProposalsForSummary(ctx, p.UnixUser)
		if err != nil {
			return err
		}
		result.ProposalsPrepare = &CommandProposalsPrepareResult{
			CreatedCount: created,
			RunID:        runID,
		}
		if runID == "" {
			result.Message = "No unproposed actionable items to prepare."
		} else {
			result.Message = fmt.Sprintf("Prepared %s in run %s.", countedNoun(created, "proposal", "proposals"), runID)
		}
		return nil
	default:
		return ErrNotFound
	}
}
