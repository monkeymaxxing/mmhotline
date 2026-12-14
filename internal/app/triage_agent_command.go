package app

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
)

func (a *App) triageAgentCommand(ctx context.Context, p Principal, action string, in TriageAgentCommandRequest, result *CommandResult) error {
	var err error
	switch action {
	case "usage":
		usage, err := a.TriageAgentUsage(ctx, p, in.Since)
		result.TriageAgentUsage = &usage
		return err
	case "show":
	case "run-software-review":
		result.TriageAgentRunID, err = a.RunSoftwareReviewNow(ctx, p)
	case "check-sign-in":
		result.TriageAgentRunID, err = a.CheckSignInNow(ctx, p, triageAgentRole)
	case "run-auto-update":
		var upd CodingAgentAutoUpdate
		upd, err = a.RunCodingAgentAutoUpdateNow(ctx, p)
		if upd.ID != "" {
			result.CodingAgentAutoUpdate = &upd
		}
	default:
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	view, err := a.TriageAgentState(ctx, p)
	if err != nil {
		return err
	}
	result.TriageAgent = &view
	return nil
}

// setupTestText is a setup test of the triage agent or the review agent, as
// the commands print it. Verbose intermediate steps are omitted on passing
// tests to keep show output concise (all steps remain in --json).
func setupTestText(run TriageAgentRun) []string {
	lines := []string{
		fmt.Sprintf("Setup test %s: %s; run state: %s; purpose: %s; coding agent: %s; credential type: %s.", run.ID, run.Status(), run.State, run.Purpose, run.CodingAgent, run.CredentialType),
		"  Coding agent session ID: " + run.CodingAgentSessionID,
		fmt.Sprintf("  Started by %s at %s.", run.StartedBy, commandTime(run.StartedAt)),
	}
	if run.EndedAt != nil {
		lines = append(lines, "  Ended at: "+commandTime(*run.EndedAt))
	}
	if run.FailureReason != "" {
		lines = append(lines, "  Failure reason: "+run.FailureReason)
	}
	if len(run.Steps) > 0 {
		if !run.Passed() {
			const maxFailureSteps = 5
			start := 0
			if len(run.Steps) > maxFailureSteps {
				start = len(run.Steps) - maxFailureSteps
				lines = append(lines, fmt.Sprintf("  [... %d earlier steps omitted; use --json for all %d steps ...]", start, len(run.Steps)))
			}
			for _, step := range run.Steps[start:] {
				lines = append(lines, fmt.Sprintf("  Step %d at %s (%s): %s", step.Sequence, commandTime(step.OccurredAt), step.Kind, indentedText(capStepText(step.Text, 8), "    ")))
			}
		} else {
			lines = append(lines, fmt.Sprintf("  Steps: %d (use --json for all steps).", len(run.Steps)))
		}
	}
	if run.Answer != "" {
		lines = append(lines, "  Answer: "+run.Answer)
	}
	if run.CostInUSDollars != nil {
		lines = append(lines, fmt.Sprintf("  Cost in US dollars: %.6f", *run.CostInUSDollars))
	}
	return append(lines, "  "+tokensText(run.InputTokens, run.CachedInputTokens, run.OutputTokens))
}

// signInCheckText is the latest sign-in check of the triage agent or the
// review agent, as the commands print it. Its steps and answer stay with
// the run: the check asks for one sentence.
func signInCheckText(run TriageAgentRun) []string {
	lines := []string{fmt.Sprintf("Latest sign-in check %s: %s; run state: %s; started by %s at %s.", run.ID, run.Status(), run.State, run.StartedBy, commandTime(run.StartedAt))}
	if run.EndedAt != nil {
		lines = append(lines, "  Ended at: "+commandTime(*run.EndedAt))
	}
	if run.FailureReason != "" {
		lines = append(lines, "  Failure reason: "+run.FailureReason)
	}
	return lines
}

// Text formats one coding-agent auto-update attempt concisely for CLI output.
func (upd CodingAgentAutoUpdate) Text() string {
	line := fmt.Sprintf("Coding agent auto-update %s (%s): %s", upd.ID, upd.Program, upd.Status)
	if upd.FromVersion != "" && upd.ToVersion != "" && upd.FromVersion != upd.ToVersion {
		line += fmt.Sprintf(" (%s -> %s)", upd.FromVersion, upd.ToVersion)
	} else if upd.FromVersion != "" {
		line += fmt.Sprintf(" (%s)", upd.FromVersion)
	}
	line += "; started at " + commandTime(upd.StartedAt)
	if upd.EndedAt != nil {
		line += "; ended at " + commandTime(*upd.EndedAt)
	}
	lines := []string{line + "."}
	if upd.Detail != "" {
		lines = append(lines, "  Detail: "+upd.Detail)
	}
	if upd.ErrorMessage != "" {
		lines = append(lines, "  Error: "+upd.ErrorMessage)
	}
	return strings.Join(lines, "\n")
}

func (view TriageAgentView) Text() string {
	var sections [][]string

	// Section 1: Status & setup
	var status []string
	status = append(status, "Status & setup:")
	if view.Setup == nil {
		status = append(status, "  Triage agent: not set up")
	} else {
		status = append(status, fmt.Sprintf("  Triage agent: %s (coding_agent %s, credential_type %s, model %s, reasoning_effort %s), set up by %s at %s.", view.Setup.Title(), view.Setup.CodingAgent, view.Setup.CredentialType, view.Setup.Model, view.Setup.ReasoningEffort, view.Setup.SetUpBy, commandTime(view.Setup.SetUpAt)))
		for _, line := range view.Setup.credentialLines() {
			status = append(status, "  "+line)
		}
	}
	status = append(status, fmt.Sprintf("  Triage agent sandbox installed: %t.", view.SandboxInstalled))
	if !view.SandboxInstalled {
		status = append(status, "  "+TriageAgentSandboxNotInstalled)
	}
	if run := view.LatestSignInCheck; run != nil {
		for _, line := range signInCheckText(*run) {
			status = append(status, "  "+line)
		}
	}
	if run := view.LatestSetupTest; run != nil {
		for _, line := range setupTestText(*run) {
			status = append(status, "  "+line)
		}
	}
	sections = append(sections, status)

	// Section 2: Network & hosts
	var network []string
	network = append(network, "Network & hosts:")
	network = append(network, "  Internet access: "+view.InternetAccess)
	for _, host := range view.ListedHosts {
		line := fmt.Sprintf("  Listed host: %s; listed because: %s.", net.JoinHostPort(host.Host, strconv.Itoa(host.Port)), host.ListedBecause)
		if host.AddedBy != "" {
			line += " Added by: " + host.AddedBy + "."
		}
		network = append(network, line)
	}
	if view.HostsFromTheSystemsRepositoryListedAt != nil {
		network = append(network, "  Inventory servers and vendor pages' hosts listed at the start of the latest run: "+displayTime(*view.HostsFromTheSystemsRepositoryListedAt)+". A server or a page removed since stays listed until the next run.")
	}
	if view.InventoryServersNotListedBecause != "" {
		network = append(network, "  At the start of the latest run, MMHotline could not list every inventory server: "+view.InventoryServersNotListedBecause)
	}
	if view.VendorPageHostsNotListedBecause != "" {
		network = append(network, "  At the start of the latest run, MMHotline could not list the host of every vendor page in "+vendorPagesFile+": "+view.VendorPageHostsNotListedBecause)
	}
	if len(view.RecentConnections) > 0 {
		allowed := 0
		var refused []TriageAgentProxyConnection
		for _, conn := range view.RecentConnections {
			if conn.Decision == "allowed" {
				allowed++
			} else {
				refused = append(refused, conn)
			}
		}
		network = append(network, fmt.Sprintf("  Recent proxy connections: %d allowed, %d refused (use --json for all %d).", allowed, len(refused), len(view.RecentConnections)))
		const maxRefusedShown = 5
		for idx, connection := range refused {
			if idx == maxRefusedShown {
				network = append(network, fmt.Sprintf("    [... %d more refused connections; use --json to inspect all ...]", len(refused)-maxRefusedShown))
				break
			}
			target := net.JoinHostPort(connection.Host, strconv.Itoa(connection.Port))
			if connection.Address != "" {
				target += " at address " + connection.Address
			}
			network = append(network, fmt.Sprintf("    Refused connection %d for run %s at %s to %s: %s", connection.ID, connection.RunID, commandTime(connection.StartedAt), target, connection.RefusalReason))
		}
	}
	sections = append(sections, network)

	// Section 3: Limits
	if view.RunLimit != nil {
		sections = append(sections, []string{
			"Limits:",
			"  " + view.RunLimit.Text(),
		})
	}

	// Section 4: Reviews & auto-update
	var reviews []string
	reviews = append(reviews, "Reviews & auto-update:")
	scheduled := "  Scheduled software review: " + view.SoftwareReviewIntervalHours.Text()
	if view.SoftwareReviewIntervalChangedAt != nil {
		scheduled += fmt.Sprintf("; set by %s at %s", view.SoftwareReviewIntervalChangedBy, commandTime(*view.SoftwareReviewIntervalChangedAt))
	}
	reviews = append(reviews, scheduled+".")
	switch {
	case view.ScheduledSoftwareReviewIsOff():
		reviews = append(reviews, "  A software review runs only when an administrator runs sudo mmhotline triage-agent run-software-review.")
	case view.NextSoftwareReviewDueAt == nil:
		reviews = append(reviews, "  Next scheduled software review due: at once.")
	default:
		reviews = append(reviews, "  Next scheduled software review due at: "+commandTime(*view.NextSoftwareReviewDueAt))
	}
	if skipped := view.SoftwareReviewSkippedForTheRunLimitAt; skipped != nil {
		reviews = append(reviews, "  Scheduled software review skipped at "+commandTime(*skipped)+": the triage agent's run limit had been reached.")
	}
	if review := view.LatestSoftwareReview; review != nil {
		reviews = append(reviews, fmt.Sprintf("  Latest software review %s: %s; started by %s at %s.", review.RunID, review.State, review.StartedBy, commandTime(review.StartedAt)))
		if review.EndedAt != nil {
			reviews = append(reviews, "    Ended at: "+commandTime(*review.EndedAt))
		}
		if review.FailureReason != "" {
			reviews = append(reviews, "    Failure reason: "+review.FailureReason)
		}
		counts := review.ReportCountsByAlertSeverity
		reviews = append(reviews, fmt.Sprintf("    Reports: %d at sos, %d at warn, %d at info. Usage: %s", counts.SOS, counts.Warn, counts.Info, review.UsageText()))
	}
	if review := view.LatestCommitReview; review != nil {
		reviews = append(reviews, fmt.Sprintf("  Latest commit review %s: %s; started by %s at %s.", review.RunID, review.State, review.StartedBy, commandTime(review.StartedAt)))
		if review.FailureReason != "" {
			reviews = append(reviews, "    Failure reason: "+review.FailureReason)
		}
		reviews = append(reviews, "    Usage: "+review.UsageText())
	}
	if view.AutoUpdateCodingAgent != nil {
		reviews = append(reviews, "  "+view.AutoUpdateCodingAgent.Description()+".")
	}
	if upd := view.LatestAutoUpdate; upd != nil {
		for _, line := range strings.Split(upd.Text(), "\n") {
			reviews = append(reviews, "  "+line)
		}
	}
	sections = append(sections, reviews)

	var out []string
	for idx, sec := range sections {
		if idx > 0 {
			out = append(out, "")
		}
		out = append(out, sec...)
	}
	return strings.Join(out, "\n")
}
