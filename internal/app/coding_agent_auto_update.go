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
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"mmhotline/internal/systemsrepository"
	"mmhotline/internal/triageagent"
)

const codingAgentAutoUpdatesFormat11Schema = `
CREATE TABLE coding_agent_auto_updates (
 id TEXT PRIMARY KEY,
 program TEXT NOT NULL,
 from_version TEXT NOT NULL,
 from_download_url TEXT NOT NULL DEFAULT '',
 from_sha256 TEXT NOT NULL DEFAULT '',
 to_version TEXT NOT NULL,
 to_download_url TEXT NOT NULL DEFAULT '',
 to_sha256 TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL CHECK(status IN ('checking','pushing','deploying','verifying','rolling_back','up_to_date','applied','rolled_back','failed')),
 applied_commit_id TEXT NOT NULL DEFAULT '',
 rollback_commit_id TEXT NOT NULL DEFAULT '',
 smoke_check_run_id TEXT NOT NULL DEFAULT '',
 detail TEXT NOT NULL DEFAULT '',
 error_message TEXT NOT NULL DEFAULT '',
 started_at INTEGER NOT NULL,
 ended_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX coding_agent_auto_updates_program_started_at ON coding_agent_auto_updates(program, started_at DESC);
CREATE INDEX coding_agent_auto_updates_program_version_status ON coding_agent_auto_updates(program, to_version, status);
`

const codingAgentAutoUpdatesSchema = `
CREATE TABLE coding_agent_auto_updates (
 id TEXT PRIMARY KEY,
 program TEXT NOT NULL,
 from_version TEXT NOT NULL,
 from_download_url TEXT NOT NULL DEFAULT '',
 from_sha256 TEXT NOT NULL DEFAULT '',
 to_version TEXT NOT NULL,
 to_download_url TEXT NOT NULL DEFAULT '',
 to_sha256 TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL CHECK(status IN ('checking','pushing','deploying','verifying','rolling_back','up_to_date','applied','rolled_back','failed')),
 applied_commit_id TEXT NOT NULL DEFAULT '',
 rollback_commit_id TEXT NOT NULL DEFAULT '',
 smoke_check_run_id TEXT NOT NULL DEFAULT '',
 detail TEXT NOT NULL DEFAULT '',
 error_message TEXT NOT NULL DEFAULT '',
 started_at INTEGER NOT NULL,
 ended_at INTEGER NOT NULL DEFAULT 0,
 candidate_version TEXT NOT NULL DEFAULT '',
 candidate_download_url TEXT NOT NULL DEFAULT '',
 candidate_expected_digest TEXT NOT NULL DEFAULT '',
 candidate_eligible_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX coding_agent_auto_updates_program_started_at ON coding_agent_auto_updates(program, started_at DESC);
CREATE INDEX coding_agent_auto_updates_program_version_status ON coding_agent_auto_updates(program, to_version, status);
`

const (
	autoUpdateCodingAgentPartName       = "triage_agent.auto_update_coding_agent"
	autoUpdateCodingAgentActor          = "coding_agent_auto_update"
	autoUpdatePlaybookPath              = "playbooks/update_coding_agent.yml"
	autoUpdateProgramCodex              = "codex"
	autoUpdateProgramGemini             = "gemini"
	autoUpdateProgramGrok               = "grok"
	antigravityLinuxManifestURL         = "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_amd64.json"
	grokStableChannelURL                = "https://x.ai/cli/stable"
	maxAutoUpdateManifestBytes          = 64 << 10
	defaultAutoUpdateEveryDays          = 7
	minAutoUpdateEveryDays              = 1
	maxAutoUpdateEveryDays              = 365
	defaultAutoUpdateMinReleaseAgeHours = 72
	minAutoUpdateMinReleaseAgeHours     = 0
	maxAutoUpdateMinReleaseAgeHours     = 720

	autoUpdateStatusChecking    = "checking"
	autoUpdateStatusPushing     = "pushing"
	autoUpdateStatusDeploying   = "deploying"
	autoUpdateStatusVerifying   = "verifying"
	autoUpdateStatusRollingBack = "rolling_back"
	autoUpdateStatusUpToDate    = "up_to_date"
	autoUpdateStatusApplied     = "applied"
	autoUpdateStatusRolledBack  = "rolled_back"
	autoUpdateStatusFailed      = "failed"

	autoUpdateAPITimeout                        = 60 * time.Second
	maxGitHubReleasesPageBytes                  = 32 << 20
	autoUpdateGitHubReleasesPerPage             = 25
	autoUpdateGitHubReleasesMaxPages            = 4
	maxChecksumAssetBytes                       = 1 << 20
	autoUpdateTransientRetryDelay               = 6 * time.Hour
	autoUpdateBusyRetryDelay                    = 1 * time.Minute
	autoUpdateRefusedRetryDelay                 = 5 * time.Minute
	autoUpdateSmokeCheckStoppedForTriageSession = "MMHotline stopped the coding agent update smoke check because a triage session needed the agent. MMHotline will retry the smoke check once the triage session ends."
)

var (
	simpleSemverPattern         = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	semverTokenInTextPattern    = regexp.MustCompile(`\b(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\b`)
	codexWordPattern            = regexp.MustCompile(`(?i)\bcodex\b`)
	geminiWordPattern           = regexp.MustCompile(`(?i)\b(gemini|agy|antigravity)\b`)
	grokWordPattern             = regexp.MustCompile(`(?i)\bgrok\b`)
	sha512HexPattern            = regexp.MustCompile(`^[0-9a-f]{128}$`)
	autoUpdateLimitNodesPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}(,[A-Za-z0-9][A-Za-z0-9_.-]{0,62}){0,15}$`)
)

// codingAgentAutoUpdateRuntime guards in-process auto-update goroutines so
// only one check/update runs at a time and shutdown drains cleanly.
type codingAgentAutoUpdateRuntime struct {
	mu             sync.Mutex
	inFlight       bool
	retryNotBefore time.Time
	wg             sync.WaitGroup
}

// CodingAgentAutoUpdateSettings is the normalized auto-update configuration
// stored in settings_file_parts.
type CodingAgentAutoUpdateSettings struct {
	EveryDays          int    `json:"every_days"`
	MinReleaseAgeHours int    `json:"min_release_age_hours"`
	LimitNodes         string `json:"limit_nodes,omitempty"`
}

func normalizeAutoUpdateCodingAgentSettings(s SettingsAutoUpdateCodingAgent) CodingAgentAutoUpdateSettings {
	everyDays := defaultAutoUpdateEveryDays
	if s.EveryDays != nil {
		everyDays = *s.EveryDays
	}
	minAge := defaultAutoUpdateMinReleaseAgeHours
	if s.MinReleaseAgeHours != nil {
		minAge = *s.MinReleaseAgeHours
	}
	return CodingAgentAutoUpdateSettings{
		EveryDays:          everyDays,
		MinReleaseAgeHours: minAge,
		LimitNodes:         strings.TrimSpace(s.LimitNodes),
	}
}

func (s CodingAgentAutoUpdateSettings) Description() string {
	cadence := fmt.Sprintf("every %s", countedNoun(s.EveryDays, "day", "days"))
	if s.EveryDays == 7 {
		cadence = "weekly"
	} else if s.EveryDays == 1 {
		cadence = "daily"
	}
	cooldown := "no release cooldown"
	if s.MinReleaseAgeHours > 0 {
		cooldown = fmt.Sprintf("%s release cooldown", countedNoun(s.MinReleaseAgeHours, "hour", "hours"))
	}
	desc := fmt.Sprintf("Automatic coding agent updates: %s, %s", cadence, cooldown)
	if s.LimitNodes != "" {
		desc += fmt.Sprintf(", limit nodes %s", s.LimitNodes)
	}
	return desc
}

func checkAutoUpdateCodingAgentSettings(s SettingsAutoUpdateCodingAgent, codingAgent string, problems *settingsProblems) {
	if s.EveryDays != nil && (*s.EveryDays < minAutoUpdateEveryDays || *s.EveryDays > maxAutoUpdateEveryDays) {
		problems.add("triage_agent.auto_update_coding_agent.every_days", fmt.Sprintf("must be a whole number of days from %d to %d", minAutoUpdateEveryDays, maxAutoUpdateEveryDays))
	}
	if s.MinReleaseAgeHours != nil && (*s.MinReleaseAgeHours < minAutoUpdateMinReleaseAgeHours || *s.MinReleaseAgeHours > maxAutoUpdateMinReleaseAgeHours) {
		problems.add("triage_agent.auto_update_coding_agent.min_release_age_hours", fmt.Sprintf("must be a whole number of hours from %d to %d", minAutoUpdateMinReleaseAgeHours, maxAutoUpdateMinReleaseAgeHours))
	}
	if limit := strings.TrimSpace(s.LimitNodes); limit != "" && !autoUpdateLimitNodesPattern.MatchString(limit) {
		problems.add("triage_agent.auto_update_coding_agent.limit_nodes", "must be a valid comma-separated list of server names (such as util01)")
	}
	if codingAgent == "claude_code" {
		problems.note("triage_agent.auto_update_coding_agent", "Claude Code updates through Anthropic's apt repository, so MMHotline's automatic coding agent updater is a no-op while triage_agent.coding_agent is claude_code.")
	}
}

var settingsAutoUpdateCodingAgentPart = settingsFilePart{
	name: autoUpdateCodingAgentPartName,
	value: triageAgentValue(func(agent SettingsTriageAgent) any {
		if agent.AutoUpdateCodingAgent == nil {
			return nil
		}
		return normalizeAutoUpdateCodingAgentSettings(*agent.AutoUpdateCodingAgent)
	}),
	apply:       func(context.Context, *App, Settings) error { return nil },
	keepsValues: true,
}

func appliedAutoUpdateCodingAgent(ctx context.Context, tx rowQuerier) (*CodingAgentAutoUpdateSettings, error) {
	var cfg CodingAgentAutoUpdateSettings
	ok, err := appliedSettingsValue(ctx, tx, autoUpdateCodingAgentPartName, &cfg)
	if err != nil || !ok {
		return nil, err
	}
	if cfg.EveryDays < minAutoUpdateEveryDays || cfg.EveryDays > maxAutoUpdateEveryDays {
		cfg.EveryDays = defaultAutoUpdateEveryDays
	}
	if cfg.MinReleaseAgeHours < minAutoUpdateMinReleaseAgeHours || cfg.MinReleaseAgeHours > maxAutoUpdateMinReleaseAgeHours {
		cfg.MinReleaseAgeHours = defaultAutoUpdateMinReleaseAgeHours
	}
	return &cfg, nil
}

// upgradeForCodingAgentAutoUpdate is database format 11: widens
// triage_agent_runs.purpose to allow 'auto_update_smoke_check' and creates
// coding_agent_auto_updates and its indexes.
func upgradeForCodingAgentAutoUpdate(tx *sql.Tx) error {
	for _, statement := range []string{
		`CREATE TABLE triage_agent_runs_new (` + triageAgentRunsTableColumns + `)`,
		`INSERT INTO triage_agent_runs_new(` + triageAgentRunsColumnNames + `) SELECT ` + triageAgentRunsColumnNames + ` FROM triage_agent_runs`,
		`DROP TABLE triage_agent_runs`,
		`ALTER TABLE triage_agent_runs_new RENAME TO triage_agent_runs`,
		triageAgentRunsStartedAtIndex,
		codingAgentAutoUpdatesFormat11Schema,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

// upgradeForAutoUpdateWaitingCandidates is database format 12: adds waiting
// candidate columns on coding_agent_auto_updates so single-latest release
// feeds (such as Gemini's manifest and Grok's stable channel) retain a
// discovered release across its cooldown window without starvation.
func upgradeForAutoUpdateWaitingCandidates(tx *sql.Tx) error {
	for _, statement := range []string{
		`ALTER TABLE coding_agent_auto_updates ADD COLUMN candidate_version TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE coding_agent_auto_updates ADD COLUMN candidate_download_url TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE coding_agent_auto_updates ADD COLUMN candidate_expected_digest TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE coding_agent_auto_updates ADD COLUMN candidate_eligible_at INTEGER NOT NULL DEFAULT 0`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

// CodingAgentAutoUpdate records one automatic coding-agent update attempt or check.
type CodingAgentAutoUpdate struct {
	ID                      string     `json:"id"`
	Program                 string     `json:"program"`
	FromVersion             string     `json:"from_version"`
	FromDownloadURL         string     `json:"from_download_url,omitempty"`
	FromSHA256              string     `json:"from_sha256,omitempty"`
	ToVersion               string     `json:"to_version"`
	ToDownloadURL           string     `json:"to_download_url,omitempty"`
	ToSHA256                string     `json:"to_sha256,omitempty"`
	Status                  string     `json:"status"`
	AppliedCommitID         string     `json:"applied_commit_id,omitempty"`
	RollbackCommit          string     `json:"rollback_commit_id,omitempty"`
	SmokeCheckRunID         string     `json:"smoke_check_run_id,omitempty"`
	Detail                  string     `json:"detail,omitempty"`
	ErrorMessage            string     `json:"error_message,omitempty"`
	StartedAt               time.Time  `json:"started_at"`
	EndedAt                 *time.Time `json:"ended_at,omitempty"`
	CandidateVersion        string     `json:"candidate_version,omitempty"`
	CandidateDownloadURL    string     `json:"candidate_download_url,omitempty"`
	CandidateExpectedDigest string     `json:"candidate_expected_digest,omitempty"`
	CandidateEligibleAt     *time.Time `json:"candidate_eligible_at,omitempty"`
}

func (u CodingAgentAutoUpdate) InProgress() bool {
	switch u.Status {
	case autoUpdateStatusChecking, autoUpdateStatusPushing, autoUpdateStatusDeploying, autoUpdateStatusVerifying, autoUpdateStatusRollingBack:
		return true
	default:
		return false
	}
}

func (u CodingAgentAutoUpdate) StateLabel() string {
	switch u.Status {
	case autoUpdateStatusChecking:
		return "Checking for updates"
	case autoUpdateStatusPushing:
		return "Pushing pin update"
	case autoUpdateStatusDeploying:
		return "Installing update"
	case autoUpdateStatusVerifying:
		return "Running smoke check"
	case autoUpdateStatusRollingBack:
		return "Rolling back"
	case autoUpdateStatusUpToDate:
		return "Up to date"
	case autoUpdateStatusApplied:
		return "Applied"
	case autoUpdateStatusRolledBack:
		return "Rolled back"
	case autoUpdateStatusFailed:
		return "Failed"
	default:
		return u.Status
	}
}

const codingAgentAutoUpdateColumns = `id,program,from_version,from_download_url,from_sha256,to_version,to_download_url,to_sha256,status,applied_commit_id,rollback_commit_id,smoke_check_run_id,detail,error_message,started_at,ended_at,candidate_version,candidate_download_url,candidate_expected_digest,candidate_eligible_at`

func scanCodingAgentAutoUpdate(scanner interface{ Scan(...any) error }) (CodingAgentAutoUpdate, error) {
	var u CodingAgentAutoUpdate
	var startedAt, endedAt, candidateEligibleAt int64
	if err := scanner.Scan(
		&u.ID, &u.Program, &u.FromVersion, &u.FromDownloadURL, &u.FromSHA256,
		&u.ToVersion, &u.ToDownloadURL, &u.ToSHA256, &u.Status,
		&u.AppliedCommitID, &u.RollbackCommit, &u.SmokeCheckRunID,
		&u.Detail, &u.ErrorMessage, &startedAt, &endedAt,
		&u.CandidateVersion, &u.CandidateDownloadURL, &u.CandidateExpectedDigest, &candidateEligibleAt,
	); err != nil {
		return CodingAgentAutoUpdate{}, err
	}
	if startedAt > 0 {
		u.StartedAt = time.Unix(startedAt, 0).UTC()
	}
	if endedAt > 0 {
		t := time.Unix(endedAt, 0).UTC()
		u.EndedAt = &t
	}
	if candidateEligibleAt > 0 {
		t := time.Unix(candidateEligibleAt, 0).UTC()
		u.CandidateEligibleAt = &t
	}
	return u, nil
}

func latestAnyCodingAgentAutoUpdate(ctx context.Context, tx rowQuerier) (*CodingAgentAutoUpdate, error) {
	u, err := scanCodingAgentAutoUpdate(tx.QueryRowContext(ctx,
		`SELECT `+codingAgentAutoUpdateColumns+` FROM coding_agent_auto_updates ORDER BY started_at DESC, id DESC LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func latestCodingAgentAutoUpdate(ctx context.Context, tx rowQuerier, program string) (*CodingAgentAutoUpdate, error) {
	u, err := scanCodingAgentAutoUpdate(tx.QueryRowContext(ctx,
		`SELECT `+codingAgentAutoUpdateColumns+` FROM coding_agent_auto_updates WHERE program=? ORDER BY started_at DESC, id DESC LIMIT 1`, program))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func latestAppliedCodingAgentAutoUpdates(ctx context.Context, tx rowQuerier) (map[string]*CodingAgentAutoUpdate, error) {
	out := make(map[string]*CodingAgentAutoUpdate, len(autoUpdateProgramSpecs))
	for _, spec := range autoUpdateProgramSpecs {
		u, err := latestAppliedCodingAgentAutoUpdate(ctx, tx, spec.program)
		if err != nil {
			return nil, err
		}
		if u != nil {
			out[spec.program] = u
		}
	}
	return out, nil
}

func latestAppliedCodingAgentAutoUpdate(ctx context.Context, tx rowQuerier, program string) (*CodingAgentAutoUpdate, error) {
	u, err := scanCodingAgentAutoUpdate(tx.QueryRowContext(ctx,
		`SELECT `+codingAgentAutoUpdateColumns+` FROM coding_agent_auto_updates WHERE program=? AND status=? ORDER BY ended_at DESC, started_at DESC LIMIT 1`, program, autoUpdateStatusApplied))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func unfinishedCodingAgentAutoUpdate(ctx context.Context, tx rowQuerier, program string) (*CodingAgentAutoUpdate, error) {
	u, err := scanCodingAgentAutoUpdate(tx.QueryRowContext(ctx,
		`SELECT `+codingAgentAutoUpdateColumns+` FROM coding_agent_auto_updates WHERE program=? AND status IN ('pushing','deploying','verifying','rolling_back') ORDER BY started_at DESC, id DESC LIMIT 1`, program))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func periodCodingAgentAutoUpdates(ctx context.Context, tx *sql.Tx, start, end time.Time) ([]CodingAgentAutoUpdate, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+codingAgentAutoUpdateColumns+` FROM coding_agent_auto_updates WHERE status IN ('applied','rolled_back') AND ended_at >= ? AND ended_at <= ? ORDER BY ended_at ASC, id ASC`,
		start.Unix(), end.Unix())
	if err != nil {
		return nil, err
	}
	var out []CodingAgentAutoUpdate
	for rows.Next() {
		u, err := scanCodingAgentAutoUpdate(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, u)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// failCheckingAutoUpdatesCutByRestart marks rows that were only in the initial
// read-only 'checking' phase when MMHotline stopped as failed. Rows in
// 'pushing', 'deploying', 'verifying', or 'rolling_back' stay untouched so the
// background loop reconciles them cleanly after restart.
func failCheckingAutoUpdatesCutByRestart(ctx context.Context, tx *sql.Tx, now time.Time) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE coding_agent_auto_updates SET status=?, error_message=?, ended_at=? WHERE status=?`,
		autoUpdateStatusFailed, "MMHotline restarted while checking for a coding agent update.", now.Unix(), autoUpdateStatusChecking)
	return err
}

// --- Semver & GitHub Release parsing ---

type simpleSemver struct {
	Major int
	Minor int
	Patch int
}

func parseSimpleSemver(raw string) (simpleSemver, bool) {
	m := simpleSemverPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return simpleSemver{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return simpleSemver{}, false
	}
	return simpleSemver{Major: maj, Minor: min, Patch: pat}, true
}

func (a simpleSemver) Compare(b simpleSemver) int {
	if a.Major != b.Major {
		if a.Major < b.Major {
			return -1
		}
		return 1
	}
	if a.Minor != b.Minor {
		if a.Minor < b.Minor {
			return -1
		}
		return 1
	}
	if a.Patch != b.Patch {
		if a.Patch < b.Patch {
			return -1
		}
		return 1
	}
	return 0
}

func (a simpleSemver) String() string {
	return fmt.Sprintf("%d.%d.%d", a.Major, a.Minor, a.Patch)
}

// autoUpdateProgramSpec describes one pinned coding agent that MMHotline can
// automatically update through playbooks/update_coding_agent.yml.
type autoUpdateProgramSpec struct {
	program        string
	title          string
	findingPattern *regexp.Regexp
	discover       func(a *App, ctx context.Context, curPin codingAgentPin, prevWaiting *autoUpdateWaitingCandidate, minAge time.Duration, now time.Time, rolledBack map[string]bool) (autoUpdateSelection, error)
	verifyAndHash  func(a *App, ctx context.Context, cand *autoUpdateCandidate) error
}

var autoUpdateProgramSpecs = []autoUpdateProgramSpec{
	{
		program:        autoUpdateProgramCodex,
		title:          "Codex",
		findingPattern: codexWordPattern,
		discover:       discoverCodexRelease,
		verifyAndHash:  verifyGitHubReleaseArchiveSHA256,
	},
	{
		program:        autoUpdateProgramGemini,
		title:          "Gemini (Antigravity CLI, agy)",
		findingPattern: geminiWordPattern,
		discover:       discoverGeminiRelease,
		verifyAndHash:  verifyGeminiReleaseArchive,
	},
	{
		program:        autoUpdateProgramGrok,
		title:          "Grok",
		findingPattern: grokWordPattern,
		discover:       discoverGrokRelease,
		verifyAndHash:  verifyGrokReleaseBinary,
	},
}

func findAutoUpdateProgram(program string) (autoUpdateProgramSpec, bool) {
	for _, spec := range autoUpdateProgramSpecs {
		if spec.program == program {
			return spec, true
		}
	}
	return autoUpdateProgramSpec{}, false
}

func isAutoUpdatableCodingAgent(program string) bool {
	_, ok := findAutoUpdateProgram(program)
	return ok
}

func autoUpdateProgramTitle(program string) string {
	if spec, ok := findAutoUpdateProgram(program); ok {
		return spec.title
	}
	return codingAgentTitle(program)
}

func autoUpdateProgramNamesText() string {
	names := make([]string, 0, len(autoUpdateProgramSpecs))
	for _, spec := range autoUpdateProgramSpecs {
		names = append(names, spec.program)
	}
	if len(names) == 1 {
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + ", or " + names[len(names)-1]
}

// isCodingAgentFindingSupersededByAutoUpdate returns true when an open software
// finding bullet describes latestApplied.Program and every semantic version
// mentioned in that bullet is at or below the latest applied update.
func isCodingAgentFindingSupersededByAutoUpdate(finding string, latestApplied *CodingAgentAutoUpdate) bool {
	if latestApplied == nil || latestApplied.Status != autoUpdateStatusApplied {
		return false
	}
	spec, ok := findAutoUpdateProgram(latestApplied.Program)
	if !ok || spec.findingPattern == nil {
		return false
	}
	appliedVer, ok := parseSimpleSemver(latestApplied.ToVersion)
	if !ok {
		return false
	}
	if !spec.findingPattern.MatchString(finding) {
		return false
	}
	matches := semverTokenInTextPattern.FindAllString(finding, -1)
	if len(matches) == 0 {
		return false
	}
	for _, token := range matches {
		v, ok := parseSimpleSemver(token)
		if !ok {
			return false
		}
		if v.Compare(appliedVer) > 0 {
			return false
		}
	}
	return true
}

func isFindingSupersededByAnyAutoUpdate(finding string, applied map[string]*CodingAgentAutoUpdate) bool {
	for _, latest := range applied {
		if isCodingAgentFindingSupersededByAutoUpdate(finding, latest) {
			return true
		}
	}
	return false
}

// isCodexFindingSupersededByAutoUpdate is retained as a helper for Codex tests.
func isCodexFindingSupersededByAutoUpdate(finding string, latestApplied *CodingAgentAutoUpdate) bool {
	if latestApplied == nil || latestApplied.Program != autoUpdateProgramCodex {
		return false
	}
	return isCodingAgentFindingSupersededByAutoUpdate(finding, latestApplied)
}

type parsedGitHubReleaseURL struct {
	Owner     string
	Repo      string
	Tag       string
	TagPrefix string
	AssetName string
	Version   simpleSemver
}

func parseGitHubReleaseDownloadURL(rawURL, currentVersion string) (parsedGitHubReleaseURL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return parsedGitHubReleaseURL{}, fmt.Errorf("parse download_url: %w", err)
	}
	if u.Scheme != "https" || strings.ToLower(u.Hostname()) != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return parsedGitHubReleaseURL{}, errors.New("codex download_url must be an https://github.com release download URL")
	}
	cleaned := strings.Trim(path.Clean(u.Path), "/")
	segs := strings.Split(cleaned, "/")
	if len(segs) != 6 || segs[2] != "releases" || segs[3] != "download" {
		return parsedGitHubReleaseURL{}, errors.New("codex download_url must match https://github.com/<owner>/<repo>/releases/download/<tag>/<asset>")
	}
	owner, repo, tag, asset := segs[0], segs[1], segs[4], segs[5]
	if owner == "" || repo == "" || tag == "" || asset == "" {
		return parsedGitHubReleaseURL{}, errors.New("codex download_url is missing owner, repo, tag, or asset name")
	}
	curVer, ok := parseSimpleSemver(currentVersion)
	if !ok {
		return parsedGitHubReleaseURL{}, fmt.Errorf("codex version %q is not a simple X.Y.Z semantic version", currentVersion)
	}
	if !strings.HasSuffix(tag, curVer.String()) {
		return parsedGitHubReleaseURL{}, fmt.Errorf("codex release tag %q does not end with version %q", tag, curVer.String())
	}
	prefix := strings.TrimSuffix(tag, curVer.String())
	return parsedGitHubReleaseURL{
		Owner:     owner,
		Repo:      repo,
		Tag:       tag,
		TagPrefix: prefix,
		AssetName: asset,
		Version:   curVer,
	}, nil
}

type githubRelease struct {
	TagName     string               `json:"tag_name"`
	Draft       bool                 `json:"draft"`
	Prerelease  bool                 `json:"prerelease"`
	PublishedAt string               `json:"published_at"`
	Assets      []githubReleaseAsset `json:"assets"`
}

type githubReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Digest             string `json:"digest"`
}

func (a *App) gitHubReleasesHTTPClient() *http.Client {
	if a.autoUpdateHTTPClient != nil {
		return a.autoUpdateHTTPClient()
	}
	dialer := &net.Dialer{Timeout: 20 * time.Second}
	dialer.Control = func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return errAddressNotPublic
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !publicInternetAddress(ip) {
			return errAddressNotPublic
		}
		return nil
	}
	return &http.Client{
		Timeout: autoUpdateAPITimeout,
		Transport: &http.Transport{
			DialContext:            dialer.DialContext,
			Proxy:                  nil,
			TLSHandshakeTimeout:    20 * time.Second,
			ResponseHeaderTimeout:  20 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			MaxIdleConns:           1,
			IdleConnTimeout:        time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not allowed for GitHub Releases API requests")
		},
	}
}

func (a *App) fetchGitHubReleases(ctx context.Context, owner, repo string, minReleaseAge time.Duration, now time.Time) ([]githubRelease, error) {
	client := a.gitHubReleasesHTTPClient()
	var all []githubRelease
	for page := 1; page <= autoUpdateGitHubReleasesMaxPages; page++ {
		apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases?per_page=%d&page=%d", url.PathEscape(owner), url.PathEscape(repo), autoUpdateGitHubReleasesPerPage, page)
		reqCtx, cancel := context.WithTimeout(ctx, autoUpdateAPITimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, apiURL, nil)
		if err != nil {
			cancel()
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "MMHotline-Coding-Agent-Auto-Updater")
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("fetch GitHub releases for %s/%s (page %d): %w", owner, repo, page, err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			cancel()
			return nil, fmt.Errorf("fetch GitHub releases for %s/%s (page %d): HTTP %d", owner, repo, page, resp.StatusCode)
		}
		limited := &io.LimitedReader{R: resp.Body, N: maxGitHubReleasesPageBytes + 1}
		var pageReleases []githubRelease
		decErr := json.NewDecoder(limited).Decode(&pageReleases)
		_, _ = io.Copy(io.Discard, limited)
		resp.Body.Close()
		cancel()
		if limited.N == 0 {
			return nil, fmt.Errorf("GitHub releases page %d exceeded %d MiB limit", page, maxGitHubReleasesPageBytes/(1<<20))
		}
		if decErr != nil {
			return nil, fmt.Errorf("parse GitHub releases JSON (page %d): %w", page, decErr)
		}
		all = append(all, pageReleases...)
		if len(pageReleases) < autoUpdateGitHubReleasesPerPage {
			break
		}
		// Stop paging once we have reached at least one non-draft, non-prerelease
		// release older than minReleaseAge (avoiding extra GitHub API calls when
		// recent releases already cover the cooldown window).
		reachedOldStable := false
		for _, rel := range pageReleases {
			if rel.Draft || rel.Prerelease {
				continue
			}
			if publishedAt, err := time.Parse(time.RFC3339, strings.TrimSpace(rel.PublishedAt)); err == nil {
				if minReleaseAge == 0 || now.Sub(publishedAt) >= minReleaseAge {
					reachedOldStable = true
					break
				}
			}
		}
		if reachedOldStable {
			break
		}
	}
	return all, nil
}

func parseSHA256FromDigestField(digest string) (string, bool) {
	d := strings.TrimSpace(digest)
	if !strings.HasPrefix(d, "sha256:") {
		return "", false
	}
	hexSum := strings.ToLower(strings.TrimPrefix(d, "sha256:"))
	if !proposalSHA256Pattern.MatchString(hexSum) {
		return "", false
	}
	return hexSum, true
}

func parseSHA256FromChecksumsText(text, assetName string) (string, bool) {
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		if !proposalSHA256Pattern.MatchString(sum) {
			continue
		}
		fileField := strings.TrimPrefix(fields[1], "*")
		fileField = strings.TrimPrefix(fileField, "./")
		if fileField == assetName || path.Base(fileField) == assetName {
			return sum, true
		}
	}
	return "", false
}

func (a *App) fetchChecksumAssetSHA256(ctx context.Context, checksumURL, assetName string) (string, bool, error) {
	client, err := a.proposalArtifactHTTPClient(checksumURL)
	if err != nil {
		return "", false, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, autoUpdateAPITimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, checksumURL, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("User-Agent", "MMHotline-Coding-Agent-Auto-Updater")
	resp, err := client.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("checksum asset HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksumAssetBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(raw) > maxChecksumAssetBytes {
		return "", false, errors.New("checksum asset exceeded 1 MiB")
	}
	sum, ok := parseSHA256FromChecksumsText(string(raw), assetName)
	return sum, ok, nil
}

type autoUpdateCandidate struct {
	Version        string
	Semver         simpleSemver
	DownloadURL    string
	SHA256         string
	ExpectedDigest string
	PublishedAt    time.Time
}

type autoUpdateWaitingCandidate struct {
	Version        string
	DownloadURL    string
	ExpectedDigest string
	EligibleAt     time.Time
}

type autoUpdateSelection struct {
	Candidate          *autoUpdateCandidate
	WaitingCandidate   *autoUpdateWaitingCandidate
	NewestWaitingAge   string
	NewestMajorSkipped string
}

func discoverCodexRelease(a *App, ctx context.Context, curPin codingAgentPin, _ *autoUpdateWaitingCandidate, minAge time.Duration, now time.Time, rolledBack map[string]bool) (autoUpdateSelection, error) {
	parsedURL, err := parseGitHubReleaseDownloadURL(curPin.DownloadURL, curPin.Version)
	if err != nil {
		return autoUpdateSelection{}, err
	}
	releases, err := a.fetchGitHubReleases(ctx, parsedURL.Owner, parsedURL.Repo, minAge, now)
	if err != nil {
		return autoUpdateSelection{}, err
	}
	return selectAutoUpdateCandidate(
		ctx, releases, curPin.DownloadURL, parsedURL,
		minAge, now, rolledBack, a.fetchChecksumAssetSHA256,
	), nil
}

func verifyGitHubReleaseArchiveSHA256(a *App, ctx context.Context, cand *autoUpdateCandidate) error {
	return a.verifyProposalArtifactSHA256(ctx, cand.DownloadURL, cand.SHA256)
}

func (a *App) fetchReleaseLastModified(ctx context.Context, downloadURL string) (time.Time, error) {
	client, err := a.proposalArtifactHTTPClient(downloadURL)
	if err != nil {
		return time.Time{}, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, autoUpdateAPITimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodHead, downloadURL, nil)
	if err != nil {
		return time.Time{}, err
	}
	req.Header.Set("User-Agent", "MMHotline-Coding-Agent-Auto-Updater")
	resp, err := client.Do(req)
	if err != nil {
		return time.Time{}, fmt.Errorf("HEAD %s: %w", downloadURL, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf("HEAD %s: HTTP %d", downloadURL, resp.StatusCode)
	}
	lastMod := strings.TrimSpace(resp.Header.Get("Last-Modified"))
	if lastMod == "" {
		return time.Time{}, fmt.Errorf("HEAD %s: missing Last-Modified header", downloadURL)
	}
	publishedAt, err := http.ParseTime(lastMod)
	if err != nil {
		return time.Time{}, fmt.Errorf("HEAD %s: invalid Last-Modified %q: %w", downloadURL, lastMod, err)
	}
	return publishedAt.UTC(), nil
}

type antigravityManifest struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA512  string `json:"sha512"`
}

func discoverGeminiRelease(a *App, ctx context.Context, curPin codingAgentPin, prevWaiting *autoUpdateWaitingCandidate, minAge time.Duration, now time.Time, rolledBack map[string]bool) (autoUpdateSelection, error) {
	curVer, ok := parseSimpleSemver(curPin.Version)
	if !ok {
		return autoUpdateSelection{}, fmt.Errorf("gemini version %q is not a simple X.Y.Z semantic version", curPin.Version)
	}
	client := a.gitHubReleasesHTTPClient()
	reqCtx, cancel := context.WithTimeout(ctx, autoUpdateAPITimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, antigravityLinuxManifestURL, nil)
	if err != nil {
		return autoUpdateSelection{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "MMHotline-Coding-Agent-Auto-Updater")
	resp, err := client.Do(req)
	if err != nil {
		return autoUpdateSelection{}, fmt.Errorf("fetch Antigravity Linux manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return autoUpdateSelection{}, fmt.Errorf("fetch Antigravity Linux manifest: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAutoUpdateManifestBytes+1))
	if err != nil {
		return autoUpdateSelection{}, fmt.Errorf("read Antigravity Linux manifest: %w", err)
	}
	if len(raw) > maxAutoUpdateManifestBytes {
		return autoUpdateSelection{}, errors.New("Antigravity Linux manifest exceeded 64 KiB limit")
	}
	var manifest antigravityManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return autoUpdateSelection{}, fmt.Errorf("parse Antigravity Linux manifest: %w", err)
	}
	latestVer, ok := parseSimpleSemver(manifest.Version)
	if !ok {
		return autoUpdateSelection{}, fmt.Errorf("Antigravity Linux manifest version %q is not a simple X.Y.Z semantic version", manifest.Version)
	}
	sha512Sum := strings.ToLower(strings.TrimSpace(manifest.SHA512))
	if !sha512HexPattern.MatchString(sha512Sum) {
		return autoUpdateSelection{}, errors.New("Antigravity Linux manifest sha512 must be 128 lowercase hexadecimal characters")
	}
	manifestURL := strings.TrimSpace(manifest.URL)
	if err := sameUpstreamReleaseRepo(curPin.DownloadURL, manifestURL); err != nil {
		return autoUpdateSelection{}, fmt.Errorf("Antigravity Linux manifest url: %w", err)
	}
	var publishedAt time.Time
	if latestVer.Compare(curVer) > 0 && latestVer.Major == curVer.Major && !rolledBack[latestVer.String()] {
		publishedAt, err = a.fetchReleaseLastModified(ctx, manifestURL)
		if err != nil {
			return autoUpdateSelection{}, err
		}
	}
	return selectSingleLatestCandidate(
		curPin, latestVer, manifestURL, "sha512:"+sha512Sum, publishedAt,
		prevWaiting, minAge, now, rolledBack,
	), nil
}

func verifyGeminiReleaseArchive(a *App, ctx context.Context, cand *autoUpdateCandidate) error {
	expectedSHA512, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(cand.ExpectedDigest)), "sha512:")
	if !ok || !sha512HexPattern.MatchString(expectedSHA512) {
		return errors.New("missing expected sha512 digest from Antigravity manifest")
	}
	client, err := a.proposalArtifactHTTPClient(cand.DownloadURL)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, proposalDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cand.DownloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "MMHotline-Coding-Agent-Auto-Updater")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", cand.DownloadURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected HTTP status %d", cand.DownloadURL, resp.StatusCode)
	}
	h512 := sha512.New()
	h256 := sha256.New()
	n, err := io.Copy(io.MultiWriter(h512, h256), io.LimitReader(resp.Body, maxProposalArtifactBytes+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", cand.DownloadURL, err)
	}
	if n > maxProposalArtifactBytes {
		return fmt.Errorf("download %s exceeds maximum allowed size (%d MiB)", cand.DownloadURL, maxProposalArtifactBytes/(1<<20))
	}
	actualSHA512 := hex.EncodeToString(h512.Sum(nil))
	if actualSHA512 != expectedSHA512 {
		return fmt.Errorf("SHA-512 mismatch for %s: downloaded %s, manifest %s", cand.DownloadURL, actualSHA512, expectedSHA512)
	}
	cand.SHA256 = hex.EncodeToString(h256.Sum(nil))
	return nil
}

func parseGrokDownloadURLTemplate(rawURL, currentVersion string) (prefix, suffix string, err error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", "", fmt.Errorf("parse grok download_url: %w", err)
	}
	if u.Scheme != "https" || strings.ToLower(u.Hostname()) != "x.ai" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New("grok download_url must be an https://x.ai/cli/ release URL")
	}
	if !strings.HasPrefix(u.Path, "/cli/grok-") {
		return "", "", errors.New("grok download_url must start with https://x.ai/cli/grok-")
	}
	marker := "grok-" + currentVersion + "-"
	idx := strings.Index(rawURL, marker)
	if idx < 0 {
		return "", "", fmt.Errorf("grok download_url %q does not contain version %q", rawURL, currentVersion)
	}
	return rawURL[:idx] + "grok-", rawURL[idx+len(marker)-1:], nil
}

func discoverGrokRelease(a *App, ctx context.Context, curPin codingAgentPin, prevWaiting *autoUpdateWaitingCandidate, minAge time.Duration, now time.Time, rolledBack map[string]bool) (autoUpdateSelection, error) {
	curVer, ok := parseSimpleSemver(curPin.Version)
	if !ok {
		return autoUpdateSelection{}, fmt.Errorf("grok version %q is not a simple X.Y.Z semantic version", curPin.Version)
	}
	urlPrefix, urlSuffix, err := parseGrokDownloadURLTemplate(curPin.DownloadURL, curPin.Version)
	if err != nil {
		return autoUpdateSelection{}, err
	}
	client := a.gitHubReleasesHTTPClient()
	reqCtx, cancel := context.WithTimeout(ctx, autoUpdateAPITimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, grokStableChannelURL, nil)
	if err != nil {
		return autoUpdateSelection{}, err
	}
	req.Header.Set("User-Agent", "MMHotline-Coding-Agent-Auto-Updater")
	resp, err := client.Do(req)
	if err != nil {
		return autoUpdateSelection{}, fmt.Errorf("fetch Grok stable channel version: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return autoUpdateSelection{}, fmt.Errorf("fetch Grok stable channel version: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAutoUpdateManifestBytes+1))
	if err != nil {
		return autoUpdateSelection{}, fmt.Errorf("read Grok stable channel version: %w", err)
	}
	if len(raw) > maxAutoUpdateManifestBytes {
		return autoUpdateSelection{}, errors.New("Grok stable channel response exceeded 64 KiB limit")
	}
	verLine := strings.TrimSpace(strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")[0])
	latestVer, ok := parseSimpleSemver(verLine)
	if !ok {
		return autoUpdateSelection{}, fmt.Errorf("Grok stable channel version %q is not a simple X.Y.Z semantic version", verLine)
	}
	candidateURL := urlPrefix + latestVer.String() + urlSuffix
	if err := sameUpstreamReleaseRepo(curPin.DownloadURL, candidateURL); err != nil {
		return autoUpdateSelection{}, fmt.Errorf("Grok release url: %w", err)
	}
	var publishedAt time.Time
	if latestVer.Compare(curVer) > 0 && latestVer.Major == curVer.Major && !rolledBack[latestVer.String()] {
		publishedAt, err = a.fetchReleaseLastModified(ctx, candidateURL)
		if err != nil {
			return autoUpdateSelection{}, err
		}
	}
	return selectSingleLatestCandidate(
		curPin, latestVer, candidateURL, "", publishedAt,
		prevWaiting, minAge, now, rolledBack,
	), nil
}

func parseGoogHashMD5(headers []string) ([]byte, bool, error) {
	for _, h := range headers {
		for _, part := range strings.Split(h, ",") {
			token := strings.TrimSpace(part)
			if b64, ok := strings.CutPrefix(token, "md5="); ok {
				decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
				if err != nil || len(decoded) != md5.Size {
					return nil, false, fmt.Errorf("invalid x-goog-hash md5 value %q", b64)
				}
				return decoded, true, nil
			}
		}
	}
	return nil, false, nil
}

func verifyGrokReleaseBinary(a *App, ctx context.Context, cand *autoUpdateCandidate) error {
	client, err := a.proposalArtifactHTTPClient(cand.DownloadURL)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, proposalDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cand.DownloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "MMHotline-Coding-Agent-Auto-Updater")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", cand.DownloadURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected HTTP status %d", cand.DownloadURL, resp.StatusCode)
	}
	expectedMD5, hasMD5, err := parseGoogHashMD5(resp.Header.Values("x-goog-hash"))
	if err != nil {
		return fmt.Errorf("download %s: %w", cand.DownloadURL, err)
	}
	if !hasMD5 {
		return fmt.Errorf("download %s missing required x-goog-hash md5 digest", cand.DownloadURL)
	}
	hMD5 := md5.New()
	h256 := sha256.New()
	n, err := io.Copy(io.MultiWriter(hMD5, h256), io.LimitReader(resp.Body, maxProposalArtifactBytes+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", cand.DownloadURL, err)
	}
	if n > maxProposalArtifactBytes {
		return fmt.Errorf("download %s exceeds maximum allowed size (%d MiB)", cand.DownloadURL, maxProposalArtifactBytes/(1<<20))
	}
	if n == 0 {
		return fmt.Errorf("download %s returned empty body", cand.DownloadURL)
	}
	if !bytes.Equal(hMD5.Sum(nil), expectedMD5) {
		return fmt.Errorf("x-goog-hash MD5 mismatch for %s", cand.DownloadURL)
	}
	cand.SHA256 = hex.EncodeToString(h256.Sum(nil))
	return nil
}

// selectSingleLatestCandidate chooses an update from a single-latest upstream
// feed (such as Antigravity's manifest or x.ai's stable channel) without
// starving behind minReleaseAge when upstream ships frequently.
func selectSingleLatestCandidate(
	curPin codingAgentPin,
	latestVer simpleSemver,
	latestURL string,
	latestExpectedDigest string,
	latestPublishedAt time.Time,
	prevWaiting *autoUpdateWaitingCandidate,
	minReleaseAge time.Duration,
	now time.Time,
	rolledBack map[string]bool,
) autoUpdateSelection {
	curVer, ok := parseSimpleSemver(curPin.Version)
	if !ok {
		return autoUpdateSelection{}
	}

	// Check whether a previously retained waiting candidate is still valid for
	// this current pin and has now matured past its cooldown.
	var validPrev *autoUpdateWaitingCandidate
	var prevSemver simpleSemver
	if prevWaiting != nil && prevWaiting.Version != "" && prevWaiting.DownloadURL != "" {
		if pv, ok := parseSimpleSemver(prevWaiting.Version); ok &&
			pv.Compare(curVer) > 0 &&
			pv.Major == curVer.Major &&
			!rolledBack[pv.String()] &&
			sameUpstreamReleaseRepo(curPin.DownloadURL, prevWaiting.DownloadURL) == nil {
			validPrev = prevWaiting
			prevSemver = pv
		}
	}

	var sel autoUpdateSelection
	if latestVer.Compare(curVer) > 0 {
		switch {
		case latestVer.Major != curVer.Major:
			sel.NewestMajorSkipped = latestVer.String()
		case !rolledBack[latestVer.String()] && sameUpstreamReleaseRepo(curPin.DownloadURL, latestURL) == nil:
			eligibleAt := latestPublishedAt.Add(minReleaseAge)
			if minReleaseAge == 0 || !eligibleAt.After(now) {
				sel.Candidate = &autoUpdateCandidate{
					Version:        latestVer.String(),
					Semver:         latestVer,
					DownloadURL:    latestURL,
					ExpectedDigest: latestExpectedDigest,
					PublishedAt:    latestPublishedAt,
				}
				return sel
			}
			sel.NewestWaitingAge = latestVer.String()
			sel.WaitingCandidate = &autoUpdateWaitingCandidate{
				Version:        latestVer.String(),
				DownloadURL:    latestURL,
				ExpectedDigest: latestExpectedDigest,
				EligibleAt:     eligibleAt,
			}
		}
	}

	if validPrev != nil {
		if !validPrev.EligibleAt.After(now) {
			sel.Candidate = &autoUpdateCandidate{
				Version:        validPrev.Version,
				Semver:         prevSemver,
				DownloadURL:    validPrev.DownloadURL,
				ExpectedDigest: validPrev.ExpectedDigest,
			}
			sel.WaitingCandidate = nil
			return sel
		}
		// Keep the earliest maturing waiting candidate so frequent upstream
		// releases never push out the cooldown deadline forever.
		if sel.WaitingCandidate == nil || validPrev.EligibleAt.Before(sel.WaitingCandidate.EligibleAt) {
			sel.WaitingCandidate = validPrev
			if sel.NewestWaitingAge == "" {
				sel.NewestWaitingAge = validPrev.Version
			}
		}
	}
	return sel
}

func selectAutoUpdateCandidate(
	ctx context.Context,
	releases []githubRelease,
	currentURL string,
	parsed parsedGitHubReleaseURL,
	minReleaseAge time.Duration,
	now time.Time,
	rolledBack map[string]bool,
	fetchChecksums func(ctx context.Context, checksumURL, assetName string) (string, bool, error),
) autoUpdateSelection {
	var best *autoUpdateCandidate
	var newestWaiting simpleSemver
	var hasWaiting bool
	var newestMajor simpleSemver
	var hasMajor bool

	for _, rel := range releases {
		if rel.Draft || rel.Prerelease {
			continue
		}
		if !strings.HasPrefix(rel.TagName, parsed.TagPrefix) {
			continue
		}
		verStr := strings.TrimPrefix(rel.TagName, parsed.TagPrefix)
		ver, ok := parseSimpleSemver(verStr)
		if !ok {
			continue
		}
		if ver.Compare(parsed.Version) <= 0 {
			continue
		}
		if ver.Major != parsed.Version.Major {
			if !hasMajor || ver.Compare(newestMajor) > 0 {
				newestMajor = ver
				hasMajor = true
			}
			continue
		}
		if rolledBack[ver.String()] {
			continue
		}
		publishedAt, err := time.Parse(time.RFC3339, strings.TrimSpace(rel.PublishedAt))
		if err != nil {
			continue
		}
		if minReleaseAge > 0 && now.Sub(publishedAt) < minReleaseAge {
			if !hasWaiting || ver.Compare(newestWaiting) > 0 {
				newestWaiting = ver
				hasWaiting = true
			}
			continue
		}
		var targetAsset *githubReleaseAsset
		var checksumAsset *githubReleaseAsset
		for i := range rel.Assets {
			asset := &rel.Assets[i]
			if asset.Name == parsed.AssetName {
				targetAsset = asset
			} else if strings.Contains(strings.ToUpper(asset.Name), "SHA256SUMS") {
				checksumAsset = asset
			}
		}
		if targetAsset == nil {
			continue
		}
		if err := sameUpstreamReleaseRepo(currentURL, targetAsset.BrowserDownloadURL); err != nil {
			continue
		}
		shaSum, hasSum := parseSHA256FromDigestField(targetAsset.Digest)
		if !hasSum && checksumAsset != nil && fetchChecksums != nil {
			if err := sameUpstreamReleaseRepo(currentURL, checksumAsset.BrowserDownloadURL); err == nil {
				if fetched, ok, err := fetchChecksums(ctx, checksumAsset.BrowserDownloadURL, parsed.AssetName); err == nil && ok {
					shaSum, hasSum = fetched, true
				}
			}
		}
		if !hasSum {
			continue
		}
		if best == nil || ver.Compare(best.Semver) > 0 {
			best = &autoUpdateCandidate{
				Version:     ver.String(),
				Semver:      ver,
				DownloadURL: targetAsset.BrowserDownloadURL,
				SHA256:      shaSum,
				PublishedAt: publishedAt,
			}
		}
	}

	sel := autoUpdateSelection{Candidate: best}
	if hasWaiting && (best == nil || newestWaiting.Compare(best.Semver) > 0) {
		sel.NewestWaitingAge = newestWaiting.String()
	}
	if hasMajor {
		sel.NewestMajorSkipped = newestMajor.String()
	}
	return sel
}

// --- Surgical in-place YAML pin reading & editing ---

type codingAgentPin struct {
	Version     string
	DownloadURL string
	SHA256      string
}

func readCodingAgentPinFromMMXProjectSettings(raw []byte, program string) (codingAgentPin, error) {
	m, err := decodeSingleYAMLMapping(raw, "mmx_project_settings.yml")
	if err != nil {
		return codingAgentPin{}, err
	}
	varsMap, ok := m["vars"].(map[string]any)
	if !ok {
		return codingAgentPin{}, errors.New("mmx_project_settings.yml has no vars mapping")
	}
	softMap, ok := varsMap["stack_software"].(map[string]any)
	if !ok {
		return codingAgentPin{}, errors.New("mmx_project_settings.yml has no vars.stack_software mapping")
	}
	progMap, ok := softMap[program].(map[string]any)
	if !ok {
		return codingAgentPin{}, fmt.Errorf("mmx_project_settings.yml has no vars.stack_software.%s mapping", program)
	}
	ver, ok1 := progMap["version"].(string)
	dl, ok2 := progMap["download_url"].(string)
	sha, ok3 := progMap["sha256"].(string)
	if !ok1 || !ok2 || !ok3 || ver == "" || dl == "" || sha == "" {
		return codingAgentPin{}, fmt.Errorf("vars.stack_software.%s must define string version, download_url, and sha256", program)
	}
	return codingAgentPin{Version: ver, DownloadURL: dl, SHA256: sha}, nil
}

func yamlMappingLookup(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func formatYAMLScalarValue(style yaml.Style, value string) string {
	switch style {
	case yaml.SingleQuotedStyle:
		return "'" + strings.ReplaceAll(value, "'", "''") + "'"
	case yaml.DoubleQuotedStyle:
		return strconv.Quote(value)
	default:
		// Plain scalar: quote only if value contains YAML indicators, whitespace,
		// comment markers, or a mapping separator (": " or trailing ":").
		if value == "" || strings.Contains(value, ": ") || strings.HasSuffix(value, ":") || strings.ContainsAny(value, "#{}[]&*!|>'\"%@`, \t\r\n") {
			return strconv.Quote(value)
		}
		return value
	}
}

// rewriteCodingAgentPinInMMXProjectSettings surgically replaces ONLY the three
// scalar values (version, download_url, sha256) under vars.stack_software.<program>,
// preserving all comments, blank lines, indentation, and key ordering.
func rewriteCodingAgentPinInMMXProjectSettings(raw []byte, program string, target codingAgentPin) ([]byte, error) {
	if err := validateProposalVersion(target.Version); err != nil {
		return nil, err
	}
	if !proposalSHA256Pattern.MatchString(target.SHA256) {
		return nil, errors.New("target sha256 must be 64 lowercase hexadecimal characters")
	}
	if strings.ContainsAny(target.DownloadURL, "\r\n") || strings.TrimSpace(target.DownloadURL) == "" {
		return nil, errors.New("target download_url must be a single non-empty line")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse mmx_project_settings.yml: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("mmx_project_settings.yml must be a single YAML mapping")
	}
	varsNode := yamlMappingLookup(doc.Content[0], "vars")
	softNode := yamlMappingLookup(varsNode, "stack_software")
	progNode := yamlMappingLookup(softNode, program)
	if progNode == nil || progNode.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("mmx_project_settings.yml has no vars.stack_software.%s mapping", program)
	}
	if progNode.Style&yaml.FlowStyle != 0 {
		return nil, fmt.Errorf("vars.stack_software.%s must use block YAML mapping style for surgical updates", program)
	}

	replacements := map[string]string{
		"version":      target.Version,
		"download_url": target.DownloadURL,
		"sha256":       target.SHA256,
	}
	type lineEdit struct {
		lineIdx  int
		key      string
		valNode  *yaml.Node
		newValue string
	}
	var edits []lineEdit
	seenLines := map[int]bool{}
	for _, key := range []string{"version", "download_url", "sha256"} {
		valNode := yamlMappingLookup(progNode, key)
		if valNode == nil || valNode.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("vars.stack_software.%s.%s must be a scalar value", program, key)
		}
		if valNode.Line <= 0 {
			return nil, fmt.Errorf("vars.stack_software.%s.%s has no source line", program, key)
		}
		if seenLines[valNode.Line] {
			return nil, fmt.Errorf("vars.stack_software.%s fields must be on separate lines", program)
		}
		seenLines[valNode.Line] = true
		edits = append(edits, lineEdit{
			lineIdx:  valNode.Line - 1,
			key:      key,
			valNode:  valNode,
			newValue: replacements[key],
		})
	}

	lineEnding := "\n"
	if bytes.Contains(raw, []byte("\r\n")) {
		lineEnding = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	for _, ed := range edits {
		if ed.lineIdx < 0 || ed.lineIdx >= len(lines) {
			return nil, fmt.Errorf("vars.stack_software.%s.%s line out of range", program, ed.key)
		}
		line := lines[ed.lineIdx]
		colonIdx := strings.Index(line, ed.key+":")
		if colonIdx < 0 {
			return nil, fmt.Errorf("could not locate %s: on line %d", ed.key, ed.lineIdx+1)
		}
		afterColon := line[colonIdx+len(ed.key)+1:]
		// Preserve trailing inline comment if present (outside quotes).
		comment := ""
		valStart := ed.valNode.Column - 1
		if valStart < 0 || valStart > len(line) {
			return nil, fmt.Errorf("unexpected column for vars.stack_software.%s.%s", program, ed.key)
		}
		if ed.valNode.LineComment != "" {
			if idx := strings.LastIndex(line, ed.valNode.LineComment); idx > valStart {
				comment = "  " + ed.valNode.LineComment
			}
		} else {
			_ = afterColon
		}
		// Keep original indentation/key and single space after colon.
		prefix := line[:colonIdx+len(ed.key)+1]
		spaces := " "
		if trimRest := strings.TrimLeft(line[len(prefix):], " "); len(line)-len(prefix)-len(trimRest) > 0 {
			spaces = line[len(prefix) : len(line)-len(trimRest)]
		}
		lines[ed.lineIdx] = prefix + spaces + formatYAMLScalarValue(ed.valNode.Style, ed.newValue) + comment
	}

	edited := []byte(strings.Join(lines, lineEnding))
	// Independently verify the edited file changed ONLY vars.stack_software.<program>!
	updates, err := validateMMXProjectSettingsChange(raw, edited)
	if err != nil {
		return nil, fmt.Errorf("surgical edit failed validation: %w", err)
	}
	if len(updates) != 1 || updates[0].Program != program {
		return nil, fmt.Errorf("surgical edit must change only vars.stack_software.%s", program)
	}
	afterPin, err := readCodingAgentPinFromMMXProjectSettings(edited, program)
	if err != nil {
		return nil, err
	}
	if afterPin != target {
		return nil, fmt.Errorf("surgical edit did not produce the exact target %s pin", program)
	}
	return edited, nil
}

// --- Scheduling, state machine, smoke check, and rollback ---

func (a *App) nextCodingAgentAutoUpdateDeadline(ctx context.Context, tx *sql.Tx, now time.Time) (time.Time, error) {
	if !a.systemsRepositoryCopyExists() {
		return time.Time{}, nil
	}
	a.triageAgent.mu.Lock()
	sandboxReady := a.triageAgent.runSocketPath != "" && a.triageAgent.proxySocketPath != ""
	a.triageAgent.mu.Unlock()
	if !sandboxReady || a.lockOut.lockedOutAtTheLastLook() {
		return time.Time{}, nil
	}
	var codingAgent string
	err := tx.QueryRowContext(ctx, `SELECT coding_agent FROM triage_agent_setup WHERE id=1`).Scan(&codingAgent)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil || !isAutoUpdatableCodingAgent(codingAgent) {
		return time.Time{}, err
	}

	a.autoUpdates.mu.Lock()
	inFlight := a.autoUpdates.inFlight
	retryNotBefore := a.autoUpdates.retryNotBefore
	a.autoUpdates.mu.Unlock()
	if inFlight {
		return time.Time{}, nil
	}

	// Unfinished updates (pushing/deploying/verifying/rolling_back) ALWAYS
	// take precedence over the periodic schedule, even if auto_update_coding_agent
	// was later turned off, so an unverified install is never abandoned.
	unfinished, err := unfinishedCodingAgentAutoUpdate(ctx, tx, codingAgent)
	if err != nil {
		return time.Time{}, err
	}
	if unfinished != nil {
		if !retryNotBefore.IsZero() && retryNotBefore.After(now) {
			return retryNotBefore, nil
		}
		return time.Unix(0, 0).UTC(), nil
	}

	cfg, err := appliedAutoUpdateCodingAgent(ctx, tx)
	if err != nil || cfg == nil {
		return time.Time{}, err
	}
	if !retryNotBefore.IsZero() && retryNotBefore.After(now) {
		return retryNotBefore, nil
	}
	latest, err := latestCodingAgentAutoUpdate(ctx, tx, codingAgent)
	if err != nil {
		return time.Time{}, err
	}
	if latest == nil {
		return time.Unix(0, 0).UTC(), nil
	}
	if latest.Status == autoUpdateStatusChecking {
		return time.Time{}, nil
	}
	interval := time.Duration(cfg.EveryDays) * 24 * time.Hour
	if latest.Status == autoUpdateStatusFailed {
		if autoUpdateTransientRetryDelay < interval {
			interval = autoUpdateTransientRetryDelay
		}
	}
	next := latest.StartedAt.Add(interval)
	// When a single-latest feed discovered a newer release still inside its
	// cooldown, wake up once that candidate matures instead of waiting a full
	// interval and risking starvation behind newer releases.
	if latest.Status == autoUpdateStatusUpToDate && latest.CandidateEligibleAt != nil && latest.CandidateVersion != "" && latest.CandidateEligibleAt.Before(next) {
		next = *latest.CandidateEligibleAt
	}
	return next, nil
}

// DriveCodingAgentAutoUpdate starts reconciliation of any unfinished coding
// agent update or kicks off a scheduled update check off the background loop.
func (a *App) DriveCodingAgentAutoUpdate(ctx context.Context) error {
	if ctx.Err() != nil || a.everyoneLockedOut() || !a.systemsRepositoryCopyExists() {
		return nil
	}
	now := a.Now().UTC()
	var shouldRun bool
	var codingAgent string
	var cfg *CodingAgentAutoUpdateSettings
	var hasUnfinished bool
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		deadline, err := a.nextCodingAgentAutoUpdateDeadline(ctx, tx, now)
		if err != nil || deadline.IsZero() || deadline.After(now) {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT coding_agent FROM triage_agent_setup WHERE id=1`).Scan(&codingAgent); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if !isAutoUpdatableCodingAgent(codingAgent) {
			return nil
		}
		unfinished, err := unfinishedCodingAgentAutoUpdate(ctx, tx, codingAgent)
		if err != nil {
			return err
		}
		hasUnfinished = unfinished != nil
		cfg, err = appliedAutoUpdateCodingAgent(ctx, tx)
		if err != nil {
			return err
		}
		shouldRun = hasUnfinished || cfg != nil
		return nil
	})
	if err != nil || !shouldRun {
		return err
	}
	spec, ok := findAutoUpdateProgram(codingAgent)
	if !ok {
		return nil
	}
	a.autoUpdates.mu.Lock()
	if a.autoUpdates.inFlight {
		a.autoUpdates.mu.Unlock()
		return nil
	}
	a.autoUpdates.inFlight = true
	a.autoUpdates.mu.Unlock()

	effectiveCfg := CodingAgentAutoUpdateSettings{
		EveryDays:          defaultAutoUpdateEveryDays,
		MinReleaseAgeHours: defaultAutoUpdateMinReleaseAgeHours,
	}
	if cfg != nil {
		effectiveCfg = *cfg
	}
	a.autoUpdates.wg.Go(func() {
		defer func() {
			a.autoUpdates.mu.Lock()
			a.autoUpdates.inFlight = false
			a.autoUpdates.mu.Unlock()
			if a.teamDeadline != nil {
				a.teamDeadline.changed()
			}
		}()
		_, _ = a.runOrReconcileCodingAgentAutoUpdate(ctx, spec, effectiveCfg, false)
	})
	return nil
}

// RunCodingAgentAutoUpdateNow runs one immediate coding-agent auto-update
// check/reconciliation synchronously for an administrator command.
func (a *App) RunCodingAgentAutoUpdateNow(ctx context.Context, p Principal) (CodingAgentAutoUpdate, error) {
	if a.everyoneLockedOut() {
		return CodingAgentAutoUpdate{}, fmt.Errorf("%w: %s", ErrForbidden, everyoneLockedOutReason)
	}
	var cfg *CodingAgentAutoUpdateSettings
	var codingAgent string
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := RequireMember(ctx, tx, p, true); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT coding_agent FROM triage_agent_setup WHERE id=1`).Scan(&codingAgent); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: the triage agent is not set up", ErrInvalid)
			}
			return err
		}
		var err error
		cfg, err = appliedAutoUpdateCodingAgent(ctx, tx)
		return err
	}); err != nil {
		return CodingAgentAutoUpdate{}, err
	}
	spec, ok := findAutoUpdateProgram(codingAgent)
	if !ok {
		return CodingAgentAutoUpdate{}, fmt.Errorf("%w: automatic coding agent updates only apply when triage_agent.coding_agent is %s (Claude Code updates through apt)", ErrInvalid, autoUpdateProgramNamesText())
	}
	a.triageAgent.mu.Lock()
	sandboxReady := a.triageAgent.runSocketPath != "" && a.triageAgent.proxySocketPath != ""
	a.triageAgent.mu.Unlock()
	if !sandboxReady {
		return CodingAgentAutoUpdate{}, fmt.Errorf("%w: %s", ErrInvalid, TriageAgentSandboxNotInstalled)
	}
	if !a.systemsRepositoryCopyExists() {
		return CodingAgentAutoUpdate{}, fmt.Errorf("%w: MMHotline has no systems repository copy yet", ErrInvalid)
	}

	effectiveCfg := CodingAgentAutoUpdateSettings{
		EveryDays:          defaultAutoUpdateEveryDays,
		MinReleaseAgeHours: defaultAutoUpdateMinReleaseAgeHours,
	}
	if cfg != nil {
		effectiveCfg = *cfg
	}

	a.autoUpdates.mu.Lock()
	if a.autoUpdates.inFlight {
		a.autoUpdates.mu.Unlock()
		return CodingAgentAutoUpdate{}, fmt.Errorf("%w: an automatic coding agent update is already running", ErrConflict)
	}
	a.autoUpdates.inFlight = true
	a.autoUpdates.retryNotBefore = time.Time{}
	a.autoUpdates.mu.Unlock()

	defer func() {
		a.autoUpdates.mu.Lock()
		a.autoUpdates.inFlight = false
		a.autoUpdates.mu.Unlock()
		if a.teamDeadline != nil {
			a.teamDeadline.changed()
		}
	}()

	return a.runOrReconcileCodingAgentAutoUpdate(ctx, spec, effectiveCfg, true)
}

func (a *App) setAutoUpdateRetryAfter(d time.Duration) {
	a.autoUpdates.mu.Lock()
	a.autoUpdates.retryNotBefore = a.Now().UTC().Add(d)
	a.autoUpdates.mu.Unlock()
}

func (a *App) clearAutoUpdateRetryAfter() {
	a.autoUpdates.mu.Lock()
	a.autoUpdates.retryNotBefore = time.Time{}
	a.autoUpdates.mu.Unlock()
}

func (a *App) selectAutoUpdateInventory(repoDir string) (string, error) {
	invs := availableProposalInventories(repoDir)
	if len(invs) == 1 {
		return invs[0], nil
	}
	if slices.Contains(invs, "servers") {
		return "servers", nil
	}
	if len(invs) == 0 {
		return "", errors.New("no valid inventory found under inventories/*.yml")
	}
	return "", fmt.Errorf("multiple inventories found (%s) and none is named servers", strings.Join(invs, ", "))
}

func (a *App) recordAutoUpdateCommitApproval(ctx context.Context, pushedCommit, title, diffText string) error {
	now := a.Now().UTC()
	return a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		trustedMode, err := appliedTrustedCommits(ctx, tx)
		if err != nil {
			return err
		}
		if trustedMode != commitsTrustedWhenSignedByATrustedKeyOrReviewed {
			return nil
		}
		changedJSON, _ := json.Marshal([]string{"mmx_project_settings.yml"})
		truncated := false
		if len(diffText) > systemsrepository.MaximumCommitReviewDiffBytes {
			diffText = diffText[:systemsrepository.MaximumCommitReviewDiffBytes]
			truncated = true
		}
		_, err = tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO triage_agent_refused_commits(commit_id,reason_kind,paths_json,changed_paths_json,author,committed_at,message,diff,diff_truncated,found_at,reviewed_at,reviewed_by_member_id,reviewed_by_unix_user,reviewer_kind,alert_sent) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			pushedCommit, "not_signed_by_a_trusted_key", "[]", string(changedJSON),
			"MMHotline (automatic coding-agent update)", now.Unix(),
			title, diffText, truncated,
			now.Unix(), now.Unix(), nil, "mmhotline", "unix_user", "")
		return err
	})
}

func (a *App) updateAutoUpdateRow(ctx context.Context, u CodingAgentAutoUpdate) error {
	var endedAt, candidateEligibleAt int64
	if u.EndedAt != nil {
		endedAt = u.EndedAt.Unix()
	}
	if u.CandidateEligibleAt != nil {
		candidateEligibleAt = u.CandidateEligibleAt.Unix()
	}
	return a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE coding_agent_auto_updates SET to_version=?,to_download_url=?,to_sha256=?,status=?,applied_commit_id=?,rollback_commit_id=?,smoke_check_run_id=?,detail=?,error_message=?,ended_at=?,candidate_version=?,candidate_download_url=?,candidate_expected_digest=?,candidate_eligible_at=? WHERE id=?`,
			u.ToVersion, u.ToDownloadURL, u.ToSHA256, u.Status,
			u.AppliedCommitID, u.RollbackCommit, u.SmokeCheckRunID,
			u.Detail, u.ErrorMessage, endedAt,
			u.CandidateVersion, u.CandidateDownloadURL, u.CandidateExpectedDigest, candidateEligibleAt,
			u.ID)
		return err
	})
}

func (a *App) notifyAutoUpdateAlert(ctx context.Context, severity, title, message string) {
	now := a.Now().UTC()
	title = truncateRunes(title, 256)
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if severity == "sos" {
			in := GenericAlert{Severity: "sos", Title: title, Message: message}
			if err := validateAlert(in); err != nil {
				return err
			}
			_, err := admitAlert(ctx, tx, "system", autoUpdateCodingAgentActor, "local:"+NewID(), "", in, nil, now)
			return err
		}
		return RecordSystemAlert(ctx, tx, autoUpdateCodingAgentActor, "", severity, title, message, now)
	}); err != nil {
		fmt.Fprintf(os.Stderr, "mmhotline: could not queue coding agent auto-update alert: %s\n", err)
	}
}

func (a *App) supersedeOpenCodingAgentProposals(ctx context.Context, repoDir, program, appliedVersion string, now time.Time) {
	applied := &CodingAgentAutoUpdate{
		Program:   program,
		Status:    autoUpdateStatusApplied,
		ToVersion: appliedVersion,
	}
	var refsToDelete []string
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, proposal_key, finding_id, title, private_ref FROM agent_proposals WHERE status=?`, proposalStatusOpen)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id, key, fid, title, ref string
			if err := rows.Scan(&id, &key, &fid, &title, &ref); err != nil {
				rows.Close()
				return err
			}
			if isCodingAgentFindingSupersededByAutoUpdate(key+" "+fid+" "+title, applied) {
				ids = append(ids, id)
				if ref != "" {
					refsToDelete = append(refsToDelete, ref)
				}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE agent_proposals SET status=?, decided_at=? WHERE id=?`, proposalStatusSuperseded, now.Unix(), id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		fmt.Fprintf(os.Stderr, "mmhotline: could not supersede open %s proposals: %s\n", program, err)
		return
	}
	for _, ref := range refsToDelete {
		_ = systemsrepository.DeleteProposalRef(ctx, repoDir, ref)
	}
}

func (a *App) runOrReconcileCodingAgentAutoUpdate(ctx context.Context, spec autoUpdateProgramSpec, cfg CodingAgentAutoUpdateSettings, manual bool) (CodingAgentAutoUpdate, error) {
	a.proposals.applyMu.Lock()
	defer a.proposals.applyMu.Unlock()

	ctx = context.WithoutCancel(ctx)
	repoDir := filepath.Join(a.Store.Dir, systemsrepository.DirectoryName)

	// 1. Check for any unfinished update first so an unverified install or
	// interrupted rollback is ALWAYS reconciled before discovering a new release.
	var current *CodingAgentAutoUpdate
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		var err error
		current, err = unfinishedCodingAgentAutoUpdate(ctx, tx, spec.program)
		return err
	}); err != nil {
		return CodingAgentAutoUpdate{}, err
	}

	if current == nil {
		var err error
		current, err = a.discoverAndStartCodingAgentAutoUpdate(ctx, spec, repoDir, cfg)
		if err != nil || current == nil {
			if current != nil {
				return *current, err
			}
			return CodingAgentAutoUpdate{}, err
		}
		if !current.InProgress() {
			return *current, nil
		}
	}

	return a.advanceCodingAgentAutoUpdate(ctx, spec, repoDir, cfg, *current, manual)
}

func (a *App) discoverAndStartCodingAgentAutoUpdate(ctx context.Context, spec autoUpdateProgramSpec, repoDir string, cfg CodingAgentAutoUpdateSettings) (*CodingAgentAutoUpdate, error) {
	now := a.Now().UTC()
	trustedCommit, err := systemsrepository.CurrentTrustedCommit(ctx, repoDir, a.trustedCommit(nil))
	if err != nil {
		a.setAutoUpdateRetryAfter(autoUpdateRefusedRetryDelay)
		return nil, err
	}
	if _, ok, err := systemsrepository.FileContentAtCommit(ctx, repoDir, trustedCommit, autoUpdatePlaybookPath, 1<<20); err != nil {
		return nil, err
	} else if !ok {
		u := CodingAgentAutoUpdate{
			ID:           NewID(),
			Program:      spec.program,
			FromVersion:  "",
			ToVersion:    "",
			Status:       autoUpdateStatusFailed,
			ErrorMessage: fmt.Sprintf("missing %s in the systems repository; automatic coding agent updates require that dedicated playbook so updates never apply unrelated changes", autoUpdatePlaybookPath),
			StartedAt:    now,
			EndedAt:      &now,
		}
		_ = a.insertAutoUpdateRow(ctx, u)
		return &u, errors.New(u.ErrorMessage)
	}
	if _, err := a.selectAutoUpdateInventory(repoDir); err != nil {
		u := CodingAgentAutoUpdate{
			ID:           NewID(),
			Program:      spec.program,
			Status:       autoUpdateStatusFailed,
			ErrorMessage: err.Error(),
			StartedAt:    now,
			EndedAt:      &now,
		}
		_ = a.insertAutoUpdateRow(ctx, u)
		return &u, err
	}

	rawSettings, ok, err := systemsrepository.FileContentAtCommit(ctx, repoDir, trustedCommit, "mmx_project_settings.yml", 4<<20)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("mmx_project_settings.yml is missing from the systems repository")
	}
	curPin, err := readCodingAgentPinFromMMXProjectSettings(rawSettings, spec.program)
	if err != nil {
		u := CodingAgentAutoUpdate{
			ID:           NewID(),
			Program:      spec.program,
			Status:       autoUpdateStatusFailed,
			ErrorMessage: err.Error(),
			StartedAt:    now,
			EndedAt:      &now,
		}
		_ = a.insertAutoUpdateRow(ctx, u)
		return &u, err
	}

	// Read any waiting candidate from the previous check (up_to_date or a
	// transient failed/interrupted check) before inserting the new checking row.
	var prevWaiting *autoUpdateWaitingCandidate
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		prev, err := latestCodingAgentAutoUpdate(ctx, tx, spec.program)
		if err != nil || prev == nil {
			return err
		}
		if (prev.Status == autoUpdateStatusUpToDate || prev.Status == autoUpdateStatusFailed) && prev.FromVersion == curPin.Version && prev.CandidateVersion != "" && prev.CandidateDownloadURL != "" && prev.CandidateEligibleAt != nil {
			prevWaiting = &autoUpdateWaitingCandidate{
				Version:        prev.CandidateVersion,
				DownloadURL:    prev.CandidateDownloadURL,
				ExpectedDigest: prev.CandidateExpectedDigest,
				EligibleAt:     *prev.CandidateEligibleAt,
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	row := CodingAgentAutoUpdate{
		ID:              NewID(),
		Program:         spec.program,
		FromVersion:     curPin.Version,
		FromDownloadURL: curPin.DownloadURL,
		FromSHA256:      curPin.SHA256,
		ToVersion:       curPin.Version,
		Status:          autoUpdateStatusChecking,
		StartedAt:       now,
	}
	// Preserve any previously retained waiting candidate on the checking row so
	// a transient network failure or restart mid-check cannot lose it.
	if prevWaiting != nil {
		t := prevWaiting.EligibleAt.UTC()
		row.CandidateVersion = prevWaiting.Version
		row.CandidateDownloadURL = prevWaiting.DownloadURL
		row.CandidateExpectedDigest = prevWaiting.ExpectedDigest
		row.CandidateEligibleAt = &t
	}
	if err := a.insertAutoUpdateRow(ctx, row); err != nil {
		return nil, err
	}

	failCheck := func(msg string) (*CodingAgentAutoUpdate, error) {
		end := a.Now().UTC()
		row.Status = autoUpdateStatusFailed
		row.ErrorMessage = msg
		row.EndedAt = &end
		_ = a.updateAutoUpdateRow(ctx, row)
		return &row, errors.New(msg)
	}

	rolledBack := map[string]bool{}
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT to_version FROM coding_agent_auto_updates WHERE program=? AND status=?`, spec.program, autoUpdateStatusRolledBack)
		if err != nil {
			return err
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return err
			}
			rolledBack[v] = true
		}
		return errors.Join(rows.Err(), rows.Close())
	}); err != nil {
		return failCheck(err.Error())
	}

	minAge := time.Duration(cfg.MinReleaseAgeHours) * time.Hour
	sel, err := spec.discover(a, ctx, curPin, prevWaiting, minAge, a.Now().UTC(), rolledBack)
	if err != nil {
		return failCheck(err.Error())
	}
	if sel.Candidate == nil {
		end := a.Now().UTC()
		row.Status = autoUpdateStatusUpToDate
		row.EndedAt = &end
		if sel.WaitingCandidate != nil {
			t := sel.WaitingCandidate.EligibleAt.UTC()
			row.CandidateVersion = sel.WaitingCandidate.Version
			row.CandidateDownloadURL = sel.WaitingCandidate.DownloadURL
			row.CandidateExpectedDigest = sel.WaitingCandidate.ExpectedDigest
			row.CandidateEligibleAt = &t
		} else {
			row.CandidateVersion = ""
			row.CandidateDownloadURL = ""
			row.CandidateExpectedDigest = ""
			row.CandidateEligibleAt = nil
		}
		var notes []string
		if sel.NewestWaitingAge != "" {
			notes = append(notes, fmt.Sprintf("%s is still inside the %s release cooldown", sel.NewestWaitingAge, countedNoun(cfg.MinReleaseAgeHours, "hour", "hours")))
		}
		if sel.NewestMajorSkipped != "" {
			notes = append(notes, fmt.Sprintf("major release %s requires manual approval", sel.NewestMajorSkipped))
		}
		if len(notes) == 0 {
			row.Detail = fmt.Sprintf("%s %s is up to date", spec.title, curPin.Version)
		} else {
			row.Detail = fmt.Sprintf("%s %s stays pinned (%s)", spec.title, curPin.Version, strings.Join(notes, "; "))
		}
		a.clearAutoUpdateRetryAfter()
		_ = a.updateAutoUpdateRow(ctx, row)
		return &row, nil
	}

	cand := sel.Candidate
	// Independently download the release bytes and verify integrity / compute
	// SHA-256 before editing mmx_project_settings.yml or touching Git.
	if err := spec.verifyAndHash(a, ctx, cand); err != nil {
		return failCheck(fmt.Sprintf("could not verify %s %s release artifact: %s", spec.title, cand.Version, err))
	}

	targetPin := codingAgentPin{
		Version:     cand.Version,
		DownloadURL: cand.DownloadURL,
		SHA256:      cand.SHA256,
	}
	editedSettings, err := rewriteCodingAgentPinInMMXProjectSettings(rawSettings, spec.program, targetPin)
	if err != nil {
		return failCheck(fmt.Sprintf("could not edit mmx_project_settings.yml for %s %s: %s", spec.title, cand.Version, err))
	}

	// Persist durable 'pushing' state BEFORE pushing to origin so a crash right
	// after push is recovered cleanly on startup.
	row.ToVersion = cand.Version
	row.ToDownloadURL = cand.DownloadURL
	row.ToSHA256 = cand.SHA256
	row.CandidateVersion = ""
	row.CandidateDownloadURL = ""
	row.CandidateExpectedDigest = ""
	row.CandidateEligibleAt = nil
	row.Status = autoUpdateStatusPushing
	if err := a.updateAutoUpdateRow(ctx, row); err != nil {
		return nil, err
	}

	commitTitle := fmt.Sprintf("Auto-update %s from %s to %s", spec.title, curPin.Version, cand.Version)
	commitMsg := fmt.Sprintf("%s\n\nVerified release artifact SHA-256 (%s) after %s release cooldown.", commitTitle, cand.SHA256, countedNoun(cfg.MinReleaseAgeHours, "hour", "hours"))
	pushedCommit, err := a.commitCodingAgentPinChange(ctx, repoDir, spec.program, rawSettings, editedSettings, commitTitle, commitMsg)
	if err != nil {
		if pushedCommit != "" {
			// Push already landed on origin; keep the update active in
			// 'deploying' so the next reconciliation tick finishes deploying
			// and smoke-testing instead of abandoning the pushed pin.
			row.AppliedCommitID = pushedCommit
			row.Status = autoUpdateStatusDeploying
			_ = a.updateAutoUpdateRow(ctx, row)
			a.setAutoUpdateRetryAfter(autoUpdateBusyRetryDelay)
			return &row, fmt.Errorf("pushed %s %s pin (%s) but post-push sync failed; will resume deploy: %w", spec.title, cand.Version, pushedCommit, err)
		}
		if errors.Is(err, systemsrepository.ErrFileChangedOnOrigin) {
			return failCheck(fmt.Sprintf("mmx_project_settings.yml changed on origin before MMHotline pushed the %s pin update", spec.title))
		}
		return failCheck(fmt.Sprintf("could not push %s %s update commit: %s", spec.title, cand.Version, err))
	}

	row.AppliedCommitID = pushedCommit
	row.Status = autoUpdateStatusDeploying
	if err := a.updateAutoUpdateRow(ctx, row); err != nil {
		return nil, err
	}
	return &row, nil
}

func (a *App) insertAutoUpdateRow(ctx context.Context, u CodingAgentAutoUpdate) error {
	var endedAt, candidateEligibleAt int64
	if u.EndedAt != nil {
		endedAt = u.EndedAt.Unix()
	}
	if u.CandidateEligibleAt != nil {
		candidateEligibleAt = u.CandidateEligibleAt.Unix()
	}
	return a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO coding_agent_auto_updates(`+codingAgentAutoUpdateColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			u.ID, u.Program, u.FromVersion, u.FromDownloadURL, u.FromSHA256,
			u.ToVersion, u.ToDownloadURL, u.ToSHA256, u.Status,
			u.AppliedCommitID, u.RollbackCommit, u.SmokeCheckRunID,
			u.Detail, u.ErrorMessage, u.StartedAt.Unix(), endedAt,
			u.CandidateVersion, u.CandidateDownloadURL, u.CandidateExpectedDigest, candidateEligibleAt)
		return err
	})
}

func (a *App) commitCodingAgentPinChange(ctx context.Context, repoDir, program string, expectedOld, newBytes []byte, title, commitMsg string) (string, error) {
	return systemsrepository.CommitSingleFileToMain(
		ctx, repoDir, "mmx_project_settings.yml",
		expectedOld, newBytes, commitMsg,
		a.trustedCommit(nil),
		a.mayPushAgentCommits,
		func(vctx context.Context, dir, originCommit, candidateCommit string, changes []systemsrepository.ProposalFileChange) error {
			if len(changes) != 1 || changes[0].Path != "mmx_project_settings.yml" || changes[0].Status != "M" {
				return errors.New("automatic coding agent update may only modify mmx_project_settings.yml")
			}
			oldData, ok1, err := systemsrepository.FileContentAtCommit(vctx, dir, originCommit, "mmx_project_settings.yml", 4<<20)
			if err != nil || !ok1 {
				return errors.New("could not read mmx_project_settings.yml at origin commit")
			}
			newData, ok2, err := systemsrepository.FileContentAtCommit(vctx, dir, candidateCommit, "mmx_project_settings.yml", 4<<20)
			if err != nil || !ok2 {
				return errors.New("could not read mmx_project_settings.yml at candidate commit")
			}
			updates, err := validateMMXProjectSettingsChange(oldData, newData)
			if err != nil {
				return err
			}
			if len(updates) != 1 || updates[0].Program != program {
				return fmt.Errorf("automatic coding agent update changed something other than vars.stack_software.%s", program)
			}
			return a.validateProposalTreeWithMMX(vctx, dir, candidateCommit)
		},
		// Record commit-review approval BEFORE pushing so a crash right after
		// git push never strands an unapproved unsigned commit on origin.
		func(bctx context.Context, candidateCommit string) error {
			return a.recordAutoUpdateCommitApproval(bctx, candidateCommit, title, "")
		},
		nil,
	)
}

func (a *App) readOriginCodingAgentPin(ctx context.Context, repoDir, program string) (commitID string, raw []byte, pin codingAgentPin, err error) {
	commitID, err = systemsrepository.CurrentTrustedCommit(ctx, repoDir, a.trustedCommit(nil))
	if err != nil {
		return "", nil, codingAgentPin{}, err
	}
	raw, ok, err := systemsrepository.FileContentAtCommit(ctx, repoDir, commitID, "mmx_project_settings.yml", 4<<20)
	if err != nil {
		return "", nil, codingAgentPin{}, err
	}
	if !ok {
		return "", nil, codingAgentPin{}, errors.New("mmx_project_settings.yml is missing at trusted origin commit")
	}
	pin, err = readCodingAgentPinFromMMXProjectSettings(raw, program)
	if err != nil {
		return "", nil, codingAgentPin{}, err
	}
	return commitID, raw, pin, nil
}

func (a *App) advanceCodingAgentAutoUpdate(ctx context.Context, spec autoUpdateProgramSpec, repoDir string, cfg CodingAgentAutoUpdateSettings, u CodingAgentAutoUpdate, manual bool) (CodingAgentAutoUpdate, error) {
	toPin := codingAgentPin{Version: u.ToVersion, DownloadURL: u.ToDownloadURL, SHA256: u.ToSHA256}
	fromPin := codingAgentPin{Version: u.FromVersion, DownloadURL: u.FromDownloadURL, SHA256: u.FromSHA256}

	markTerminalFail := func(msg string, alertSeverity, alertTitle string) (CodingAgentAutoUpdate, error) {
		end := a.Now().UTC()
		u.Status = autoUpdateStatusFailed
		u.ErrorMessage = msg
		u.EndedAt = &end
		_ = a.updateAutoUpdateRow(ctx, u)
		a.clearAutoUpdateRetryAfter()
		if alertSeverity != "" {
			a.notifyAutoUpdateAlert(ctx, alertSeverity, alertTitle, msg)
		}
		return u, errors.New(msg)
	}

	// Phase 1: Reconcile 'pushing' (in case MMHotline crashed mid-push).
	if u.Status == autoUpdateStatusPushing {
		commitID, _, pin, err := a.readOriginCodingAgentPin(ctx, repoDir, spec.program)
		if err != nil {
			a.setAutoUpdateRetryAfter(autoUpdateRefusedRetryDelay)
			return u, err
		}
		switch pin {
		case fromPin:
			return markTerminalFail(fmt.Sprintf("MMHotline restarted before pushing the %s pin update; nothing was changed.", spec.title), "", "")
		case toPin:
			u.AppliedCommitID = commitID
			u.Status = autoUpdateStatusDeploying
			if err := a.updateAutoUpdateRow(ctx, u); err != nil {
				return u, err
			}
		default:
			return markTerminalFail(fmt.Sprintf("another change updated %s on origin to %s while MMHotline was pushing %s; automatic update stopped", spec.title, pin.Version, u.ToVersion), "", "")
		}
	}

	// Phase 2: Deploy via dedicated playbooks/update_coding_agent.yml.
	if u.Status == autoUpdateStatusDeploying {
		inv, err := a.selectAutoUpdateInventory(repoDir)
		if err != nil {
			return markTerminalFail(err.Error(), "warn", fmt.Sprintf("Automatic %s update to %s stopped", spec.title, u.ToVersion))
		}
		deployCommit, _, pin, err := a.readOriginCodingAgentPin(ctx, repoDir, spec.program)
		if err != nil {
			a.setAutoUpdateRetryAfter(autoUpdateRefusedRetryDelay)
			return u, err
		}
		if pin != toPin {
			return markTerminalFail(fmt.Sprintf("another change updated %s on origin to %s before MMHotline deployed %s; automatic update stopped without rolling back", spec.title, pin.Version, u.ToVersion), "", "")
		}
		if !a.reserveCodingAgentInstall() {
			a.setAutoUpdateRetryAfter(autoUpdateBusyRetryDelay)
			if manual {
				return u, fmt.Errorf("%w: another triage or review agent run is active; retry once it finishes", ErrConflict)
			}
			return u, nil
		}
		decision := a.runCodingAgentUpdatePlaybook(ctx, repoDir, spec.program, inv, deployCommit, toPin, cfg.LimitNodes)
		a.releaseCodingAgentInstall()

		switch decision.Outcome {
		case triageagent.RanAndSucceeded:
			u.Status = autoUpdateStatusVerifying
			if err := a.updateAutoUpdateRow(ctx, u); err != nil {
				return u, err
			}
		case triageagent.Refused:
			// Refused means MMX never ran (lock-out, waiting commits, or an
			// unrelated concurrent push). Never roll back or blacklist a
			// release that never ran! If someone else changed the pin on
			// origin in the meantime, stop cleanly now.
			if decision.CopyMovedToCommitID != "" {
				if _, _, curPin, err := a.readOriginCodingAgentPin(ctx, repoDir, spec.program); err == nil && curPin != toPin {
					return markTerminalFail(fmt.Sprintf("another change updated %s on origin to %s before MMHotline deployed %s; automatic update stopped without rolling back", spec.title, curPin.Version, u.ToVersion), "", "")
				}
			}
			a.setAutoUpdateRetryAfter(autoUpdateRefusedRetryDelay)
			if manual {
				return u, errors.New(decision.Message)
			}
			return u, nil
		default:
			u.ErrorMessage = fmt.Sprintf("deploying %s %s failed: %s", spec.title, u.ToVersion, strings.TrimSpace(decision.Message))
			u.Status = autoUpdateStatusRollingBack
			if err := a.updateAutoUpdateRow(ctx, u); err != nil {
				return u, err
			}
		}
	}

	// Phase 3: Real sandboxed binary smoke check (bypassing /v1/models shortcut).
	if u.Status == autoUpdateStatusVerifying {
		_, _, pin, err := a.readOriginCodingAgentPin(ctx, repoDir, spec.program)
		if err != nil {
			a.setAutoUpdateRetryAfter(autoUpdateRefusedRetryDelay)
			return u, err
		}
		if pin != toPin {
			return markTerminalFail(fmt.Sprintf("another change updated %s on origin to %s before MMHotline finished verifying %s; automatic update stopped without rolling back", spec.title, pin.Version, u.ToVersion), "", "")
		}
		runID, passed, interrupted, reason, err := a.runCodingAgentUpdateSmokeCheck(ctx)
		if err != nil {
			if errors.Is(err, ErrConflict) {
				a.setAutoUpdateRetryAfter(autoUpdateBusyRetryDelay)
				if manual {
					return u, err
				}
				return u, nil
			}
			a.setAutoUpdateRetryAfter(autoUpdateBusyRetryDelay)
			return u, err
		}
		if runID != "" {
			u.SmokeCheckRunID = runID
		}
		switch {
		case passed:
			end := a.Now().UTC()
			u.Status = autoUpdateStatusApplied
			u.ErrorMessage = ""
			u.Detail = fmt.Sprintf("Auto-updated %s from %s to %s; smoke check passed", spec.title, u.FromVersion, u.ToVersion)
			u.EndedAt = &end
			if err := a.updateAutoUpdateRow(ctx, u); err != nil {
				return u, err
			}
			a.clearAutoUpdateRetryAfter()
			a.supersedeOpenCodingAgentProposals(ctx, repoDir, spec.program, u.ToVersion, end)
			return u, nil
		case interrupted:
			// Preempted by a live triage session, lock-out, or MMHotline stop:
			// stay in 'verifying' so the next idle tick retries without
			// falsely rolling back or blacklisting the release.
			_ = a.updateAutoUpdateRow(ctx, u)
			a.setAutoUpdateRetryAfter(autoUpdateBusyRetryDelay)
			if manual {
				return u, fmt.Errorf("smoke check was interrupted (%s) and will retry automatically", reason)
			}
			return u, nil
		default:
			u.ErrorMessage = fmt.Sprintf("%s %s failed its sandbox smoke check: %s", spec.title, u.ToVersion, strings.TrimSpace(reason))
			u.Status = autoUpdateStatusRollingBack
			if err := a.updateAutoUpdateRow(ctx, u); err != nil {
				return u, err
			}
		}
	}

	// Phase 4: Automatic rollback (restore old pin + re-run update_coding_agent).
	if u.Status == autoUpdateStatusRollingBack {
		inv, err := a.selectAutoUpdateInventory(repoDir)
		if err != nil {
			return markTerminalFail(
				fmt.Sprintf("%s. Automatic rollback could not start: %s", u.ErrorMessage, err),
				"sos", fmt.Sprintf("%s update to %s failed and rollback could not start", spec.title, u.ToVersion),
			)
		}
		originCommit, rawSettings, pin, err := a.readOriginCodingAgentPin(ctx, repoDir, spec.program)
		if err != nil {
			a.setAutoUpdateRetryAfter(autoUpdateRefusedRetryDelay)
			return u, err
		}
		rollbackCommit := originCommit
		switch pin {
		case toPin:
			revertedBytes, err := rewriteCodingAgentPinInMMXProjectSettings(rawSettings, spec.program, fromPin)
			if err != nil {
				return markTerminalFail(
					fmt.Sprintf("%s. Automatic rollback could not prepare revert commit: %s", u.ErrorMessage, err),
					"sos", fmt.Sprintf("%s update to %s failed and rollback failed", spec.title, u.ToVersion),
				)
			}
			title := fmt.Sprintf("Revert %s auto-update from %s back to %s", spec.title, u.ToVersion, u.FromVersion)
			msg := fmt.Sprintf("%s\n\nAutomatic rollback after failure: %s", title, u.ErrorMessage)
			pushed, err := a.commitCodingAgentPinChange(ctx, repoDir, spec.program, rawSettings, revertedBytes, title, msg)
			if err != nil {
				if pushed != "" {
					// Revert commit already landed on origin; preserve
					// 'rolling_back' so reconciliation finishes running
					// update_coding_agent to restore the old binary.
					u.RollbackCommit = pushed
					_ = a.updateAutoUpdateRow(ctx, u)
					a.setAutoUpdateRetryAfter(autoUpdateBusyRetryDelay)
					return u, fmt.Errorf("pushed %s revert commit (%s) but post-push sync failed; will resume rollback deploy: %w", spec.title, pushed, err)
				}
				if errors.Is(err, systemsrepository.ErrFileChangedOnOrigin) {
					a.setAutoUpdateRetryAfter(autoUpdateBusyRetryDelay)
					return u, err
				}
				return markTerminalFail(
					fmt.Sprintf("%s. Automatic rollback could not push revert commit: %s", u.ErrorMessage, err),
					"sos", fmt.Sprintf("%s update to %s failed and rollback failed", spec.title, u.ToVersion),
				)
			}
			u.RollbackCommit = pushed
			rollbackCommit = pushed
			_ = a.updateAutoUpdateRow(ctx, u)
		case fromPin:
			// Revert commit is already on origin (for example after a crash
			// between pushing the revert commit and finishing the deploy).
			if u.RollbackCommit == "" {
				u.RollbackCommit = originCommit
			}
		default:
			// Someone else pushed a different pin on origin: NEVER overwrite it!
			return markTerminalFail(
				fmt.Sprintf("%s. Automatic rollback stopped because origin's %s pin was changed to %s by another commit.", u.ErrorMessage, spec.title, pin.Version),
				"warn", fmt.Sprintf("Automatic %s rollback stopped (origin changed to %s)", spec.title, pin.Version),
			)
		}

		if !a.reserveCodingAgentInstall() {
			a.setAutoUpdateRetryAfter(autoUpdateBusyRetryDelay)
			if manual {
				return u, fmt.Errorf("%w: rollback waiting for an active triage or review run to finish", ErrConflict)
			}
			return u, nil
		}
		decision := a.runCodingAgentUpdatePlaybook(ctx, repoDir, spec.program, inv, rollbackCommit, fromPin, cfg.LimitNodes)
		a.releaseCodingAgentInstall()

		switch decision.Outcome {
		case triageagent.RanAndSucceeded:
			end := a.Now().UTC()
			u.Status = autoUpdateStatusRolledBack
			u.Detail = fmt.Sprintf("Rolled back %s from %s to %s; %s will not be retried automatically", spec.title, u.ToVersion, u.FromVersion, u.ToVersion)
			u.EndedAt = &end
			if err := a.updateAutoUpdateRow(ctx, u); err != nil {
				return u, err
			}
			a.clearAutoUpdateRetryAfter()
			a.notifyAutoUpdateAlert(
				ctx, "warn",
				fmt.Sprintf("Rolled back automatic %s update from %s to %s", spec.title, u.ToVersion, u.FromVersion),
				fmt.Sprintf("MMHotline tried to auto-update %s from %s to %s, but verification failed:\n\n%s\n\nMMHotline reverted mmx_project_settings.yml and restored %s %s. %s %s will not be retried automatically.", spec.title, u.FromVersion, u.ToVersion, u.ErrorMessage, spec.title, u.FromVersion, spec.title, u.ToVersion),
			)
			return u, nil
		case triageagent.Refused:
			a.setAutoUpdateRetryAfter(autoUpdateRefusedRetryDelay)
			if manual {
				return u, errors.New(decision.Message)
			}
			return u, nil
		default:
			return markTerminalFail(
				fmt.Sprintf("%s. Automatic rollback to %s %s also failed: %s", u.ErrorMessage, spec.title, u.FromVersion, strings.TrimSpace(decision.Message)),
				"sos", fmt.Sprintf("%s auto-update to %s failed and rollback to %s failed", spec.title, u.ToVersion, u.FromVersion),
			)
		}
	}

	return u, nil
}

// runCodingAgentUpdatePlaybook runs playbooks/update_coding_agent.yml at
// targetCommit. If an unrelated commit landed on origin right between push and
// MMX start (CopyMovedToCommitID) and origin's pin still matches expectedPin,
// it retries once at the newer trusted commit instead of falsely failing or
// rolling back.
func (a *App) runCodingAgentUpdatePlaybook(ctx context.Context, repoDir, program, inv, targetCommit string, expectedPin codingAgentPin, limitNodes string) TriageAgentPlaybookRunDecision {
	req := TriageAgentPlaybookRunRequest{
		Playbook:  autoUpdatePlaybookPath,
		Inventory: inv,
	}
	opts := PlaybookRunOptions{LimitNodes: limitNodes}
	decision := a.RunPlaybookWithOptions(ctx, req, targetCommit, opts)
	if decision.Outcome == triageagent.Refused && decision.CopyMovedToCommitID != "" {
		newerCommit, _, pin, err := a.readOriginCodingAgentPin(ctx, repoDir, program)
		if err == nil && pin == expectedPin && newerCommit != targetCommit {
			return a.RunPlaybookWithOptions(ctx, req, newerCommit, opts)
		}
	}
	return decision
}

// runCodingAgentUpdateSmokeCheck runs the newly installed Codex binary inside
// the real systemd sandbox with the setup test sentence, bypassing the
// /v1/models shortcut even for api_key credentials.
func (a *App) runCodingAgentUpdateSmokeCheck(ctx context.Context) (runID string, passed, interrupted bool, reason string, err error) {
	request, err := a.savedAgentRequest(ctx, triageAgentRole, "start", triageAgentSetupTestPrompt)
	if err != nil {
		return "", false, false, "", err
	}
	run, err := a.startTriageAgentRun(ctx, "auto_update_smoke_check", "MMHotline", request, nil, func(*sql.Tx, string) error { return nil })
	if err != nil {
		return "", false, false, "", err
	}
	<-run.done

	var state, answer, failureReason, endCause string
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT state, answer, failure_reason, end_cause FROM triage_agent_runs WHERE id=?`, run.id,
		).Scan(&state, &answer, &failureReason, &endCause)
	}); err != nil {
		return run.id, false, false, "", err
	}
	if state == "finished" && strings.Contains(answer, triageAgentTestSentence) {
		return run.id, true, false, "", nil
	}
	cause := runEndCause(endCause)
	if state == "stopped" || cause == runStoppedForTriageSession || cause == runCutByMMHotlineStop || cause == runCutByMMHotlineRestart {
		if failureReason == "" {
			failureReason = "smoke check was interrupted"
		}
		return run.id, false, true, failureReason, nil
	}
	if failureReason == "" {
		failureReason = "coding agent did not answer with the test sentence"
	}
	return run.id, false, false, failureReason, nil
}
