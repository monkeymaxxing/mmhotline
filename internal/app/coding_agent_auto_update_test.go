package app

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mmhotline/internal/systemsrepository"
	"mmhotline/internal/triageagent"
)

const sampleAutoUpdateMMXSettings = `# Top comment must be preserved verbatim
project_name: example
vars:
  other_setting: keep_me # inline keep
  stack_software:
    # Codex pin comment
    codex:
      version: "0.171.0"  # pinned version
      download_url: https://github.com/openai/codex/releases/download/rust-v0.171.0/codex-package-x86_64-unknown-linux-musl.tar.gz
      sha256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    mmhotline:
      version: "0.5.1"
      download_url: https://github.com/monkeymaxxing/mmhotline/releases/download/v0.5.1/mmhotline_0.5.1_linux_amd64.tar.gz
      sha256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
`

func setupAutoUpdateTestRepo(t *testing.T, a *App, includePlaybook bool) (repoDir, baseCommit string) {
	t.Helper()
	commitRunMMXInCopy(t, a, "")
	repoDir = filepath.Join(a.Store.Dir, systemsrepository.DirectoryName)
	writeRepoFile := func(rel, content string) {
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeRepoFile("mmx_project_settings.yml", sampleAutoUpdateMMXSettings)
	writeRepoFile("inventories/production.yml", "nodes:\n  util01:\n    host: 10.0.0.1\n")
	writeRepoFile("playbooks/every_server.yml", "name: Every server\ntasks: []\n")
	if includePlaybook {
		writeRepoFile(autoUpdatePlaybookPath, "fleet_stages:\n  - id: update_coding_agent\n    nodes: util_server\n")
	}
	writeRepoFile("triage_agent_notes/open_software_findings.md", `# Open software findings

## Findings a person must act on

- Codex: new version 0.172.0 is available (installed 0.171.0 on util01).
- Codex: major version 1.0.0 is available for manual review.
- mmhotline: new version 0.6.0 is available.
`)
	testGit(t, repoDir, "add", ".")
	testGit(t, repoDir, "commit", "--quiet", "-m", "Seed auto-update test repo")
	testGit(t, repoDir, "push", "--quiet", "origin", "main")
	baseCommit = testGit(t, repoDir, "rev-parse", "HEAD")
	if _, err := a.checkCommitsThrough(t.Context(), baseCommit); err != nil {
		t.Fatalf("checkCommitsThrough: %v", err)
	}
	return repoDir, baseCommit
}

func makeFakeAutoUpdateMMX(t *testing.T, scriptBody string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "mmx")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+scriptBody+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestAutoUpdateSettingsValidationAndApply(t *testing.T) {
	t.Parallel()

	// Valid settings with codex.
	withCodex := strings.Replace(exampleSettingsYAML,
		"  coding_agent: claude_code\n  credential_type: subscription_token\n  credential: \"sk-ant-oat01-example-triage-agent-credential\"\n  model: opus\n  reasoning_effort: high\n",
		"  coding_agent: codex\n  credential_type: api_key\n  credential: \"sk-test-openai-key\"\n  model: gpt-5.4\n  reasoning_effort: high\n  auto_update_coding_agent:\n    every_days: 7\n    min_release_age_hours: 72\n    limit_nodes: util01\n",
		1)
	if _, problems := ReadSettingsFile(writeSettingsFile(t, withCodex), nil); len(problems) != 0 {
		t.Fatalf("valid auto_update_coding_agent refused: %q", problemTexts(problems))
	}

	// Valid settings with claude_code emits informational note (not a problem).
	withClaude := strings.Replace(exampleSettingsYAML,
		"  sos_waits_for_a_server_replacement_minutes: 10\n",
		"  sos_waits_for_a_server_replacement_minutes: 10\n  auto_update_coding_agent:\n    every_days: 7\n    min_release_age_hours: 72\n",
		1)
	_, problems := ReadSettingsFile(writeSettingsFile(t, withClaude), nil)
	if len(problems) != 0 {
		t.Fatalf("claude_code auto_update_coding_agent should be accepted as no-op, got: %q", problemTexts(problems))
	}

	// Invalid ranges and limit_nodes.
	for _, tc := range []struct {
		name  string
		block string
		want  string
	}{
		{"every_days zero", "  auto_update_coding_agent:\n    every_days: 0\n", "every_days: must be a whole number of days from 1 to 365"},
		{"every_days too high", "  auto_update_coding_agent:\n    every_days: 366\n", "every_days: must be a whole number of days from 1 to 365"},
		{"min_release_age_hours negative", "  auto_update_coding_agent:\n    min_release_age_hours: -1\n", "min_release_age_hours: must be a whole number of hours from 0 to 720"},
		{"min_release_age_hours too high", "  auto_update_coding_agent:\n    min_release_age_hours: 721\n", "min_release_age_hours: must be a whole number of hours from 0 to 720"},
		{"bad limit_nodes", "  auto_update_coding_agent:\n    limit_nodes: \"util01; rm -rf /\"\n", "limit_nodes: must be a valid comma-separated list of server names"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			yamlText := strings.Replace(exampleSettingsYAML,
				"  sos_waits_for_a_server_replacement_minutes: 10\n",
				"  sos_waits_for_a_server_replacement_minutes: 10\n"+tc.block,
				1)
			_, probs := ReadSettingsFile(writeSettingsFile(t, yamlText), nil)
			joined := strings.Join(problemTexts(probs), "\n")
			if !strings.Contains(joined, tc.want) {
				t.Fatalf("expected %q in problems, got %q", tc.want, joined)
			}
		})
	}
}

func TestSelectAutoUpdateCandidateSemverCooldownChecksumsAndBlacklist(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	curURL := "https://github.com/openai/codex/releases/download/rust-v0.171.0/codex-package-x86_64-unknown-linux-musl.tar.gz"
	parsed, err := parseGitHubReleaseDownloadURL(curURL, "0.171.0")
	if err != nil {
		t.Fatalf("parseGitHubReleaseDownloadURL: %v", err)
	}

	hash1771 := strings.Repeat("1", 64)
	hash1761 := strings.Repeat("2", 64)
	hash1772 := strings.Repeat("3", 64)
	hash1774 := strings.Repeat("4", 64)
	hash1000 := strings.Repeat("5", 64)

	releases := []githubRelease{
		// Prerelease: must be skipped.
		{
			TagName: "rust-v0.178.0-alpha.6", Prerelease: true, PublishedAt: now.Add(-100 * time.Hour).Format(time.RFC3339),
			Assets: []githubReleaseAsset{{Name: parsed.AssetName, BrowserDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.178.0-alpha.6/" + parsed.AssetName, Digest: "sha256:" + hash1774}},
		},
		// Draft: must be skipped.
		{
			TagName: "rust-v0.177.9", Draft: true, PublishedAt: now.Add(-100 * time.Hour).Format(time.RFC3339),
			Assets: []githubReleaseAsset{{Name: parsed.AssetName, BrowserDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.177.9/" + parsed.AssetName, Digest: "sha256:" + hash1774}},
		},
		// Major jump: must be skipped and noted.
		{
			TagName: "rust-v1.0.0", PublishedAt: now.Add(-200 * time.Hour).Format(time.RFC3339),
			Assets: []githubReleaseAsset{{Name: parsed.AssetName, BrowserDownloadURL: "https://github.com/openai/codex/releases/download/rust-v1.0.0/" + parsed.AssetName, Digest: "sha256:" + hash1000}},
		},
		// Too young (inside 72h cooldown): must be skipped and noted as waiting.
		{
			TagName: "rust-v0.177.4", PublishedAt: now.Add(-12 * time.Hour).Format(time.RFC3339),
			Assets: []githubReleaseAsset{{Name: parsed.AssetName, BrowserDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.177.4/" + parsed.AssetName, Digest: "sha256:" + hash1774}},
		},
		// Blacklisted (previously rolled_back): must be skipped.
		{
			TagName: "rust-v0.177.2", PublishedAt: now.Add(-80 * time.Hour).Format(time.RFC3339),
			Assets: []githubReleaseAsset{{Name: parsed.AssetName, BrowserDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.177.2/" + parsed.AssetName, Digest: "sha256:" + hash1772}},
		},
		// Out-of-order lower semver published AFTER 0.177.1: must NOT beat 0.177.1.
		{
			TagName: "rust-v0.176.1", PublishedAt: now.Add(-75 * time.Hour).Format(time.RFC3339),
			Assets: []githubReleaseAsset{{Name: parsed.AssetName, BrowserDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.176.1/" + parsed.AssetName, Digest: "sha256:" + hash1761}},
		},
		// Eligible via SHA256SUMS fallback (no digest field on asset!).
		{
			TagName: "rust-v0.177.1", PublishedAt: now.Add(-90 * time.Hour).Format(time.RFC3339),
			Assets: []githubReleaseAsset{
				{Name: parsed.AssetName, BrowserDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.177.1/" + parsed.AssetName},
				{Name: "codex-package_SHA256SUMS", BrowserDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.177.1/codex-package_SHA256SUMS"},
			},
		},
		// Missing both digest and SHA256SUMS: must be refused even though newer.
		{
			TagName: "rust-v0.177.3", PublishedAt: now.Add(-85 * time.Hour).Format(time.RFC3339),
			Assets: []githubReleaseAsset{{Name: parsed.AssetName, BrowserDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.177.3/" + parsed.AssetName}},
		},
	}

	sel := selectAutoUpdateCandidate(
		context.Background(), releases, curURL, parsed, 72*time.Hour, now,
		map[string]bool{"0.177.2": true},
		func(_ context.Context, checksumURL, assetName string) (string, bool, error) {
			if !strings.Contains(checksumURL, "rust-v0.177.1") {
				return "", false, errors.New("unexpected checksum url")
			}
			return hash1771, true, nil
		},
	)
	if sel.Candidate == nil {
		t.Fatalf("expected eligible candidate 0.177.1, got nil (sel=%+v)", sel)
	}
	if sel.Candidate.Version != "0.177.1" || sel.Candidate.SHA256 != hash1771 {
		t.Fatalf("unexpected candidate: %+v", sel.Candidate)
	}
	if sel.NewestWaitingAge != "0.177.4" {
		t.Fatalf("expected NewestWaitingAge=0.177.4, got %q", sel.NewestWaitingAge)
	}
	if sel.NewestMajorSkipped != "1.0.0" {
		t.Fatalf("expected NewestMajorSkipped=1.0.0, got %q", sel.NewestMajorSkipped)
	}
}

func TestRewriteCodexPinPreservesCommentsAndFormatting(t *testing.T) {
	t.Parallel()
	newHash := strings.Repeat("c", 64)
	target := codingAgentPin{
		Version:     "0.177.1",
		DownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.177.1/codex-package-x86_64-unknown-linux-musl.tar.gz",
		SHA256:      newHash,
	}
	edited, err := rewriteCodingAgentPinInMMXProjectSettings([]byte(sampleAutoUpdateMMXSettings), autoUpdateProgramCodex, target)
	if err != nil {
		t.Fatalf("rewriteCodingAgentPinInMMXProjectSettings: %v", err)
	}
	text := string(edited)
	for _, keep := range []string{
		"# Top comment must be preserved verbatim",
		"other_setting: keep_me # inline keep",
		"# Codex pin comment",
		`version: "0.177.1"  # pinned version`,
		"download_url: https://github.com/openai/codex/releases/download/rust-v0.177.1/codex-package-x86_64-unknown-linux-musl.tar.gz",
		`sha256: "` + newHash + `"`,
		`version: "0.5.1"`,
	} {
		if !strings.Contains(text, keep) {
			t.Fatalf("expected edited YAML to preserve %q\nfull YAML:\n%s", keep, text)
		}
	}
}

func newAutoUpdateTestApp(t *testing.T, now time.Time) (*App, Principal, <-chan fakeTriageRun) {
	t.Helper()
	a := foundationApp(t)
	a.Now = func() time.Time { return now }
	runs := triageRunFixture(t, a)
	if _, err := a.Store.db.Exec(
		`INSERT INTO triage_agent_setup(id,coding_agent,credential_type,credential,model,reasoning_effort,set_up_at,set_up_by) VALUES(1,'codex','api_key','sk-test-codex-key','gpt-5.4','high',?,'root')`,
		now.Unix(),
	); err != nil {
		t.Fatalf("seed triage_agent_setup: %v", err)
	}
	return a, Principal{UnixUser: "root"}, runs
}

func TestCodingAgentAutoUpdateHappyPathBypassesModelsListAndSupersedesProposals(t *testing.T) {
	parallelStartingProcesses(t)
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	// Set up Codex with api_key credential and a sandbox that answers with the
	// test sentence. Crucially, api_key sign_in_check normally shortcuts to
	// /v1/models without running the binary; auto_update_smoke_check MUST run
	// the real sandbox!
	a, admin, runs := newAutoUpdateTestApp(t, now)
	repoDir, _ := setupAutoUpdateTestRepo(t, a, true)

	// Record an open Codex 0.172.0 proposal (should be superseded), an open
	// major Codex 1.0.0 proposal (must stay open!), and a non-Codex proposal.
	if _, err := a.Store.db.Exec(`INSERT INTO agent_proposals(id,proposal_key,finding_id,title,summary,recommendation,status,created_at) VALUES
		('prop-codex','software_finding:codex:0.172.0','software_finding:codex-new-version-0.172.0','Update Codex to 0.172.0','Routine update.','approve','open',?),
		('prop-codex-major','software_finding:codex:1.0.0','software_finding:codex-major-version-1.0.0','Update Codex to 1.0.0','Major upgrade.','approve','open',?),
		('prop-mmhotline','software_finding:mmhotline:0.6.0','software_finding:mmhotline-new-version-0.6.0','Update mmhotline to 0.6.0','Routine update.','approve','open',?)`,
		now.Add(-time.Hour).Unix(), now.Add(-time.Hour).Unix(), now.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	tarballBytes := []byte("fake codex 0.177.1 tarball bytes")
	tarballSHA := testBytesSHA256(tarballBytes)
	newURL := "https://github.com/openai/codex/releases/download/rust-v0.177.1/codex-package-x86_64-unknown-linux-musl.tar.gz"

	releasesJSON, _ := json.Marshal([]githubRelease{
		{
			TagName:     "rust-v0.177.4",
			PublishedAt: now.Add(-10 * time.Hour).Format(time.RFC3339),
			Assets: []githubReleaseAsset{{
				Name:               "codex-package-x86_64-unknown-linux-musl.tar.gz",
				BrowserDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.177.4/codex-package-x86_64-unknown-linux-musl.tar.gz",
				Digest:             "sha256:" + strings.Repeat("9", 64),
			}},
		},
		{
			TagName:     "rust-v0.177.1",
			PublishedAt: now.Add(-90 * time.Hour).Format(time.RFC3339),
			Assets: []githubReleaseAsset{{
				Name:               "codex-package-x86_64-unknown-linux-musl.tar.gz",
				BrowserDownloadURL: newURL,
				Digest:             "sha256:" + tarballSHA,
			}},
		},
	})

	a.autoUpdateHTTPClient = func() *http.Client {
		return &http.Client{Transport: staticTransport{fn: func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "api.github.com" {
				return nil, fmt.Errorf("unexpected host %s", req.URL.Host)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(releasesJSON)), Header: http.Header{}}, nil
		}}}
	}
	a.proposalHTTPClient = func(string) *http.Client {
		return &http.Client{Transport: staticTransport{fn: func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != newURL {
				return nil, fmt.Errorf("unexpected download URL %s", req.URL.String())
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(tarballBytes)), Header: http.Header{}}, nil
		}}}
	}
	a.proposalMMXValidate = func(context.Context, string) error { return nil }

	mmxLog := filepath.Join(t.TempDir(), "mmx.log")
	a.triageAgent.mmxSearchPath = makeFakeAutoUpdateMMX(t, fmt.Sprintf(`echo "$@" >> %q`, mmxLog))

	// Answer the real sandboxed smoke test (proving /v1/models shortcut was bypassed!).
	var sandboxGotSmokeCheck bool
	var wg sync.WaitGroup
	wg.Go(func() {
		run := <-runs
		if run.request.CodingAgent != "codex" || !run.request.NewEmptyHome || run.request.Prompt != triageAgentSetupTestPrompt {
			t.Errorf("unexpected smoke-check sandbox request: %+v", run.request)
		}
		sandboxGotSmokeCheck = true
		sendTriageEvent(t, run, triageagent.Event{Event: "finished", Answer: triageAgentTestSentence})
	})

	upd, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	wg.Wait()
	if err != nil {
		t.Fatalf("RunCodingAgentAutoUpdateNow: %v (upd=%+v)", err, upd)
	}
	if !sandboxGotSmokeCheck {
		t.Fatal("auto-update smoke check did not run the real sandbox (must bypass api_key /v1/models shortcut)")
	}
	if upd.Status != autoUpdateStatusApplied || upd.FromVersion != "0.171.0" || upd.ToVersion != "0.177.1" || upd.AppliedCommitID == "" || upd.SmokeCheckRunID == "" {
		t.Fatalf("unexpected applied auto-update: %+v", upd)
	}

	// Verify ONLY update_coding_agent ran (never every_server).
	mmxArgs, err := os.ReadFile(mmxLog)
	if err != nil {
		t.Fatalf("read mmx log: %v", err)
	}
	if !strings.Contains(string(mmxArgs), "update_coding_agent") || strings.Contains(string(mmxArgs), "every_server") {
		t.Fatalf("expected only update_coding_agent playbook to run, got:\n%s", string(mmxArgs))
	}

	// Verify origin/main mmx_project_settings.yml was updated surgically with comments intact.
	originBytes, ok, err := systemsrepository.FileContentAtCommit(t.Context(), repoDir, upd.AppliedCommitID, "mmx_project_settings.yml", 4<<20)
	if err != nil || !ok {
		t.Fatalf("read origin mmx_project_settings.yml: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(string(originBytes), "# Top comment must be preserved verbatim") || !strings.Contains(string(originBytes), `version: "0.177.1"`) {
		t.Fatalf("origin mmx_project_settings.yml missing expected surgical update:\n%s", string(originBytes))
	}

	// Verify quiet on success: zero alerts created.
	if alerts := countRows(t, a, `SELECT count(*) FROM alerts`); alerts != 0 {
		t.Fatalf("expected zero alerts on quiet auto-update success, got %d", alerts)
	}

	// Verify open Codex 0.172.0 proposal was superseded while major Codex 1.0.0
	// and mmhotline proposals stayed open.
	var codexStatus, codexMajorStatus, mmhotlineStatus string
	if err := a.Store.db.QueryRow(`SELECT status FROM agent_proposals WHERE id='prop-codex'`).Scan(&codexStatus); err != nil || codexStatus != proposalStatusSuperseded {
		t.Fatalf("expected prop-codex superseded, got %q err=%v", codexStatus, err)
	}
	if err := a.Store.db.QueryRow(`SELECT status FROM agent_proposals WHERE id='prop-codex-major'`).Scan(&codexMajorStatus); err != nil || codexMajorStatus != proposalStatusOpen {
		t.Fatalf("expected major prop-codex-major to stay open, got %q err=%v", codexMajorStatus, err)
	}
	if err := a.Store.db.QueryRow(`SELECT status FROM agent_proposals WHERE id='prop-mmhotline'`).Scan(&mmhotlineStatus); err != nil || mmhotlineStatus != proposalStatusOpen {
		t.Fatalf("expected prop-mmhotline open, got %q err=%v", mmhotlineStatus, err)
	}

	// Verify system summary includes the calm auto-update line and suppresses
	// stale Codex 0.172.0 finding while keeping Codex 1.0.0 major finding!
	// Use use_triage_agent=false so PreviewSystemSummary tests the deterministic facts snapshot directly.
	if _, err := a.Store.db.Exec(`INSERT OR REPLACE INTO settings_file_parts(part,applied_fingerprint,applied_at,applied_values,failure_reason,failed_at,notes) VALUES(?, 'fp', ?, '{"every_days":7,"weekday":1,"hour":9,"minute":0,"use_triage_agent":false}', '', 0, '')`, systemSummaryPartName, now.Unix()); err != nil {
		t.Fatal(err)
	}
	preview, err := a.PreviewSystemSummary(t.Context(), admin, false)
	if err != nil {
		t.Fatalf("PreviewSystemSummary: %v", err)
	}
	if !strings.Contains(preview.FactsText, "Auto-updated Codex from 0.171.0 to 0.177.1; smoke check passed") {
		t.Fatalf("system summary missing auto-update line:\n%s", preview.FactsText)
	}
	if strings.Contains(preview.FactsText, "new version 0.172.0") {
		t.Fatalf("stale Codex 0.172.0 finding should be suppressed:\n%s", preview.FactsText)
	}
	if !strings.Contains(preview.FactsText, "major version 1.0.0") {
		t.Fatalf("newer major Codex 1.0.0 finding must NOT be suppressed:\n%s", preview.FactsText)
	}

	// Verify triage-agent show text includes the latest auto-update.
	state, err := a.TriageAgentState(t.Context(), admin)
	if err != nil {
		t.Fatalf("TriageAgentState: %v", err)
	}
	if state.LatestAutoUpdate == nil || state.LatestAutoUpdate.Status != autoUpdateStatusApplied {
		t.Fatalf("expected LatestAutoUpdate in TriageAgentState, got %+v", state.LatestAutoUpdate)
	}
	if !strings.Contains(state.Text(), "0.171.0 -> 0.177.1") {
		t.Fatalf("TriageAgentState.Text() missing version transition:\n%s", state.Text())
	}

	// Verify second run reports up_to_date with cooldown note for 0.177.4.
	upd2, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	if err != nil {
		t.Fatalf("second RunCodingAgentAutoUpdateNow: %v", err)
	}
	if upd2.Status != autoUpdateStatusUpToDate || !strings.Contains(upd2.Detail, "0.177.4") {
		t.Fatalf("expected up_to_date noting 0.177.4 cooldown, got %+v", upd2)
	}
	// Verify CLI triage-agent run-auto-update command returns clean JSON result.
	cmdResult, _ := commandRequest(t, a, CommandRequest{Group: "triage-agent", Action: "run-auto-update"}, 200)
	if cmdResult.CodingAgentAutoUpdate == nil || cmdResult.CodingAgentAutoUpdate.Status != autoUpdateStatusUpToDate {
		t.Fatalf("triage-agent run-auto-update command: %+v", cmdResult)
	}
}

func TestCodingAgentAutoUpdateSmokeTestFailureRollsBackAndBlacklists(t *testing.T) {
	parallelStartingProcesses(t)
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	a, admin, runs := newAutoUpdateTestApp(t, now)
	repoDir, _ := setupAutoUpdateTestRepo(t, a, true)

	tarballBytes := []byte("broken codex 0.177.1 archive")
	tarballSHA := testBytesSHA256(tarballBytes)
	newURL := "https://github.com/openai/codex/releases/download/rust-v0.177.1/codex-package-x86_64-unknown-linux-musl.tar.gz"
	releasesJSON, _ := json.Marshal([]githubRelease{{
		TagName:     "rust-v0.177.1",
		PublishedAt: now.Add(-90 * time.Hour).Format(time.RFC3339),
		Assets: []githubReleaseAsset{{
			Name:               "codex-package-x86_64-unknown-linux-musl.tar.gz",
			BrowserDownloadURL: newURL,
			Digest:             "sha256:" + tarballSHA,
		}},
	}})

	a.autoUpdateHTTPClient = func() *http.Client {
		return &http.Client{Transport: staticTransport{fn: func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(releasesJSON)), Header: http.Header{}}, nil
		}}}
	}
	a.proposalHTTPClient = func(string) *http.Client {
		return &http.Client{Transport: staticTransport{fn: func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(tarballBytes)), Header: http.Header{}}, nil
		}}}
	}
	a.proposalMMXValidate = func(context.Context, string) error { return nil }
	a.triageAgent.mmxSearchPath = makeFakeAutoUpdateMMX(t, `exit 0`)

	// Fail the sandbox smoke check (binary crashed).
	var wg sync.WaitGroup
	wg.Go(func() {
		run := <-runs
		sendTriageEvent(t, run, triageagent.Event{Event: "failed", Reason: "codex exited with status 139 (SIGSEGV)"})
	})

	upd, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	wg.Wait()
	if err != nil {
		t.Fatalf("expected clean rollback return without fatal error, got err=%v upd=%+v", err, upd)
	}
	if upd.Status != autoUpdateStatusRolledBack || upd.RollbackCommit == "" {
		t.Fatalf("expected rolled_back with rollback commit, got %+v", upd)
	}

	// Verify origin/main mmx_project_settings.yml is back at 0.171.0!
	originBytes, ok, err := systemsrepository.FileContentAtCommit(t.Context(), repoDir, upd.RollbackCommit, "mmx_project_settings.yml", 4<<20)
	if err != nil || !ok {
		t.Fatalf("read reverted mmx_project_settings.yml: ok=%v err=%v", ok, err)
	}
	pin, err := readCodingAgentPinFromMMXProjectSettings(originBytes, autoUpdateProgramCodex)
	if err != nil || pin.Version != "0.171.0" {
		t.Fatalf("expected reverted pin 0.171.0, got %+v err=%v", pin, err)
	}

	// Verify EXACTLY ONE warn alert was sent (the rollback notice) and ZERO
	// duplicate "cannot sign in" alerts were generated by recordSignInOutcome!
	if count := countRows(t, a, `SELECT count(*) FROM alerts WHERE severity='warn'`); count != 1 {
		t.Fatalf("expected exactly 1 warn alert (rollback only, no duplicate sign-in alert), got %d", count)
	}
	if count := countRows(t, a, `SELECT count(*) FROM alerts WHERE title LIKE '%cannot sign in%'`); count != 0 {
		t.Fatalf("auto_update_smoke_check must never fire a sign-in failure alert, got %d", count)
	}

	// Verify 0.177.1 is now blacklisted: next run reports up_to_date without retrying 0.177.1!
	updNext, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	if err != nil {
		t.Fatalf("post-rollback run failed: %v", err)
	}
	if updNext.Status != autoUpdateStatusUpToDate {
		t.Fatalf("expected blacklisted 0.177.1 to be skipped (up_to_date), got %+v", updNext)
	}
}

func TestCodingAgentAutoUpdateInstallReservationBlocksConcurrentRuns(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	a, _, _ := newAutoUpdateTestApp(t, now)

	if !a.reserveCodingAgentInstall() {
		t.Fatal("expected reserveCodingAgentInstall to succeed when idle")
	}
	if a.oneTriageRunIsFree() {
		t.Fatal("oneTriageRunIsFree must be false while installingCodingAgent is reserved")
	}
	req, err := a.savedAgentRequest(t.Context(), triageAgentRole, "start", triageAgentSetupTestPrompt)
	if err != nil {
		t.Fatalf("savedAgentRequest: %v", err)
	}
	if _, err := a.startTriageAgentRun(t.Context(), "auto_update_smoke_check", "MMHotline", req, nil, func(*sql.Tx, string) error { return nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict when starting a run during coding-agent install, got %v", err)
	}
	a.releaseCodingAgentInstall()
	if !a.oneTriageRunIsFree() {
		t.Fatal("oneTriageRunIsFree must be true after releaseCodingAgentInstall")
	}
}

func TestCodingAgentAutoUpdatePreemptionAndRestartReconciliation(t *testing.T) {
	parallelStartingProcesses(t)
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	a, admin, runs := newAutoUpdateTestApp(t, now)
	repoDir, _ := setupAutoUpdateTestRepo(t, a, true)

	// Push 0.177.1 pin directly and insert a row left in 'verifying' (simulating
	// a restart or preemption right after deploy!).
	newHash := strings.Repeat("d", 64)
	newURL := "https://github.com/openai/codex/releases/download/rust-v0.177.1/codex-package-x86_64-unknown-linux-musl.tar.gz"
	edited, err := rewriteCodingAgentPinInMMXProjectSettings([]byte(sampleAutoUpdateMMXSettings), autoUpdateProgramCodex, codingAgentPin{
		Version: "0.177.1", DownloadURL: newURL, SHA256: newHash,
	})
	if err != nil {
		t.Fatal(err)
	}
	a.proposalMMXValidate = func(context.Context, string) error { return nil }
	pushed, err := a.commitCodingAgentPinChange(t.Context(), repoDir, autoUpdateProgramCodex, []byte(sampleAutoUpdateMMXSettings), edited, "Pin 0.177.1", "Pin 0.177.1")
	if err != nil {
		t.Fatalf("commitCodingAgentPinChange: %v", err)
	}
	row := CodingAgentAutoUpdate{
		ID:              NewID(),
		Program:         autoUpdateProgramCodex,
		FromVersion:     "0.171.0",
		FromDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.171.0/codex-package-x86_64-unknown-linux-musl.tar.gz",
		FromSHA256:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ToVersion:       "0.177.1",
		ToDownloadURL:   newURL,
		ToSHA256:        newHash,
		Status:          autoUpdateStatusVerifying,
		AppliedCommitID: pushed,
		StartedAt:       now.Add(-5 * time.Minute),
	}
	if err := a.insertAutoUpdateRow(t.Context(), row); err != nil {
		t.Fatal(err)
	}

	// Simulate restart: failCheckingAutoUpdatesCutByRestart MUST preserve 'verifying'
	// (only 'checking' rows become failed).
	checkingRow := CodingAgentAutoUpdate{
		ID: NewID(), Program: autoUpdateProgramCodex, FromVersion: "0.171.0", ToVersion: "0.171.0",
		Status: autoUpdateStatusChecking, StartedAt: now.Add(-10 * time.Minute),
	}
	if err := a.insertAutoUpdateRow(t.Context(), checkingRow); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.WithTransaction(t.Context(), func(tx *sql.Tx) error {
		return failCheckingAutoUpdatesCutByRestart(t.Context(), tx, now)
	}); err != nil {
		t.Fatal(err)
	}
	var stCheck, stVerify string
	_ = a.Store.db.QueryRow(`SELECT status FROM coding_agent_auto_updates WHERE id=?`, checkingRow.ID).Scan(&stCheck)
	_ = a.Store.db.QueryRow(`SELECT status FROM coding_agent_auto_updates WHERE id=?`, row.ID).Scan(&stVerify)
	if stCheck != autoUpdateStatusFailed || stVerify != autoUpdateStatusVerifying {
		t.Fatalf("restart recovery wrong: checking=%q verifying=%q", stCheck, stVerify)
	}

	// First reconciliation: smoke check is preempted (stopped for triage session).
	// Row MUST stay 'verifying' (never falsely roll back!).
	var wg sync.WaitGroup
	wg.Go(func() {
		run := <-runs
		a.triageAgent.mu.Lock()
		if a.triageAgent.activeRun != nil {
			a.triageAgent.activeRun.stoppedForTriageSession = true
		}
		a.triageAgent.mu.Unlock()
		sendTriageEvent(t, run, triageagent.Event{Event: "stopped"})
	})
	upd1, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	wg.Wait()
	if err == nil || upd1.Status != autoUpdateStatusVerifying {
		t.Fatalf("preempted smoke check should stay verifying, got err=%v status=%q", err, upd1.Status)
	}

	// Second reconciliation: smoke check is cut by a lock-out.
	// Must record state='stopped' and stay 'verifying' (NEVER roll back or blacklist!).
	wg.Go(func() {
		run := <-runs
		a.triageAgent.mu.Lock()
		if a.triageAgent.activeRun != nil {
			a.triageAgent.activeRun.cutForALockOut = true
		}
		a.triageAgent.mu.Unlock()
		sendTriageEvent(t, run, triageagent.Event{Event: "failed", Reason: "killed by lock-out"})
	})
	updLock, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	wg.Wait()
	if err == nil || updLock.Status != autoUpdateStatusVerifying {
		t.Fatalf("lock-out cut smoke check should stay verifying (not roll back), got err=%v status=%q", err, updLock.Status)
	}

	// Third reconciliation: smoke check passes -> row finishes as 'applied'!
	wg.Go(func() {
		run := <-runs
		sendTriageEvent(t, run, triageagent.Event{Event: "finished", Answer: triageAgentTestSentence})
	})
	upd2, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	wg.Wait()
	if err != nil || upd2.Status != autoUpdateStatusApplied {
		t.Fatalf("resumed smoke check should complete as applied, got err=%v upd=%+v", err, upd2)
	}
}

func TestCodingAgentAutoUpdateDoesNotOverwritePersonPinDuringRollback(t *testing.T) {
	parallelStartingProcesses(t)
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	a, admin, _ := newAutoUpdateTestApp(t, now)
	repoDir, _ := setupAutoUpdateTestRepo(t, a, true)

	// Someone already pushed Codex 0.175.0 onto origin while a rollback from 0.177.1 -> 0.171.0 was pending.
	personHash := strings.Repeat("e", 64)
	personURL := "https://github.com/openai/codex/releases/download/rust-v0.175.0/codex-package-x86_64-unknown-linux-musl.tar.gz"
	edited, err := rewriteCodingAgentPinInMMXProjectSettings([]byte(sampleAutoUpdateMMXSettings), autoUpdateProgramCodex, codingAgentPin{
		Version: "0.175.0", DownloadURL: personURL, SHA256: personHash,
	})
	if err != nil {
		t.Fatal(err)
	}
	a.proposalMMXValidate = func(context.Context, string) error { return nil }
	personCommit, err := a.commitCodingAgentPinChange(t.Context(), repoDir, autoUpdateProgramCodex, []byte(sampleAutoUpdateMMXSettings), edited, "Person pinned 0.175.0", "Person pinned 0.175.0")
	if err != nil {
		t.Fatal(err)
	}

	pendingRollback := CodingAgentAutoUpdate{
		ID:              NewID(),
		Program:         autoUpdateProgramCodex,
		FromVersion:     "0.171.0",
		FromDownloadURL: "https://github.com/openai/codex/releases/download/rust-v0.171.0/codex-package-x86_64-unknown-linux-musl.tar.gz",
		FromSHA256:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ToVersion:       "0.177.1",
		ToDownloadURL:   "https://github.com/openai/codex/releases/download/rust-v0.177.1/codex-package-x86_64-unknown-linux-musl.tar.gz",
		ToSHA256:        strings.Repeat("d", 64),
		Status:          autoUpdateStatusRollingBack,
		ErrorMessage:    "smoke check failed",
		StartedAt:       now.Add(-5 * time.Minute),
	}
	if err := a.insertAutoUpdateRow(t.Context(), pendingRollback); err != nil {
		t.Fatal(err)
	}

	upd, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	if err == nil || upd.Status != autoUpdateStatusFailed {
		t.Fatalf("expected rollback to stop cleanly as failed when origin changed, got err=%v upd=%+v", err, upd)
	}
	// Verify origin STILL points to personCommit (0.175.0) and was NOT overwritten!
	headCommit, err := systemsrepository.CurrentTrustedCommit(t.Context(), repoDir, a.trustedCommit(nil))
	if err != nil || headCommit != personCommit {
		t.Fatalf("rollback must not overwrite person's commit %s; head=%s err=%v", personCommit, headCommit, err)
	}
}

func TestCodingAgentAutoUpdateMissingPlaybookAndDeployFailureRollback(t *testing.T) {
	parallelStartingProcesses(t)
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)

	// 1. Missing playbooks/update_coding_agent.yml refuses cleanly BEFORE pushing anything.
	a1, admin1, _ := newAutoUpdateTestApp(t, now)
	repoDir1, base1 := setupAutoUpdateTestRepo(t, a1, false)
	if upd, err := a1.RunCodingAgentAutoUpdateNow(t.Context(), admin1); err == nil || upd.Status != autoUpdateStatusFailed || !strings.Contains(upd.ErrorMessage, autoUpdatePlaybookPath) {
		t.Fatalf("expected failure naming %s, got err=%v upd=%+v", autoUpdatePlaybookPath, err, upd)
	}
	if head, err := systemsrepository.CurrentTrustedCommit(t.Context(), repoDir1, a1.trustedCommit(nil)); err != nil || head != base1 {
		t.Fatalf("missing playbook must not push any commit: head=%s base=%s err=%v", head, base1, err)
	}

	// 2. Playbook execution failure (RanAndFailed) triggers automatic rollback and warn alert.
	a2, admin2, _ := newAutoUpdateTestApp(t, now)
	repoDir2, _ := setupAutoUpdateTestRepo(t, a2, true)
	tarballBytes := []byte("codex 0.177.1 payload")
	tarballSHA := testBytesSHA256(tarballBytes)
	newURL := "https://github.com/openai/codex/releases/download/rust-v0.177.1/codex-package-x86_64-unknown-linux-musl.tar.gz"
	releasesJSON, _ := json.Marshal([]githubRelease{{
		TagName: "rust-v0.177.1", PublishedAt: now.Add(-90 * time.Hour).Format(time.RFC3339),
		Assets: []githubReleaseAsset{{Name: "codex-package-x86_64-unknown-linux-musl.tar.gz", BrowserDownloadURL: newURL, Digest: "sha256:" + tarballSHA}},
	}})
	a2.autoUpdateHTTPClient = func() *http.Client {
		return &http.Client{Transport: staticTransport{fn: func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(releasesJSON)), Header: http.Header{}}, nil
		}}}
	}
	a2.proposalHTTPClient = func(string) *http.Client {
		return &http.Client{Transport: staticTransport{fn: func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(tarballBytes)), Header: http.Header{}}, nil
		}}}
	}
	a2.proposalMMXValidate = func(context.Context, string) error { return nil }
	// Fail the first mmx run (deploy), succeed on the second (rollback).
	marker := filepath.Join(t.TempDir(), "first-failed")
	a2.triageAgent.mmxSearchPath = makeFakeAutoUpdateMMX(t, fmt.Sprintf(`if [ ! -f %q ]; then touch %q; echo "unpack failed" >&2; exit 1; fi; exit 0`, marker, marker))

	upd, err := a2.RunCodingAgentAutoUpdateNow(t.Context(), admin2)
	if err != nil || upd.Status != autoUpdateStatusRolledBack || upd.RollbackCommit == "" {
		t.Fatalf("expected clean rollback after deploy failure, got err=%v upd=%+v", err, upd)
	}
	originBytes, ok, err := systemsrepository.FileContentAtCommit(t.Context(), repoDir2, upd.RollbackCommit, "mmx_project_settings.yml", 4<<20)
	if err != nil || !ok {
		t.Fatalf("read reverted settings: ok=%v err=%v", ok, err)
	}
	if pin, err := readCodingAgentPinFromMMXProjectSettings(originBytes, autoUpdateProgramCodex); err != nil || pin.Version != "0.171.0" {
		t.Fatalf("expected rolled back pin 0.171.0, got %+v err=%v", pin, err)
	}

	// 3. When BOTH deploy AND rollback fail, MMHotline opens a real SOS incident!
	a3, admin3, _ := newAutoUpdateTestApp(t, now)
	_, _ = setupAutoUpdateTestRepo(t, a3, true)
	a3.autoUpdateHTTPClient = a2.autoUpdateHTTPClient
	a3.proposalHTTPClient = a2.proposalHTTPClient
	a3.proposalMMXValidate = func(context.Context, string) error { return nil }
	a3.triageAgent.mmxSearchPath = makeFakeAutoUpdateMMX(t, `echo "mmx failed" >&2; exit 1`)

	upd3, err := a3.RunCodingAgentAutoUpdateNow(t.Context(), admin3)
	if err == nil || upd3.Status != autoUpdateStatusFailed {
		t.Fatalf("expected failed status when rollback also fails, got err=%v upd=%+v", err, upd3)
	}
	if count := countRows(t, a3, `SELECT count(*) FROM alerts WHERE severity='sos'`); count != 1 {
		t.Fatalf("expected 1 SOS alert when rollback fails, got %d", count)
	}
	if count := countRows(t, a3, `SELECT count(*) FROM incidents WHERE status='open'`); count != 1 {
		t.Fatalf("expected 1 open SOS incident when rollback fails, got %d", count)
	}
}

func TestUpgradeFormat10To11PreservesAllForeignKeysAndRows(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	store := a.Store

	// Seed a format-10 database with rows referencing triage_agent_runs.
	if _, err := store.db.Exec(`
		PRAGMA foreign_keys=OFF;
		DROP TABLE coding_agent_auto_updates;
		CREATE TABLE triage_agent_runs_f10 (` + triageAgentRunsTableColumnsFormat10 + `);
		DROP TABLE triage_agent_runs;
		ALTER TABLE triage_agent_runs_f10 RENAME TO triage_agent_runs;
		` + triageAgentRunsStartedAtIndex + `
		INSERT INTO triage_agent_runs(id,purpose,coding_agent,credential_type,state,started_at,started_by)
		VALUES('run-10','proposal_prep','codex','api_key','finished',100,'MMHotline');
		PRAGMA user_version=10;
		PRAGMA foreign_keys=ON;
	`); err != nil {
		t.Fatal(err)
	}

	if err := upgradeDatabaseFormat(store.db); err != nil {
		t.Fatalf("upgrade 10->11 failed: %v", err)
	}
	var format int
	if err := store.db.QueryRow(`PRAGMA user_version`).Scan(&format); err != nil || format != currentDatabaseFormat() {
		t.Fatalf("expected format %d, got %d err=%v", currentDatabaseFormat(), format, err)
	}
	// Existing row preserved.
	var purpose string
	if err := store.db.QueryRow(`SELECT purpose FROM triage_agent_runs WHERE id='run-10'`).Scan(&purpose); err != nil || purpose != "proposal_prep" {
		t.Fatalf("existing row lost: purpose=%q err=%v", purpose, err)
	}
	// New purpose and new table work.
	if _, err := store.db.Exec(`INSERT INTO triage_agent_runs(id,purpose,coding_agent,credential_type,state,started_at,started_by) VALUES('run-11','auto_update_smoke_check','codex','api_key','running',200,'MMHotline')`); err != nil {
		t.Fatalf("insert auto_update_smoke_check failed: %v", err)
	}
	if _, err := store.db.Exec(`INSERT INTO coding_agent_auto_updates(id,program,from_version,to_version,status,started_at) VALUES('u-1','codex','0.171.0','0.177.1','applied',200)`); err != nil {
		t.Fatalf("insert coding_agent_auto_updates failed: %v", err)
	}
}

func TestGeminiAutoUpdateCooldownRetentionVerifyAndDashboard(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	a, admin, runs := newAutoUpdateTestApp(t, now)
	repoDir, _ := setupAutoUpdateTestRepo(t, a, true)

	// Switch repo settings and triage_agent_setup to gemini.
	const geminiPinSettings = `project_name: example
vars:
  stack_software:
    gemini:
      version: "1.5.30"
      download_url: https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-100/linux-x64/cli_linux_x64.tar.gz
      sha256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
`
	if err := os.WriteFile(filepath.Join(repoDir, "mmx_project_settings.yml"), []byte(geminiPinSettings), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, repoDir, "add", "mmx_project_settings.yml")
	testGit(t, repoDir, "commit", "--quiet", "-m", "Add gemini pin")
	testGit(t, repoDir, "push", "--quiet", "origin", "main")
	if _, err := a.checkCommitsThrough(t.Context(), testGit(t, repoDir, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.db.Exec(`UPDATE triage_agent_setup SET coding_agent='gemini', model='gemini-3.1-pro' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.db.Exec(`INSERT OR REPLACE INTO settings_file_parts(part,applied_fingerprint,applied_at,applied_values,failure_reason,failed_at,notes) VALUES(?, 'fp', ?, '{"every_days":7,"min_release_age_hours":72}', '', 0, '')`, autoUpdateCodingAgentPartName, now.Unix()); err != nil {
		t.Fatal(err)
	}

	tarball31 := []byte("fake-agy-1.5.31-tarball")
	h512_31 := sha512.Sum512(tarball31)
	h256_31 := sha256.Sum256(tarball31)
	url31 := "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.31-200/linux-x64/cli_linux_x64.tar.gz"
	pub31 := now.Add(-10 * time.Hour) // still inside 72h cooldown (eligible at now+62h)

	tarball32 := []byte("fake-agy-1.5.32-tarball")
	h512_32 := sha512.Sum512(tarball32)
	url32 := "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.32-300/linux-x64/cli_linux_x64.tar.gz"

	var manifestMu sync.Mutex
	curManifest := antigravityManifest{Version: "1.5.31", URL: url31, SHA512: hex.EncodeToString(h512_31[:])}
	failManifest := false
	pubByURL := map[string]time.Time{url31: pub31}
	bodyByURL := map[string][]byte{url31: tarball31, url32: tarball32}

	transport := staticTransport{fn: func(req *http.Request) (*http.Response, error) {
		manifestMu.Lock()
		defer manifestMu.Unlock()
		if req.URL.String() == antigravityLinuxManifestURL {
			if failManifest {
				return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader("upstream 502"))}, nil
			}
			raw, _ := json.Marshal(curManifest)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}
		if req.Method == http.MethodHead {
			pub, ok := pubByURL[req.URL.String()]
			if !ok {
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Last-Modified": []string{pub.UTC().Format(http.TimeFormat)}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}
		if body, ok := bodyByURL[req.URL.String()]; ok {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
	}}
	a.autoUpdateHTTPClient = func() *http.Client { return &http.Client{Transport: transport} }
	a.proposalHTTPClient = func(string) *http.Client { return &http.Client{Transport: transport} }
	a.proposalMMXValidate = func(context.Context, string) error { return nil }
	a.triageAgent.mmxSearchPath = makeFakeAutoUpdateMMX(t, "exit 0")

	// Step 1: 1.5.31 is inside cooldown -> up_to_date row retains candidate 1.5.31
	// and nextCodingAgentAutoUpdateDeadline wakes at pub31 + 72h (not 7 days).
	upd1, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	if err != nil {
		t.Fatalf("first check failed: %v", err)
	}
	if upd1.Status != autoUpdateStatusUpToDate || upd1.CandidateVersion != "1.5.31" || upd1.CandidateEligibleAt == nil {
		t.Fatalf("expected waiting candidate 1.5.31, got %+v", upd1)
	}
	wantEligible := pub31.Add(72 * time.Hour)
	if !upd1.CandidateEligibleAt.Equal(wantEligible) {
		t.Fatalf("CandidateEligibleAt = %v, want %v", upd1.CandidateEligibleAt, wantEligible)
	}
	if err := a.Store.WithTransaction(t.Context(), func(tx *sql.Tx) error {
		dl, err := a.nextCodingAgentAutoUpdateDeadline(t.Context(), tx, now)
		if err != nil {
			return err
		}
		if !dl.Equal(wantEligible) {
			t.Fatalf("next deadline = %v, want cooldown end %v", dl, wantEligible)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Step 1b: A transient manifest fetch failure while 1.5.31 is waiting must
	// preserve the retained waiting candidate on the failed row so the retry
	// after cooldown still promotes 1.5.31 rather than forgetting it.
	manifestMu.Lock()
	failManifest = true
	manifestMu.Unlock()
	a.Now = func() time.Time { return now.Add(time.Hour) }
	if failedCheck, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin); err == nil || failedCheck.Status != autoUpdateStatusFailed || failedCheck.CandidateVersion != "1.5.31" {
		t.Fatalf("expected failed check to retain candidate 1.5.31, got upd=%+v err=%v", failedCheck, err)
	}
	manifestMu.Lock()
	failManifest = false
	manifestMu.Unlock()

	// Step 2: Advance clock past 1.5.31's cooldown, while upstream has ALREADY
	// shipped a brand-new 1.5.32 that is still inside cooldown! The retained
	// 1.5.31 candidate must be promoted (preventing single-latest starvation),
	// verified by SHA-512, pinned by SHA-256, deployed, and smoke-checked.
	later := wantEligible.Add(time.Minute)
	a.Now = func() time.Time { return later }
	manifestMu.Lock()
	curManifest = antigravityManifest{Version: "1.5.32", URL: url32, SHA512: hex.EncodeToString(h512_32[:])}
	pubByURL[url32] = later.Add(-2 * time.Hour)
	manifestMu.Unlock()

	var sandboxGotSmokeCheck bool
	var wg sync.WaitGroup
	wg.Go(func() {
		run := <-runs
		if run.request.CodingAgent != "gemini" || !run.request.NewEmptyHome {
			t.Errorf("unexpected smoke-check sandbox request: %+v", run.request)
		}
		sandboxGotSmokeCheck = true
		sendTriageEvent(t, run, triageagent.Event{Event: "finished", Answer: triageAgentTestSentence})
	})

	upd2, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	wg.Wait()
	if err != nil {
		t.Fatalf("second check failed: %v", err)
	}
	if !sandboxGotSmokeCheck {
		t.Fatal("expected sandbox smoke check to run for Gemini")
	}
	if upd2.Status != autoUpdateStatusApplied || upd2.ToVersion != "1.5.31" || upd2.ToSHA256 != hex.EncodeToString(h256_31[:]) {
		t.Fatalf("expected applied 1.5.31 with computed sha256, got %+v", upd2)
	}

	// Dashboard view must show Gemini's applied auto-update (not Codex's).
	state, err := a.TriageAgentState(t.Context(), admin)
	if err != nil {
		t.Fatal(err)
	}
	if state.LatestAutoUpdate == nil || state.LatestAutoUpdate.Program != autoUpdateProgramGemini || state.LatestAutoUpdate.Status != autoUpdateStatusApplied {
		t.Fatalf("expected Gemini LatestAutoUpdate in TriageAgentState, got %+v", state.LatestAutoUpdate)
	}

	// Open software finding mentioning Gemini/agy 1.5.31 must be superseded.
	if !isCodingAgentFindingSupersededByAutoUpdate("Gemini (agy) 1.5.31 fixes a security issue", &upd2) {
		t.Fatal("expected Gemini 1.5.31 finding to be superseded by applied 1.5.31 update")
	}
	if isCodingAgentFindingSupersededByAutoUpdate("Gemini (agy) 1.5.32 fixes a security issue", &upd2) {
		t.Fatal("did not expect Gemini 1.5.32 finding to be superseded by 1.5.31")
	}
}

func TestGrokAutoUpdateGoogHashVerificationAndApply(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	a, admin, runs := newAutoUpdateTestApp(t, now)
	repoDir, _ := setupAutoUpdateTestRepo(t, a, true)

	const grokPinSettings = `project_name: example
vars:
  stack_software:
    grok:
      version: "1.0.112"
      download_url: https://x.ai/cli/grok-1.0.112-linux-x86_64.zst
      sha256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
`
	if err := os.WriteFile(filepath.Join(repoDir, "mmx_project_settings.yml"), []byte(grokPinSettings), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, repoDir, "add", "mmx_project_settings.yml")
	testGit(t, repoDir, "commit", "--quiet", "-m", "Add grok pin")
	testGit(t, repoDir, "push", "--quiet", "origin", "main")
	if _, err := a.checkCommitsThrough(t.Context(), testGit(t, repoDir, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.db.Exec(`UPDATE triage_agent_setup SET coding_agent='grok', model='grok-4.7' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.db.Exec(`INSERT OR REPLACE INTO settings_file_parts(part,applied_fingerprint,applied_at,applied_values,failure_reason,failed_at,notes) VALUES(?, 'fp', ?, '{"every_days":7,"min_release_age_hours":72}', '', 0, '')`, autoUpdateCodingAgentPartName, now.Unix()); err != nil {
		t.Fatal(err)
	}

	zstBody := []byte("fake-grok-1.0.113-zst-payload")
	goodMD5 := md5.Sum(zstBody)
	goodSHA256 := sha256.Sum256(zstBody)
	badMD5 := md5.Sum([]byte("corrupted"))
	url113 := "https://x.ai/cli/grok-1.0.113-linux-x86_64.zst"
	pub113 := now.Add(-96 * time.Hour)

	var headerMu sync.Mutex
	headerMode := "missing"
	transport := staticTransport{fn: func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == grokStableChannelURL {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("1.0.113\n")),
			}, nil
		}
		if req.URL.String() == url113 && req.Method == http.MethodHead {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Last-Modified": []string{pub113.UTC().Format(http.TimeFormat)}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}
		if req.URL.String() == url113 {
			headerMu.Lock()
			mode := headerMode
			headerMu.Unlock()
			hdr := http.Header{}
			switch mode {
			case "missing":
				hdr.Set("X-Goog-Hash", "crc32c=AAAA")
			case "corrupt":
				hdr.Set("X-Goog-Hash", "crc32c=AAAA, md5="+base64.StdEncoding.EncodeToString(badMD5[:]))
			default:
				hdr.Set("X-Goog-Hash", "crc32c=AAAA, md5="+base64.StdEncoding.EncodeToString(goodMD5[:]))
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(zstBody)),
			}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
	}}
	a.autoUpdateHTTPClient = func() *http.Client { return &http.Client{Transport: transport} }
	a.proposalHTTPClient = func(string) *http.Client { return &http.Client{Transport: transport} }
	a.proposalMMXValidate = func(context.Context, string) error { return nil }
	a.triageAgent.mmxSearchPath = makeFakeAutoUpdateMMX(t, "exit 0")

	// Missing MD5 in x-goog-hash must be refused before touching Git.
	if upd, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin); err == nil || upd.Status != autoUpdateStatusFailed || !strings.Contains(upd.ErrorMessage, "missing required x-goog-hash md5") {
		t.Fatalf("expected missing md5 failure, got upd=%+v err=%v", upd, err)
	}

	// Corrupted transfer (x-goog-hash MD5 mismatch) must fail cleanly before touching Git.
	headerMu.Lock()
	headerMode = "corrupt"
	headerMu.Unlock()
	if upd, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin); err == nil || upd.Status != autoUpdateStatusFailed || !strings.Contains(upd.ErrorMessage, "MD5 mismatch") {
		t.Fatalf("expected MD5 mismatch failure, got upd=%+v err=%v", upd, err)
	}

	// Clean transfer succeeds, pins computed SHA-256, deploys, and runs sandbox smoke check.
	headerMu.Lock()
	headerMode = "good"
	headerMu.Unlock()

	var wg sync.WaitGroup
	wg.Go(func() {
		run := <-runs
		if run.request.CodingAgent != "grok" || !run.request.NewEmptyHome {
			t.Errorf("unexpected smoke-check sandbox request: %+v", run.request)
		}
		sendTriageEvent(t, run, triageagent.Event{Event: "finished", Answer: triageAgentTestSentence})
	})
	upd, err := a.RunCodingAgentAutoUpdateNow(t.Context(), admin)
	wg.Wait()
	if err != nil {
		t.Fatalf("grok auto-update failed: %v", err)
	}
	if upd.Status != autoUpdateStatusApplied || upd.ToVersion != "1.0.113" || upd.ToSHA256 != hex.EncodeToString(goodSHA256[:]) {
		t.Fatalf("unexpected grok auto-update: %+v", upd)
	}
	if !isCodingAgentFindingSupersededByAutoUpdate("Grok 1.0.113 is available", &upd) {
		t.Fatal("expected Grok 1.0.113 finding to be superseded")
	}
}
