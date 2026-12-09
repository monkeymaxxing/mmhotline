package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"mmhotline/internal/actionkinds"
	"mmhotline/internal/triageagent"
)

// A review webhook is a vendor-neutral HTTPS endpoint that reviews playbooks
// the triage agent asks to run before the rules for running the agent's
// playbooks apply: docs/changing-mmhotline/design/triage-agent.md#review-webhook.
// It is mutually exclusive with review_agent and strictly fail-closed: only
// HTTP 200 with {"decision":"approve"} allows the playbook to proceed without
// a person. Any refusal follows the same refusal-round flow as review_agent,
// and any network error, timeout, malformed answer, or oversized payload sends
// the request straight to a person.

const (
	reviewWebhookCodingAgentLabel = "review_webhook"
	reviewWebhookCredentialLabel  = "bearer_token"

	reviewWebhookDefaultTimeoutSeconds = 15
	reviewWebhookMinimumTimeoutSeconds = 5
	reviewWebhookMaximumTimeoutSeconds = 60

	reviewWebhookMaximumCustomRules    = 20
	reviewWebhookMaximumCustomRuleLen  = 500
	reviewWebhookMaximumResponseBytes  = 64 << 10
	reviewWebhookMaximumFailedChecks   = 20
	reviewWebhookMaximumCheckNameRunes = 100
)

const reviewWebhookSchema = `
CREATE TABLE review_webhook_setup (
 id INTEGER PRIMARY KEY CHECK(id=1),
 url TEXT NOT NULL,
 bearer_token TEXT NOT NULL,
 custom_rules_json TEXT NOT NULL,
 timeout_seconds INTEGER NOT NULL,
 set_up_at INTEGER NOT NULL,
 set_up_by TEXT NOT NULL
);
`

// reviewSettingsPartValue is the fingerprinted value of the combined
// review_agent, review_webhook settings part.
type reviewSettingsPartValue struct {
	ReviewAgent   *SettingsCodingAgent
	ReviewWebhook *SettingsReviewWebhook
}

// addReviewWebhookSetup is database format 7: adds review_webhook_setup for
// the optional vendor-neutral playbook review webhook and seeds the combined
// review_agent, review_webhook part row in settings_file_parts from any
// previously applied review_agent row so unchanged installations are not
// retested on upgrade (A30). The earlier review_agent row is kept intact.
func addReviewWebhookSetup(tx *sql.Tx) error {
	if _, err := tx.Exec(reviewWebhookSchema); err != nil {
		return err
	}
	var appliedFingerprint, appliedValues, failureReason, notes string
	var appliedAt, failedAt int64
	err := tx.QueryRow(`SELECT applied_fingerprint,applied_at,applied_values,failure_reason,failed_at,notes FROM settings_file_parts WHERE part='review_agent'`).Scan(
		&appliedFingerprint, &appliedAt, &appliedValues, &failureReason, &failedAt, &notes,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	newFingerprint := ""
	if appliedAt > 0 {
		var agent SettingsCodingAgent
		err := tx.QueryRow(`SELECT coding_agent,credential_type,credential,credential_expires_on,model,reasoning_effort FROM review_agent_setup WHERE id=1`).Scan(
			&agent.CodingAgent, &agent.CredentialType, &agent.Credential, &agent.CredentialExpiresOn, &agent.Model, &agent.ReasoningEffort,
		)
		var val reviewSettingsPartValue
		switch {
		case err == nil:
			val.ReviewAgent = &agent
		case errors.Is(err, sql.ErrNoRows):
			// review_agent was omitted when applied.
		default:
			return err
		}
		if newFingerprint, err = settingsFingerprint(val); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`INSERT OR IGNORE INTO settings_file_parts(part,applied_fingerprint,applied_at,applied_values,failure_reason,failed_at,notes) VALUES(?,?,?,?,?,?,?)`,
		reviewSetupPartName, newFingerprint, appliedAt, appliedValues, failureReason, failedAt, notes)
	return err
}

// ReviewWebhookSetup is the saved review webhook setup shown to
// administrators. The bearer token is never included.
type ReviewWebhookSetup struct {
	URL            string    `json:"url"`
	CustomRules    []string  `json:"custom_rules"`
	TimeoutSeconds int       `json:"timeout_seconds"`
	SetUpAt        time.Time `json:"set_up_at"`
	SetUpBy        string    `json:"set_up_by"`
}

// reviewWebhookConfig holds the saved setup including the bearer token used
// only when sending requests to the review webhook.
type reviewWebhookConfig struct {
	ReviewWebhookSetup
	BearerToken string
}

// SettingsReviewWebhook is the optional review_webhook section of the
// settings file.
type SettingsReviewWebhook struct {
	URL            string   `yaml:"url"`
	BearerToken    string   `yaml:"bearer_token" settings:"secret"`
	CustomRules    []string `yaml:"custom_rules" settings:"optional"`
	TimeoutSeconds int      `yaml:"timeout_seconds" settings:"optional"`
}

func (s SettingsReviewWebhook) effectiveTimeoutSeconds() int {
	if s.TimeoutSeconds == 0 {
		return reviewWebhookDefaultTimeoutSeconds
	}
	return s.TimeoutSeconds
}

func (s SettingsReviewWebhook) normalizedCustomRules() []string {
	rules := make([]string, 0, len(s.CustomRules))
	for _, r := range s.CustomRules {
		rules = append(rules, strings.TrimSpace(r))
	}
	return rules
}

func checkReviewWebhookSettings(w SettingsReviewWebhook, problems *settingsProblems) {
	rawURL := strings.TrimSpace(w.URL)
	u, err := url.Parse(rawURL)
	switch {
	case err != nil || len(rawURL) > 2048 || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "":
		problems.add("review_webhook.url", "must be a full https:// URL without user info or a # fragment, at most 2048 characters")
	case u.Scheme != "https":
		problems.add("review_webhook.url", "must start with https://")
	default:
		if ip, err := netip.ParseAddr(strings.Trim(u.Hostname(), "[]")); err == nil && !publicInternetAddress(ip) {
			problems.add("review_webhook.url", "must be a public internet address")
		}
	}

	token := strings.TrimSpace(w.BearerToken)
	switch {
	case token == "":
		problems.add("review_webhook.bearer_token", "is required: set a bearer token so strangers cannot call your review webhook")
	case len(token) > 1024 || strings.IndexFunc(token, func(r rune) bool { return r > unicode.MaxASCII || unicode.IsControl(r) || r == ' ' }) >= 0:
		problems.add("review_webhook.bearer_token", "must be at most 1024 printable ASCII characters without spaces")
	}

	if len(w.CustomRules) > reviewWebhookMaximumCustomRules {
		problems.add("review_webhook.custom_rules", fmt.Sprintf("may list at most %d rules", reviewWebhookMaximumCustomRules))
	}
	for i, rule := range w.CustomRules {
		trimmed := strings.TrimSpace(rule)
		switch {
		case trimmed == "":
			problems.add(fmt.Sprintf("review_webhook.custom_rules[%d]", i), "must not be empty")
		case utf8.RuneCountInString(trimmed) > reviewWebhookMaximumCustomRuleLen:
			problems.add(fmt.Sprintf("review_webhook.custom_rules[%d]", i), fmt.Sprintf("must be at most %d characters", reviewWebhookMaximumCustomRuleLen))
		}
	}

	if w.TimeoutSeconds != 0 && (w.TimeoutSeconds < reviewWebhookMinimumTimeoutSeconds || w.TimeoutSeconds > reviewWebhookMaximumTimeoutSeconds) {
		problems.add("review_webhook.timeout_seconds", fmt.Sprintf("must be a whole number of seconds from %d to %d (or left out for the default %d seconds)", reviewWebhookMinimumTimeoutSeconds, reviewWebhookMaximumTimeoutSeconds, reviewWebhookDefaultTimeoutSeconds))
	}
}

// sanitizeReviewWebhookText removes the saved bearer token (raw and
// URL-escaped) from any text returned by or diagnosed about the webhook before
// truncation, storage, or display.
func sanitizeReviewWebhookText(text, bearerToken string) string {
	if bearerToken == "" || text == "" {
		return text
	}
	out := strings.ReplaceAll(text, bearerToken, "[credential removed]")
	if escaped := url.QueryEscape(bearerToken); escaped != "" && escaped != bearerToken {
		out = strings.ReplaceAll(out, escaped, "[credential removed]")
	}
	return out
}

func reviewWebhookSetupTx(ctx context.Context, tx *sql.Tx) (*reviewWebhookConfig, error) {
	var cfg reviewWebhookConfig
	var rulesJSON string
	var setUpAt int64
	err := tx.QueryRowContext(ctx, `SELECT url,bearer_token,custom_rules_json,timeout_seconds,set_up_at,set_up_by FROM review_webhook_setup WHERE id=1`).Scan(
		&cfg.URL, &cfg.BearerToken, &rulesJSON, &cfg.TimeoutSeconds, &setUpAt, &cfg.SetUpBy,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(rulesJSON), &cfg.CustomRules); err != nil {
		return nil, err
	}
	if cfg.CustomRules == nil {
		cfg.CustomRules = []string{}
	}
	cfg.SetUpAt = time.Unix(setUpAt, 0).UTC()
	return &cfg, nil
}

func saveReviewWebhookSetup(tx *sql.Tx, w SettingsReviewWebhook, now int64, setUpBy string) error {
	rulesJSON, err := json.Marshal(w.normalizedCustomRules())
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO review_webhook_setup(id,url,bearer_token,custom_rules_json,timeout_seconds,set_up_at,set_up_by)
 VALUES(1,?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET url=excluded.url,bearer_token=excluded.bearer_token,custom_rules_json=excluded.custom_rules_json,timeout_seconds=excluded.timeout_seconds,set_up_at=excluded.set_up_at,set_up_by=excluded.set_up_by`,
		strings.TrimSpace(w.URL), strings.TrimSpace(w.BearerToken), string(rulesJSON), w.effectiveTimeoutSeconds(), now, setUpBy)
	return err
}

// savedReviewer reads both review_agent_setup and review_webhook_setup in one
// database transaction so switching reviewers cannot create a window where
// neither reviewer is seen.
func (a *App) savedReviewer(ctx context.Context) (agent triageagent.Request, hasAgent bool, webhook *reviewWebhookConfig, err error) {
	err = a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT coding_agent,credential_type,credential,model,reasoning_effort FROM review_agent_setup WHERE id=1`).Scan(
			&agent.CodingAgent, &agent.CredentialType, &agent.Credential, &agent.Model, &agent.ReasoningEffort,
		); err == nil {
			hasAgent = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		webhook, err = reviewWebhookSetupTx(ctx, tx)
		return err
	})
	return agent, hasAgent, webhook, err
}

func (a *App) reviewWebhookClient(timeout time.Duration) *http.Client {
	if a.reviewWebhookHTTPClient != nil {
		return a.reviewWebhookHTTPClient(timeout)
	}
	return publicInternetClient(false, timeout)
}

// postReviewWebhook sends payload as JSON to rawURL with a single request
// context deadline covering connect, TLS, headers, and the bounded body read.
// Never returns raw response bodies in errors.
func (a *App) postReviewWebhook(ctx context.Context, rawURL, bearerToken string, timeout time.Duration, payload []byte) (statusCode int, body []byte, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, rawURL, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, errors.New("the review webhook URL is invalid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "MMHotline review webhook")
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := a.reviewWebhookClient(timeout).Do(req)
	if err != nil {
		if errors.Is(err, errAddressNotPublic) {
			return 0, nil, errors.New("the review webhook address is not a public internet address")
		}
		if reqCtx.Err() != nil {
			if ctx.Err() != nil {
				return 0, nil, errors.New("the triage agent's run ended during the webhook review")
			}
			return 0, nil, fmt.Errorf("no complete answer from the review webhook within %d seconds", int(timeout/time.Second))
		}
		return 0, nil, errors.New("could not reach the review webhook")
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, reviewWebhookMaximumResponseBytes+1)
	data, readErr := io.ReadAll(limited)
	if readErr != nil {
		if reqCtx.Err() != nil && ctx.Err() == nil {
			return resp.StatusCode, nil, fmt.Errorf("no complete answer from the review webhook within %d seconds", int(timeout/time.Second))
		}
		return resp.StatusCode, nil, errors.New("the review webhook connection broke while reading the answer")
	}
	if len(data) > reviewWebhookMaximumResponseBytes {
		return resp.StatusCode, nil, fmt.Errorf("the review webhook answer exceeded %d KiB", reviewWebhookMaximumResponseBytes>>10)
	}
	return resp.StatusCode, data, nil
}

// testReviewWebhook runs the setup test against the webhook before saving it.
func (a *App) testReviewWebhook(ctx context.Context, w SettingsReviewWebhook) error {
	rawURL := strings.TrimSpace(w.URL)
	token := strings.TrimSpace(w.BearerToken)
	timeout := time.Duration(w.effectiveTimeoutSeconds()) * time.Second
	payload := []byte(`{"kind":"setup_test"}`)
	status, body, err := a.postReviewWebhook(ctx, rawURL, token, timeout, payload)
	if err != nil {
		return fmt.Errorf("%w: the review webhook's setup test failed: %s", errSettingsPartRefused, sanitizeReviewWebhookText(err.Error(), token))
	}
	if status != http.StatusOK {
		return fmt.Errorf("%w: the review webhook's setup test failed: expected HTTP 200, received HTTP %d", errSettingsPartRefused, status)
	}
	var parsed struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || !parsed.OK {
		return fmt.Errorf("%w: the review webhook's setup test failed: expected JSON {\"ok\":true}", errSettingsPartRefused)
	}
	return nil
}

// applyReviewSettings applies review_agent and review_webhook as one atomic
// part so switching from one reviewer to the other never removes the existing
// reviewer until the replacement's setup test passes.
func (a *App) applyReviewSettings(ctx context.Context, agent *SettingsCodingAgent, webhook *SettingsReviewWebhook) error {
	switch {
	case agent == nil && webhook == nil:
		return a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM review_agent_setup`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM review_webhook_setup`)
			return err
		})
	case agent != nil:
		// Passing setup test saves review_agent_setup and deletes
		// review_webhook_setup in one transaction (triage_agent_runs.go).
		return a.applyCodingAgentSettings(ctx, reviewAgentRole, agent)
	default:
		if err := a.testReviewWebhook(ctx, *webhook); err != nil {
			return err
		}
		now := a.Now().UTC().Unix()
		setUpBy := a.settingsPrincipalName()
		return a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
			if err := saveReviewWebhookSetup(tx, *webhook, now, setUpBy); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM review_agent_setup`)
			return err
		})
	}
}

type reviewWebhookNodeTask struct {
	Path       string                      `json:"path"`
	Node       string                      `json:"node"`
	Module     string                      `json:"module"`
	ModuleKind string                      `json:"module_kind,omitempty"`
	Status     string                      `json:"status"`
	ActionKind string                      `json:"action_kind"`
	Arguments  []reviewWebhookTaskArgument `json:"arguments,omitempty"`
}

type reviewWebhookTaskArgument struct {
	Field  string `json:"field"`
	Status string `json:"status"`
	Value  any    `json:"value,omitempty"`
}

type reviewWebhookEarlierRefusal struct {
	Playbook  string `json:"playbook"`
	Inventory string `json:"inventory"`
	CommitID  string `json:"commit_id"`
	Reason    string `json:"reason"`
}

type reviewWebhookPlaybookPayload struct {
	Kind              string                        `json:"kind"`
	CurrentUTCTime    string                        `json:"current_utc_time"`
	Playbook          string                        `json:"playbook"`
	Inventory         string                        `json:"inventory"`
	CommitID          string                        `json:"commit_id"`
	Diagnosis         string                        `json:"diagnosis"`
	PlaybookText      string                        `json:"playbook_text"`
	ProjectFilesText  string                        `json:"project_files_text,omitempty"`
	NodeTasks         []reviewWebhookNodeTask       `json:"node_tasks"`
	ActionKinds       []string                      `json:"action_kinds"`
	UnrecognizedTasks []string                      `json:"unrecognized_tasks,omitempty"`
	TeamCustomRules   []string                      `json:"team_custom_rules"`
	EarlierRefusals   []reviewWebhookEarlierRefusal `json:"earlier_refusals,omitempty"`
}

func buildReviewWebhookPayload(now time.Time, request TriageAgentPlaybookRunRequest, commitID, playbookText, projectFilesText, diagnosis string, earlierRefusals []refusedVersion, recognition actionkinds.Recognition, customRules []string) ([]byte, bool) {
	tasks := make([]reviewWebhookNodeTask, 0, len(recognition.Tasks))
	for _, task := range recognition.Tasks {
		args := make([]reviewWebhookTaskArgument, 0, len(task.Arguments))
		for _, arg := range task.Arguments {
			args = append(args, reviewWebhookTaskArgument{
				Field:  arg.Field,
				Status: arg.Status,
				Value:  arg.Value,
			})
		}
		tasks = append(tasks, reviewWebhookNodeTask{
			Path:       task.Path,
			Node:       task.Node,
			Module:     task.Action,
			ModuleKind: task.ModuleKind,
			Status:     task.Status,
			ActionKind: string(task.Kind()),
			Arguments:  args,
		})
	}
	kinds := make([]string, 0, len(recognition.Kinds))
	for _, kind := range recognition.Kinds {
		kinds = append(kinds, string(kind))
	}
	unrecognized := make([]string, 0, len(recognition.UnrecognizedTasks))
	for _, task := range recognition.UnrecognizedTasks {
		unrecognized = append(unrecognized, task.Path)
	}
	refusals := make([]reviewWebhookEarlierRefusal, 0, len(earlierRefusals))
	for _, v := range earlierRefusals {
		refusals = append(refusals, reviewWebhookEarlierRefusal{
			Playbook:  v.Playbook,
			Inventory: v.Inventory,
			CommitID:  v.CommitID,
			Reason:    v.Reason,
		})
	}
	rules := customRules
	if rules == nil {
		rules = []string{}
	}
	payload := reviewWebhookPlaybookPayload{
		Kind:              "playbook_review",
		CurrentUTCTime:    now.UTC().Format(time.RFC3339),
		Playbook:          request.Playbook,
		Inventory:         request.Inventory,
		CommitID:          commitID,
		Diagnosis:         diagnosis,
		PlaybookText:      playbookText,
		ProjectFilesText:  projectFilesText,
		NodeTasks:         tasks,
		ActionKinds:       kinds,
		UnrecognizedTasks: unrecognized,
		TeamCustomRules:   rules,
		EarlierRefusals:   refusals,
	}
	encoded, err := json.Marshal(payload)
	if err != nil || len(encoded) > maximumReviewPromptBytes {
		return nil, false
	}
	return encoded, true
}

// reviewPlaybookWithWebhook calls the configured review webhook and parses its
// answer strictly fail-closed.
func (a *App) reviewPlaybookWithWebhook(ctx context.Context, cfg reviewWebhookConfig, request TriageAgentPlaybookRunRequest, commitID, playbookText, projectFilesText, diagnosis string, earlierRefusals []refusedVersion, recognition actionkinds.Recognition) playbookReview {
	startedAt := a.Now().UTC()
	review := playbookReview{
		agent:     triageagent.Request{CodingAgent: reviewWebhookCodingAgentLabel, CredentialType: reviewWebhookCredentialLabel},
		startedAt: startedAt,
	}
	couldNotReview := func(reason string) playbookReview {
		review.outcome = reviewCouldNotReview
		review.reason = cutReviewReason(sanitizeReviewWebhookText(reason, cfg.BearerToken))
		review.endedAt = a.Now().UTC()
		return review
	}
	if ctx.Err() != nil {
		return couldNotReview("The triage agent's run ended before the webhook review started.")
	}
	payload, fits := buildReviewWebhookPayload(startedAt, request, commitID, playbookText, projectFilesText, diagnosis, earlierRefusals, recognition, cfg.CustomRules)
	if !fits {
		return couldNotReview(fmt.Sprintf("The playbook, its list of tasks, the diagnosis, and the earlier reasons are longer than the %d KiB a review request holds.", maximumReviewPromptBytes>>10))
	}
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = reviewWebhookDefaultTimeoutSeconds * time.Second
	}
	status, body, err := a.postReviewWebhook(ctx, cfg.URL, cfg.BearerToken, timeout, payload)
	if err != nil {
		return couldNotReview(err.Error())
	}
	if status != http.StatusOK {
		return couldNotReview(fmt.Sprintf("The review webhook answered HTTP %d instead of HTTP 200.", status))
	}
	var resp struct {
		Decision     string   `json:"decision"`
		Reason       string   `json:"reason"`
		FailedChecks []string `json:"failed_checks"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return couldNotReview("The review webhook returned invalid JSON.")
	}
	decision := strings.TrimSpace(resp.Decision)
	reason := strings.TrimSpace(sanitizeReviewWebhookText(resp.Reason, cfg.BearerToken))
	switch decision {
	case "approve":
		if reason == "" {
			reason = "Approved by the review webhook."
		}
		review.outcome = reviewApproved
		review.reason = cutReviewReason(reason)
		review.endedAt = a.Now().UTC()
		return review
	case "refuse":
		var checks []string
		for _, c := range resp.FailedChecks {
			if len(checks) >= reviewWebhookMaximumFailedChecks {
				break
			}
			clean := strings.TrimSpace(sanitizeReviewWebhookText(c, cfg.BearerToken))
			if clean == "" {
				continue
			}
			if runes := []rune(clean); len(runes) > reviewWebhookMaximumCheckNameRunes {
				clean = string(runes[:reviewWebhookMaximumCheckNameRunes-1]) + "…"
			}
			checks = append(checks, clean)
		}
		switch {
		case reason == "" && len(checks) > 0:
			reason = "Failed checks: " + strings.Join(checks, ", ") + "."
		case reason == "":
			reason = "The review webhook refused the playbook without giving a reason."
		case len(checks) > 0 && !strings.Contains(reason, checks[0]):
			reason = reason + " (Failed checks: " + strings.Join(checks, ", ") + ".)"
		}
		review.outcome = reviewRefused
		review.reason = cutReviewReason(reason)
		review.endedAt = a.Now().UTC()
		return review
	default:
		return couldNotReview("The review webhook answer must set \"decision\" to \"approve\" or \"refuse\".")
	}
}
