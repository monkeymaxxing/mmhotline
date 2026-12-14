package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mmhotline/internal/triageagent"
)

func testReviewWebhookClientFor(server *httptest.Server) func(timeout time.Duration) *http.Client {
	targetAddr := server.Listener.Addr().String()
	return func(timeout time.Duration) *http.Client {
		return &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: timeout}).DialContext(ctx, network, targetAddr)
				},
				TLSClientConfig:       server.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
				ResponseHeaderTimeout: timeout,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
}

func TestReviewWebhookSettingsValidation(t *testing.T) {
	t.Parallel()
	base := withoutSection(t, exampleSettingsYAML, "review_agent")
	withWebhook := func(block string) string {
		return base + "\n" + block + "\n"
	}

	valid := withWebhook(`review_webhook:
  url: https://guardrail.example.com/review-playbook
  bearer_token: rw-secret-token-123
  custom_rules:
    - Do not restart web containers between 18:00 and 22:00 UTC unless the site is down.
  timeout_seconds: 15`)
	if _, problems := ReadSettingsFile(writeSettingsFile(t, valid), nil); len(problems) != 0 {
		t.Fatalf("valid review_webhook refused: %q", problemTexts(problems))
	}

	// Mutual exclusion: review_agent and review_webhook together are refused.
	both := exampleSettingsYAML + "\nreview_webhook:\n  url: https://guardrail.example.com/review-playbook\n  bearer_token: rw-secret\n"
	_, problems := ReadSettingsFile(writeSettingsFile(t, both), nil)
	if joined := strings.Join(problemTexts(problems), "\n"); !strings.Contains(joined, "set either review_agent or review_webhook, not both") {
		t.Fatalf("both reviewers should be refused: problems=%q", joined)
	}

	for _, tc := range []struct {
		name  string
		block string
		want  string
	}{
		{
			name:  "plain http url",
			block: "review_webhook:\n  url: http://guardrail.example.com/review\n  bearer_token: tok",
			want:  "must start with https://",
		},
		{
			name:  "loopback ip url",
			block: "review_webhook:\n  url: https://127.0.0.1/review\n  bearer_token: tok",
			want:  "must be a public internet address",
		},
		{
			name:  "metadata ip url",
			block: "review_webhook:\n  url: https://169.254.169.254/latest\n  bearer_token: tok",
			want:  "must be a public internet address",
		},
		{
			name:  "empty bearer token",
			block: "review_webhook:\n  url: https://guardrail.example.com/review\n  bearer_token: \"\"",
			want:  "is required",
		},
		{
			name:  "bearer token with space",
			block: "review_webhook:\n  url: https://guardrail.example.com/review\n  bearer_token: \"bad token\"",
			want:  "printable ASCII characters without spaces",
		},
		{
			name:  "empty custom rule",
			block: "review_webhook:\n  url: https://guardrail.example.com/review\n  bearer_token: tok\n  custom_rules:\n    - \"   \"",
			want:  "must not be empty",
		},
		{
			name:  "timeout too short",
			block: "review_webhook:\n  url: https://guardrail.example.com/review\n  bearer_token: tok\n  timeout_seconds: 4",
			want:  "must be a whole number of seconds from 5 to 60",
		},
		{
			name:  "timeout too long",
			block: "review_webhook:\n  url: https://guardrail.example.com/review\n  bearer_token: tok\n  timeout_seconds: 61",
			want:  "must be a whole number of seconds from 5 to 60",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, problems := ReadSettingsFile(writeSettingsFile(t, withWebhook(tc.block)), nil)
			if joined := strings.Join(problemTexts(problems), "\n"); !strings.Contains(joined, tc.want) {
				t.Fatalf("got problems %q, want %q", joined, tc.want)
			}
		})
	}
}

// TestReviewWebhookAtomicSwitchAndSetupTest verifies that switching between
// review_agent and review_webhook is atomic in both directions: a failing
// replacement setup test always preserves the active reviewer.
func TestReviewWebhookAtomicSwitchAndSetupTest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := Principal{UnixUser: "root"}

	var mu sync.Mutex
	allowSetupTest := false
	const webhookToken = "review-webhook-secret-token-xyz"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+webhookToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "bad token "+webhookToken)
			return
		}
		var req struct {
			Kind string `json:"kind"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Kind != "setup_test" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		ok := allowSetupTest
		mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "raw body secret "+webhookToken)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	f := newSettingsFileFixture(t, exampleSettingsYAML)
	f.a.reviewWebhookHTTPClient = testReviewWebhookClientFor(srv)
	f.start()

	// f.start() already applied exampleSettingsYAML, setting up review_agent.
	state, err := f.a.ReviewAgentState(ctx, root)
	if err != nil || state.Setup == nil || state.Webhook != nil {
		t.Fatalf("after initial apply: setup=%+v webhook=%+v err=%v", state.Setup, state.Webhook, err)
	}

	// Switch to review_webhook while its setup test fails: review_agent MUST stay active.
	webhookYAML := withoutSection(t, exampleSettingsYAML, "review_agent") + `
review_webhook:
  url: https://guardrail.example.com/review-playbook
  bearer_token: ` + webhookToken + `
  custom_rules:
    - Never restart web containers during evening peak.
  timeout_seconds: 10
`
	f.write(webhookYAML)
	view := f.apply()
	if !strings.HasPrefix(states(view)[reviewSetupPartName], "failed: ") {
		t.Fatalf("expected failed webhook switch, got: %q", states(view)[reviewSetupPartName])
	}
	if strings.Contains(view.Text(), webhookToken) {
		t.Fatalf("bearer token leaked in settings apply output: %s", view.Text())
	}
	state, err = f.a.ReviewAgentState(ctx, root)
	if err != nil || state.Setup == nil || state.Webhook != nil {
		t.Fatalf("failed webhook switch must keep review_agent: setup=%+v webhook=%+v err=%v", state.Setup, state.Webhook, err)
	}

	// Now let webhook setup test pass: review_webhook saves and review_agent is removed atomically.
	mu.Lock()
	allowSetupTest = true
	mu.Unlock()
	view = f.apply()
	if states(view)[reviewSetupPartName] != "applied" {
		t.Fatalf("webhook switch should apply: %v", states(view))
	}
	state, err = f.a.ReviewAgentState(ctx, root)
	if err != nil || state.Setup != nil || state.Webhook == nil || state.Webhook.URL != "https://guardrail.example.com/review-playbook" || len(state.Webhook.CustomRules) != 1 || state.Webhook.TimeoutSeconds != 10 {
		t.Fatalf("after webhook switch: setup=%+v webhook=%+v err=%v", state.Setup, state.Webhook, err)
	}

	// Switch back to review_agent while its setup test fails: review_webhook MUST stay active.
	f.answerRuns(func(triageagent.Request) triageagent.Event {
		return triageagent.Event{Event: "failed", Reason: "model unavailable"}
	})
	f.write(exampleSettingsYAML)
	view = f.apply()
	if !strings.HasPrefix(states(view)[reviewSetupPartName], "failed: ") {
		t.Fatalf("expected failed review_agent switch, got: %q", states(view)[reviewSetupPartName])
	}
	state, err = f.a.ReviewAgentState(ctx, root)
	if err != nil || state.Setup != nil || state.Webhook == nil {
		t.Fatalf("failed review_agent switch must keep review_webhook: setup=%+v webhook=%+v err=%v", state.Setup, state.Webhook, err)
	}

	// Now let review_agent setup test pass: review_agent saves and review_webhook is removed atomically.
	f.answerRuns(nil)
	view = f.apply()
	if states(view)[reviewSetupPartName] != "applied" {
		t.Fatalf("review_agent switch should apply: %v", states(view))
	}
	state, err = f.a.ReviewAgentState(ctx, root)
	if err != nil || state.Setup == nil || state.Webhook != nil {
		t.Fatalf("after switching back to review_agent: setup=%+v webhook=%+v err=%v", state.Setup, state.Webhook, err)
	}

	// Omit both sections: both setups are removed.
	f.write(withoutSection(t, exampleSettingsYAML, "review_agent"))
	view = f.apply()
	if states(view)[reviewSetupPartName] != "applied" {
		t.Fatalf("removing reviewer: %v", states(view))
	}
	state, err = f.a.ReviewAgentState(ctx, root)
	if err != nil || state.Setup != nil || state.Webhook != nil {
		t.Fatalf("after omitting both: setup=%+v webhook=%+v err=%v", state.Setup, state.Webhook, err)
	}
}

func TestReviewWebhookPlaybookDecisionFlowFailClosedAndRedaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newWorkflowRig(t)
	a := h.app
	adminBrowser := h.browser()
	adminBrowser.addPerson("admin@example.test", "Administrator")
	admin := Principal{UnixUser: "fixture"}
	const webhookToken = "super-secret-webhook-bearer-9876"

	var mu sync.Mutex
	var lastPayload reviewWebhookPlaybookPayload
	var calls int
	handlerMode := "approve"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+webhookToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var payload reviewWebhookPlaybookPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if payload.Kind == "setup_test" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		mu.Lock()
		calls++
		lastPayload = payload
		mode := handlerMode
		mu.Unlock()
		switch mode {
		case "approve":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"decision":"approve","reason":"All 5 checks passed (min 0.94)."}`)
		case "refuse_with_secret":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"decision":"refuse","reason":"Saw Authorization: Bearer `+webhookToken+` and violates evening peak rule","failed_checks":["respects_team_custom_rules"]}`)
		case "http_500":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "internal error with "+webhookToken)
		case "bad_json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `not-json`)
		case "unknown_decision":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"decision":"maybe","reason":"unsure"}`)
		case "stall_body":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	a.reviewWebhookHTTPClient = testReviewWebhookClientFor(srv)

	// Set up systems repository, fake MMX, routine_fixes rules, and review_webhook.
	runner := &fakeRunner{calls: make(chan fakeRunnerCall, 8)}
	a.triageAgent.playbookRunner = runner
	installFakeMMX(t, a, map[string]string{
		"2026-11-03_free_disk_space_on_app002": freeDiskSpaceExplained,
		"2026-11-03_reboot_app002":             rebootExplained,
	})
	// Create a systems repository copy containing both playbooks.
	repoRoot := t.TempDir()
	origin, seed := filepath.Join(repoRoot, "origin.git"), filepath.Join(repoRoot, "seed")
	testGit(t, repoRoot, "init", "--quiet", "--bare", "--initial-branch=main", origin)
	testGit(t, repoRoot, "clone", "--quiet", origin, seed)
	for rel, content := range map[string]string{
		"one_time_playbooks/2026-11-03_free_disk_space_on_app002.yml": "# Free disk space\nfleet_stages: []\n",
		"one_time_playbooks/2026-11-03_reboot_app002.yml":             "# Reboot app002\nfleet_stages: []\n",
	} {
		full := filepath.Join(seed, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	testGit(t, seed, "add", "--all")
	testGit(t, seed, "commit", "--quiet", "-m", "Add playbooks")
	testGit(t, seed, "push", "--quiet", "origin", "main")
	testGit(t, repoRoot, "clone", "--quiet", origin, filepath.Join(a.Store.Dir, "systems_repository"))
	if err := applyAgentPlaybookRulesPreset(ctx, a, admin, "production", "routine_fixes_without_permission"); err != nil {
		t.Fatal(err)
	}
	if err := a.applyReviewSettings(ctx, nil, &SettingsReviewWebhook{
		URL:            "https://guardrail.example.com/review-playbook",
		BearerToken:    webhookToken,
		CustomRules:    []string{"Do not restart web containers between 18:00 and 22:00 UTC."},
		TimeoutSeconds: 1, // short timeout for stall_body test
	}); err != nil {
		t.Fatal(err)
	}

	checkedRoutine, err := a.CheckWhetherAPlaybookNeedsAPerson(ctx, admin, "one_time_playbooks/2026-11-03_free_disk_space_on_app002.yml", "production")
	if err != nil {
		t.Fatal(err)
	}
	if checkedRoutine.NeedsAPerson || !checkedRoutine.ReviewWebhookWouldReviewThePlaybook || !strings.Contains(checkedRoutine.Text(), reviewWebhookWouldReviewText) {
		t.Fatalf("routine check: %+v\n%s", checkedRoutine, checkedRoutine.Text())
	}
	checkedReboot, err := a.CheckWhetherAPlaybookNeedsAPerson(ctx, admin, "one_time_playbooks/2026-11-03_reboot_app002.yml", "production")
	if err != nil {
		t.Fatal(err)
	}
	if !checkedReboot.NeedsAPerson || checkedReboot.ReviewWebhookWouldReviewThePlaybook {
		t.Fatalf("reboot check should need a person and skip review webhook: %+v", checkedReboot)
	}

	seedRequest := func(sessionID, runID, reqID, playbook, diagnosis string) TriageAgentPlaybookRunRequest {
		t.Helper()
		now := a.Now().UTC().Unix()
		if _, err := a.Store.db.Exec(`UPDATE triage_sessions SET ended_at=? WHERE ended_at=0 AND id!=?`, now, sessionID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.db.Exec(`INSERT OR IGNORE INTO triage_sessions(id,started_at) VALUES(?,?)`, sessionID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.db.Exec(`INSERT OR IGNORE INTO triage_agent_runs(id,purpose,state,coding_agent,credential_type,started_at,started_by,triage_session_id) VALUES(?,?,?,?,?,?,?,?)`,
			runID, "triage_session", "running", "codex", "api_key", now, "MMHotline", sessionID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.db.Exec(`INSERT INTO triage_agent_requests(run_id,request_id,kind,playbook,inventory,diagnosis,requested_at) VALUES(?,?,?,?,?,?,?)`,
			runID, reqID, "playbook_run", playbook, "production", diagnosis, now); err != nil {
			t.Fatal(err)
		}
		return TriageAgentPlaybookRunRequest{RunID: runID, RequestID: reqID, Playbook: playbook, Inventory: "production"}
	}

	// 1. Approve path: webhook receives full payload including custom_rules and playbook runs.
	req1 := seedRequest("sess-1", "run-1", "req-1", "one_time_playbooks/2026-11-03_free_disk_space_on_app002.yml", "Disk on app002 is 92% full.")
	dec1, _ := a.judgeAndRunPlaybook(ctx, req1)
	if dec1.Outcome != triageagent.RanAndSucceeded || !strings.Contains(dec1.Message, "The review webhook approved the playbook") {
		t.Fatalf("approve decision: %+v", dec1)
	}
	mu.Lock()
	gotPayload := lastPayload
	mu.Unlock()
	if gotPayload.Kind != "playbook_review" || len(gotPayload.TeamCustomRules) != 1 || gotPayload.Diagnosis != "Disk on app002 is 92% full." || len(gotPayload.NodeTasks) == 0 {
		t.Fatalf("unexpected webhook payload: %+v", gotPayload)
	}

	// 2. Layer 1 get_permission_then_act MUST NOT call webhook (cannot loosen Layer 1).
	mu.Lock()
	callsBefore := calls
	mu.Unlock()
	reqReboot := seedRequest("sess-2", "run-2", "req-reboot", "one_time_playbooks/2026-11-03_reboot_app002.yml", "Reboot app002.")
	decReboot, _ := a.judgeAndRunPlaybook(ctx, reqReboot)
	if decReboot.Outcome != triageagent.WaitsForAPerson {
		t.Fatalf("reboot should wait for approval: %+v", decReboot)
	}
	mu.Lock()
	callsAfter := calls
	mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatalf("webhook was called for a Layer-1 get_permission_then_act playbook")
	}

	// 3. Refuse rounds 1, 2 -> refused back to agent; round 3 -> escalates to person; bearer token redacted everywhere.
	mu.Lock()
	handlerMode = "refuse_with_secret"
	mu.Unlock()
	for round := 1; round <= 3; round++ {
		req := seedRequest("sess-refuse", "run-refuse", "req-"+string(rune('0'+round)), "one_time_playbooks/2026-11-03_free_disk_space_on_app002.yml", "Free disk space.")
		dec, _ := a.judgeAndRunPlaybook(ctx, req)
		if strings.Contains(dec.Message, webhookToken) {
			t.Fatalf("round %d leaked bearer token in decision: %s", round, dec.Message)
		}
		if !strings.Contains(dec.Message, "[credential removed]") || !strings.Contains(dec.Message, "respects_team_custom_rules") {
			t.Fatalf("round %d missing redaction or failed check: %s", round, dec.Message)
		}
		if round < 3 && dec.Outcome != triageagent.Refused {
			t.Fatalf("round %d want Refused, got %+v", round, dec)
		}
		if round == 3 && dec.Outcome != triageagent.WaitsForAPerson {
			t.Fatalf("round 3 want WaitsForAPerson, got %+v", dec)
		}
	}
	var reviewReasons string
	if err := a.Store.db.QueryRow(`SELECT group_concat(reason,' ') FROM playbook_run_reviews`).Scan(&reviewReasons); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(reviewReasons, webhookToken) {
		t.Fatalf("bearer token persisted in playbook_run_reviews: %s", reviewReasons)
	}

	// 4. Fail-closed on HTTP 500, bad JSON, unknown decision, and stalled body timeout.
	for _, mode := range []string{"http_500", "bad_json", "unknown_decision", "stall_body"} {
		mu.Lock()
		handlerMode = mode
		mu.Unlock()
		req := seedRequest("sess-"+mode, "run-"+mode, "req-1", "one_time_playbooks/2026-11-03_free_disk_space_on_app002.yml", "Free disk space.")
		dec, _ := a.judgeAndRunPlaybook(ctx, req)
		if dec.Outcome != triageagent.WaitsForAPerson {
			t.Fatalf("mode %s must fail closed to WaitsForAPerson, got %+v", mode, dec)
		}
		if strings.Contains(dec.Message, webhookToken) {
			t.Fatalf("mode %s leaked bearer token: %s", mode, dec.Message)
		}
	}

	// 5. Oversized payload (> 256 KiB) fails closed immediately without calling webhook.
	mu.Lock()
	handlerMode = "approve"
	callsBefore = calls
	mu.Unlock()
	hugeDiag := strings.Repeat("x", maximumReviewPromptBytes+1024)
	reqHuge := seedRequest("sess-huge", "run-huge", "req-1", "one_time_playbooks/2026-11-03_free_disk_space_on_app002.yml", hugeDiag)
	decHuge, _ := a.judgeAndRunPlaybook(ctx, reqHuge)
	if decHuge.Outcome != triageagent.WaitsForAPerson {
		t.Fatalf("oversized payload must fail closed to WaitsForAPerson, got %+v", decHuge)
	}
	mu.Lock()
	callsAfter = calls
	mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatalf("oversized payload should not have called webhook")
	}

	// 6. /triage-agent page renders Review webhook card without leaking bearer token.
	_ = triageRunFixture(t, a)
	pageHTML := adminBrowser.get("/triage-agent", 200)
	if !strings.Contains(pageHTML, "Review webhook") || !strings.Contains(pageHTML, "https://guardrail.example.com/review-playbook") || !strings.Contains(pageHTML, "Do not restart web containers") {
		t.Fatalf("/triage-agent page missing webhook card")
	}
	if strings.Contains(pageHTML, webhookToken) {
		t.Fatalf("/triage-agent page leaked bearer token")
	}
}

// TestUpgradeFormat6To7PreservesReviewAgentAppliedPart proves that an existing
// database with an applied review_agent row upgrades cleanly to format 7 and
// does not retest unchanged review_agent settings on the next settings apply.
func TestUpgradeFormat6To7PreservesReviewAgentAppliedPart(t *testing.T) {
	t.Parallel()
	f := newSettingsFileFixture(t, exampleSettingsYAML)
	f.start()

	// Simulate a pre-format-7 database that has only the legacy "review_agent"
	// part row (and no format 7 or format 8 schema objects).
	if _, err := f.a.Store.db.Exec(`
		DELETE FROM settings_file_parts WHERE part=?;
		INSERT INTO settings_file_parts(part,applied_fingerprint,applied_at,applied_values,failure_reason,failed_at,notes)
		VALUES('review_agent','legacy-fp',1700000000,'','',0,'');
		DROP TABLE review_webhook_setup;
		DROP TABLE weekly_report_checks;
		DROP TABLE weekly_reports;
		DROP TABLE agent_proposals;
		DROP TABLE coding_agent_auto_updates;
		ALTER TABLE contact_methods DROP COLUMN receive_weekly_report;
		ALTER TABLE deliveries DROP COLUMN weekly_report_id;
		PRAGMA user_version=6;
	`, reviewSetupPartName); err != nil {
		t.Fatal(err)
	}
	if err := upgradeDatabaseFormat(f.a.Store.db); err != nil {
		t.Fatalf("upgrade 6->7 failed: %v", err)
	}
	runsBefore := len(f.requests())
	view := f.apply()
	if got := states(view)[reviewSetupPartName]; got != "unchanged" {
		t.Fatalf("upgraded review_agent part should be unchanged, got %q", got)
	}
	if len(f.requests()) != runsBefore {
		t.Fatalf("upgraded unchanged review_agent re-ran setup test (%d -> %d)", runsBefore, len(f.requests()))
	}
}
