package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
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
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"

	"mmhotline/internal/systemsrepository"
	"mmhotline/internal/triageagent"
)

const agentProposalsSchema = `
CREATE TABLE agent_proposals (
 id TEXT PRIMARY KEY,
 proposal_key TEXT NOT NULL,
 finding_id TEXT NOT NULL DEFAULT '',
 title TEXT NOT NULL,
 summary TEXT NOT NULL,
 recommendation TEXT NOT NULL CHECK(recommendation IN ('approve','optional','dismiss')),
 status TEXT NOT NULL CHECK(status IN ('open','approved','applying','applied','failed','dismissed','superseded')),
 run_id TEXT NOT NULL DEFAULT '',
 request_id TEXT NOT NULL DEFAULT '',
 base_commit_id TEXT NOT NULL DEFAULT '',
 commit_id TEXT NOT NULL DEFAULT '',
 private_ref TEXT NOT NULL DEFAULT '',
 changed_paths_json TEXT NOT NULL DEFAULT '[]',
 diff TEXT NOT NULL DEFAULT '',
 diff_truncated INTEGER NOT NULL DEFAULT 0,
 playbook TEXT NOT NULL DEFAULT '',
 playbook_sha256 TEXT NOT NULL DEFAULT '',
 inventory TEXT NOT NULL DEFAULT '',
 limit_nodes TEXT NOT NULL DEFAULT '',
 allow_outside_maintenance_window INTEGER NOT NULL DEFAULT 0,
 created_at INTEGER NOT NULL,
 decided_at INTEGER NOT NULL DEFAULT 0,
 decided_by_member_id TEXT NOT NULL DEFAULT '',
 decided_by_name TEXT NOT NULL DEFAULT '',
 dismiss_reason TEXT NOT NULL DEFAULT '',
 applied_commit_id TEXT NOT NULL DEFAULT '',
 apply_output TEXT NOT NULL DEFAULT '',
 apply_error TEXT NOT NULL DEFAULT '',
 applied_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX agent_proposals_status_created_at ON agent_proposals(status, created_at DESC);
CREATE INDEX agent_proposals_proposal_key ON agent_proposals(proposal_key);
CREATE INDEX agent_proposals_finding_id ON agent_proposals(finding_id);
`

const (
	proposalStatusOpen       = "open"
	proposalStatusApproved   = "approved"
	proposalStatusApplying   = "applying"
	proposalStatusApplied    = "applied"
	proposalStatusFailed     = "failed"
	proposalStatusDismissed  = "dismissed"
	proposalStatusSuperseded = "superseded"

	proposalsActor                      = "agent_proposals"
	proposalPrepStoppedForTriageSession = "MMHotline stopped proposal preparation because a triage session needed the agent."
	maxProposalArtifactBytes            = 256 << 20
	maxProposalRedirects                = 5
	proposalDownloadTimeout             = 2 * time.Minute
	maxProposalDismissReasonCharacters  = 500
	maxDecidedProposalsShown            = 20
	proposalRebootOutsideWindowVar      = "reboot_the_only_server_of_a_pool_outside_the_maintenance_window=true"
	fleetRebootCheckName                = "security_updates/no_reboot_waits"
)

var (
	proposalPrepRunTimeLimit = 5 * time.Minute
	proposalVersionPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	proposalSHA256Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	proposalFindingSanitizer = regexp.MustCompile(`[^a-z0-9._:/-]+`)
)

// proposalRuntime tracks background proposal apply goroutines so shutdown waits
// for them cleanly, and serializes full commit+playbook applications so two
// concurrent approvals never race between pushing and running MMX.
type proposalRuntime struct {
	wg      sync.WaitGroup
	applyMu sync.Mutex
}

// upgradeForAgentProposals is database format 10: widens
// triage_agent_runs.purpose to allow 'proposal_prep', widens
// triage_agent_requests.kind to allow 'propose_change', and creates the
// agent_proposals table and indexes.
func upgradeForAgentProposals(tx *sql.Tx) error {
	for _, statement := range []string{
		`CREATE TABLE triage_agent_runs_new (` + triageAgentRunsTableColumnsFormat10 + `)`,
		`INSERT INTO triage_agent_runs_new(` + triageAgentRunsColumnNames + `) SELECT ` + triageAgentRunsColumnNames + ` FROM triage_agent_runs`,
		`DROP TABLE triage_agent_runs`,
		`ALTER TABLE triage_agent_runs_new RENAME TO triage_agent_runs`,
		triageAgentRunsStartedAtIndex,
		`CREATE TABLE triage_agent_requests_new (` + triageAgentRequestsTableColumns + `)`,
		`INSERT INTO triage_agent_requests_new(` + triageAgentRequestsColumnNames + `) SELECT ` + triageAgentRequestsColumnNames + ` FROM triage_agent_requests`,
		`DROP TABLE triage_agent_requests`,
		`ALTER TABLE triage_agent_requests_new RENAME TO triage_agent_requests`,
		agentProposalsSchema,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

// AgentProposal is a verified 1-click change or maintenance proposal prepared
// by the triage agent for an administrator to approve and apply or dismiss.
type AgentProposal struct {
	ID                            string    `json:"id"`
	ProposalKey                   string    `json:"proposal_key"`
	FindingID                     string    `json:"finding_id,omitempty"`
	Title                         string    `json:"title"`
	Summary                       string    `json:"summary"`
	Recommendation                string    `json:"recommendation"`
	Status                        string    `json:"status"`
	RunID                         string    `json:"run_id,omitempty"`
	RequestID                     string    `json:"request_id,omitempty"`
	BaseCommitID                  string    `json:"base_commit_id,omitempty"`
	CommitID                      string    `json:"commit_id,omitempty"`
	PrivateRef                    string    `json:"-"`
	ChangedPaths                  []string  `json:"changed_paths,omitempty"`
	Diff                          string    `json:"diff,omitempty"`
	DiffTruncated                 bool      `json:"diff_truncated,omitempty"`
	Playbook                      string    `json:"playbook,omitempty"`
	PlaybookSHA256                string    `json:"playbook_sha256,omitempty"`
	Inventory                     string    `json:"inventory,omitempty"`
	LimitNodes                    string    `json:"limit_nodes,omitempty"`
	AllowOutsideMaintenanceWindow bool      `json:"allow_outside_maintenance_window,omitempty"`
	CreatedAt                     time.Time `json:"created_at"`
	DecidedAt                     time.Time `json:"decided_at,omitempty"`
	DecidedByMemberID             string    `json:"decided_by_member_id,omitempty"`
	DecidedByName                 string    `json:"decided_by_name,omitempty"`
	DismissReason                 string    `json:"dismiss_reason,omitempty"`
	AppliedCommitID               string    `json:"applied_commit_id,omitempty"`
	ApplyOutput                   string    `json:"apply_output,omitempty"`
	ApplyError                    string    `json:"apply_error,omitempty"`
	AppliedAt                     time.Time `json:"applied_at,omitempty"`
}

func (p AgentProposal) Open() bool { return p.Status == proposalStatusOpen }

func (p AgentProposal) URL() string { return "/approvals/proposals/" + p.ID }

func (p AgentProposal) RecommendationLabel() string {
	switch p.Recommendation {
	case "approve":
		return "Recommended: Approve"
	case "optional":
		return "Optional"
	case "dismiss":
		return "Recommended: Dismiss"
	default:
		return p.Recommendation
	}
}

func (p AgentProposal) StateLabel() string {
	switch p.Status {
	case proposalStatusOpen:
		return "Waiting for an administrator"
	case proposalStatusApproved:
		return "Approved (queued to apply)"
	case proposalStatusApplying:
		return "Applying"
	case proposalStatusApplied:
		return "Applied"
	case proposalStatusFailed:
		return "Failed"
	case proposalStatusDismissed:
		return "Dismissed"
	case proposalStatusSuperseded:
		return "Superseded"
	default:
		return p.Status
	}
}

func (p AgentProposal) Tone() string {
	switch p.Status {
	case proposalStatusOpen, proposalStatusFailed:
		return "warn"
	case proposalStatusApproved, proposalStatusApplying:
		return "work"
	case proposalStatusApplied:
		return "ok"
	default:
		return ""
	}
}

func (p AgentProposal) ShortCommitID() string {
	if len(p.CommitID) > 7 {
		return p.CommitID[:7]
	}
	return p.CommitID
}

func (p AgentProposal) ShortAppliedCommitID() string {
	if len(p.AppliedCommitID) > 7 {
		return p.AppliedCommitID[:7]
	}
	return p.AppliedCommitID
}

const agentProposalColumns = `id,proposal_key,finding_id,title,summary,recommendation,status,run_id,request_id,base_commit_id,commit_id,private_ref,changed_paths_json,diff,diff_truncated,playbook,playbook_sha256,inventory,limit_nodes,allow_outside_maintenance_window,created_at,decided_at,decided_by_member_id,decided_by_name,dismiss_reason,applied_commit_id,apply_output,apply_error,applied_at`

func scanAgentProposal(scanner interface{ Scan(...any) error }) (AgentProposal, error) {
	var p AgentProposal
	var changedPathsJSON string
	var diffTruncated, allowOutside int
	var createdAt, decidedAt, appliedAt int64
	if err := scanner.Scan(
		&p.ID, &p.ProposalKey, &p.FindingID, &p.Title, &p.Summary, &p.Recommendation, &p.Status,
		&p.RunID, &p.RequestID, &p.BaseCommitID, &p.CommitID, &p.PrivateRef,
		&changedPathsJSON, &p.Diff, &diffTruncated,
		&p.Playbook, &p.PlaybookSHA256, &p.Inventory, &p.LimitNodes, &allowOutside,
		&createdAt, &decidedAt, &p.DecidedByMemberID, &p.DecidedByName, &p.DismissReason,
		&p.AppliedCommitID, &p.ApplyOutput, &p.ApplyError, &appliedAt,
	); err != nil {
		return AgentProposal{}, err
	}
	p.DiffTruncated = diffTruncated != 0
	p.AllowOutsideMaintenanceWindow = allowOutside != 0
	if createdAt > 0 {
		p.CreatedAt = time.Unix(createdAt, 0).UTC()
	}
	if decidedAt > 0 {
		p.DecidedAt = time.Unix(decidedAt, 0).UTC()
	}
	if appliedAt > 0 {
		p.AppliedAt = time.Unix(appliedAt, 0).UTC()
	}
	if changedPathsJSON != "" {
		_ = json.Unmarshal([]byte(changedPathsJSON), &p.ChangedPaths)
	}
	return p, nil
}

func readAgentProposals(ctx context.Context, tx rowQuerier, where string, args ...any) ([]AgentProposal, error) {
	q, ok := tx.(interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	})
	if !ok {
		return nil, errors.New("cannot query proposals")
	}
	query := `SELECT ` + agentProposalColumns + ` FROM agent_proposals`
	if where != "" {
		query += ` WHERE ` + where
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var out []AgentProposal
	for rows.Next() {
		p, err := scanAgentProposal(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// canonicalSoftwareFindingID produces a deterministic finding ID for one open
// software finding bullet so proposals can cover or suppress that exact item.
func canonicalSoftwareFindingID(finding string) string {
	normalized := strings.Join(strings.Fields(strings.ToLower(finding)), " ")
	sum := sha256.Sum256([]byte(normalized))
	return "software_finding:" + hex.EncodeToString(sum[:])[:12]
}

// canonicalFleetCheckID produces a deterministic finding ID for one specific
// occurrence of a server's fleet-view check. Including since ensures that
// dismissing or handling one reboot wait never suppresses a future reboot wait.
func canonicalFleetCheckID(node, check string, since time.Time) string {
	n := strings.Trim(proposalFindingSanitizer.ReplaceAllString(strings.ToLower(strings.TrimSpace(node)), "_"), "_")
	c := strings.Trim(proposalFindingSanitizer.ReplaceAllString(strings.ToLower(strings.TrimSpace(check)), "_"), "_")
	if n == "" {
		n = "unknown"
	}
	if c == "" {
		c = "unknown"
	}
	id := "fleet_check:" + n + ":" + c
	if !since.IsZero() {
		id += ":" + strings.ToLower(since.UTC().Format("20060102T150405Z"))
	}
	if len(id) > 128 {
		sum := sha256.Sum256([]byte(id))
		id = id[:115] + ":" + hex.EncodeToString(sum[:])[:12]
	}
	return id
}

// isAllowedProposalPath checks the strict allowlist of paths a 1-click proposal
// may touch in the systems repository.
func isAllowedProposalPath(relPath string) bool {
	if relPath == "mmx_project_settings.yml" || relPath == "software_outside_the_distribution.yml" {
		return true
	}
	if !strings.HasPrefix(relPath, "triage_agent_notes/") {
		return false
	}
	rest := strings.TrimPrefix(relPath, "triage_agent_notes/")
	if rest == "" {
		return false
	}
	for _, part := range strings.Split(rest, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func isAllowedProposalRegularMode(mode string) bool {
	return mode == "100644" || mode == "100755"
}

// validateProposalPlaybook checks the strict allowlist of checked-in playbooks
// and flags a 1-click proposal may request.
func validateProposalPlaybook(playbook, inventory, limitNodes string, allowOutsideWindow bool) error {
	if playbook == "" {
		if inventory != "" || limitNodes != "" || allowOutsideWindow {
			return errors.New("inventory, limit, and allow-outside-maintenance-window require a playbook")
		}
		return nil
	}
	if err := triageagent.CheckPlaybookPath(playbook); err != nil {
		return err
	}
	if err := triageagent.CheckInventoryName(inventory); err != nil {
		return err
	}
	switch playbook {
	case "playbooks/reboot_servers_after_updates.yml":
		if limitNodes != "" {
			return errors.New("playbooks/reboot_servers_after_updates.yml does not accept --limit")
		}
		return nil
	case "playbooks/update_database_servers.yml", "playbooks/apply_set_aside_findings.yml":
		if limitNodes != "" {
			return fmt.Errorf("%s does not accept --limit", playbook)
		}
		if allowOutsideWindow {
			return fmt.Errorf("%s does not accept --allow-outside-maintenance-window", playbook)
		}
		return nil
	case "playbooks/every_server.yml":
		if allowOutsideWindow {
			return errors.New("playbooks/every_server.yml does not accept --allow-outside-maintenance-window")
		}
		return nil
	default:
		return fmt.Errorf("playbook %q is not in the 1-click proposal allowlist (allowed: playbooks/reboot_servers_after_updates.yml, playbooks/update_database_servers.yml, playbooks/apply_set_aside_findings.yml, playbooks/every_server.yml)", playbook)
	}
}

type softwarePinUpdate struct {
	Program    string
	OldVersion string
	NewVersion string
	OldURL     string
	NewURL     string
	NewSHA256  string
}

func decodeSingleYAMLMapping(data []byte, path string) (map[string]any, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s must be a single YAML mapping document", path)
	}
	// Check for duplicate keys recursively in YAML nodes so an attacker cannot
	// shadow a validated field with a later duplicate key.
	if err := checkNoDuplicateYAMLKeys(doc.Content[0], path); err != nil {
		return nil, err
	}
	var out map[string]any
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return out, nil
}

func checkNoDuplicateYAMLKeys(node *yaml.Node, where string) error {
	if node == nil {
		return nil
	}
	switch node.Kind {
	case yaml.MappingNode:
		seen := make(map[string]bool, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			k := node.Content[i].Value
			if seen[k] {
				return fmt.Errorf("%s has duplicate YAML key %q", where, k)
			}
			seen[k] = true
			if err := checkNoDuplicateYAMLKeys(node.Content[i+1], where+"."+k); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if err := checkNoDuplicateYAMLKeys(item, where); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateProposalVersion(v string) error {
	if !proposalVersionPattern.MatchString(v) {
		return fmt.Errorf("version %q must match ^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$", v)
	}
	if strings.Contains(v, "..") || strings.Contains(v, "{{") || strings.Contains(v, "}}") {
		return fmt.Errorf("version %q contains a disallowed sequence", v)
	}
	return nil
}

// sameUpstreamReleaseRepo verifies that newURL stays on the exact same HTTPS
// host and upstream repository/release prefix as oldURL, rejecting traversal,
// userinfo, fragments, query tricks, and percent-encoded path separators.
func sameUpstreamReleaseRepo(oldRaw, newRaw string) error {
	checkURL := func(raw string) (*url.URL, []string, error) {
		if raw == "" || strings.ContainsFunc(raw, unicode.IsControl) {
			return nil, nil, errors.New("URL is empty or contains control characters")
		}
		lower := strings.ToLower(raw)
		for _, forbidden := range []string{"..", "\\", "%2e", "%2f", "%5c", "@"} {
			if strings.Contains(lower, forbidden) {
				return nil, nil, fmt.Errorf("URL %q contains disallowed sequence %q", raw, forbidden)
			}
		}
		u, err := url.Parse(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("parse URL %q: %w", raw, err)
		}
		if u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
			return nil, nil, fmt.Errorf("URL %q must be a plain https URL without userinfo, query, or fragment", raw)
		}
		if u.Path == "" || !strings.HasPrefix(u.Path, "/") || path.Clean(u.Path) != u.Path {
			return nil, nil, fmt.Errorf("URL %q has an unnormalized path", raw)
		}
		segs := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
		for _, s := range segs {
			if s == "" || s == "." || s == ".." {
				return nil, nil, fmt.Errorf("URL %q has an invalid path segment", raw)
			}
		}
		return u, segs, nil
	}
	oldU, oldSegs, err := checkURL(oldRaw)
	if err != nil {
		return fmt.Errorf("existing download_url: %w", err)
	}
	newU, newSegs, err := checkURL(newRaw)
	if err != nil {
		return fmt.Errorf("proposed download_url: %w", err)
	}
	oldHost := strings.ToLower(oldU.Host)
	newHost := strings.ToLower(newU.Host)
	if oldHost != newHost {
		return fmt.Errorf("download_url host changed from %q to %q", oldHost, newHost)
	}
	switch oldHost {
	case "github.com", "gitlab.com", "codeberg.org":
		if len(oldSegs) < 4 || len(newSegs) < 4 {
			return fmt.Errorf("download_url on %s must include owner, repository, and release path", oldHost)
		}
		if oldSegs[0] != newSegs[0] || oldSegs[1] != newSegs[1] || oldSegs[2] != newSegs[2] {
			return fmt.Errorf("download_url changed upstream repository or category from /%s/%s/%s to /%s/%s/%s",
				oldSegs[0], oldSegs[1], oldSegs[2], newSegs[0], newSegs[1], newSegs[2])
		}
		if oldSegs[2] == "releases" && oldSegs[3] != newSegs[3] {
			return fmt.Errorf("download_url changed release path from /%s/%s/%s/%s to /%s/%s/%s/%s",
				oldSegs[0], oldSegs[1], oldSegs[2], oldSegs[3], newSegs[0], newSegs[1], newSegs[2], newSegs[3])
		}
	case "storage.googleapis.com":
		if len(oldSegs) < 3 || len(newSegs) < 3 || oldSegs[0] != newSegs[0] || oldSegs[1] != newSegs[1] {
			return fmt.Errorf("download_url changed GCS bucket or prefix on %s", oldHost)
		}
	default:
		if len(oldSegs) < 2 || len(newSegs) < 2 || oldSegs[0] != newSegs[0] {
			return fmt.Errorf("download_url changed top-level path prefix on %s", oldHost)
		}
	}
	return nil
}

// validateMMXProjectSettingsChange ensures ONLY version, download_url, and
// sha256 on already-existing entries under vars.stack_software changed.
func validateMMXProjectSettingsChange(oldData, newData []byte) ([]softwarePinUpdate, error) {
	oldMap, err := decodeSingleYAMLMapping(oldData, "mmx_project_settings.yml (base)")
	if err != nil {
		return nil, err
	}
	newMap, err := decodeSingleYAMLMapping(newData, "mmx_project_settings.yml (proposed)")
	if err != nil {
		return nil, err
	}
	if len(oldMap) != len(newMap) {
		return nil, errors.New("mmx_project_settings.yml proposals may not add or remove top-level keys")
	}
	for k, oldVal := range oldMap {
		newVal, ok := newMap[k]
		if !ok {
			return nil, fmt.Errorf("mmx_project_settings.yml proposal removed top-level key %q", k)
		}
		if k == "vars" {
			continue
		}
		if !reflect.DeepEqual(oldVal, newVal) {
			return nil, fmt.Errorf("mmx_project_settings.yml proposal changed top-level key %q (only vars.stack_software pins may change)", k)
		}
	}
	oldVars, ok1 := oldMap["vars"].(map[string]any)
	newVars, ok2 := newMap["vars"].(map[string]any)
	if !ok1 || !ok2 {
		return nil, errors.New("mmx_project_settings.yml must have a vars mapping")
	}
	if len(oldVars) != len(newVars) {
		return nil, errors.New("mmx_project_settings.yml proposals may not add or remove keys under vars")
	}
	for k, oldVal := range oldVars {
		newVal, ok := newVars[k]
		if !ok {
			return nil, fmt.Errorf("mmx_project_settings.yml proposal removed vars.%s", k)
		}
		if k == "stack_software" {
			continue
		}
		if !reflect.DeepEqual(oldVal, newVal) {
			return nil, fmt.Errorf("mmx_project_settings.yml proposal changed vars.%s (only vars.stack_software pins may change)", k)
		}
	}
	oldSoft, ok1 := oldVars["stack_software"].(map[string]any)
	newSoft, ok2 := newVars["stack_software"].(map[string]any)
	if !ok1 || !ok2 {
		return nil, errors.New("mmx_project_settings.yml must have a vars.stack_software mapping")
	}
	if len(oldSoft) != len(newSoft) {
		return nil, errors.New("mmx_project_settings.yml proposals may not add or remove programs under vars.stack_software")
	}
	var updates []softwarePinUpdate
	for prog, oldEntryRaw := range oldSoft {
		newEntryRaw, ok := newSoft[prog]
		if !ok {
			return nil, fmt.Errorf("mmx_project_settings.yml proposal removed vars.stack_software.%s", prog)
		}
		if reflect.DeepEqual(oldEntryRaw, newEntryRaw) {
			continue
		}
		oldEntry, ok1 := oldEntryRaw.(map[string]any)
		newEntry, ok2 := newEntryRaw.(map[string]any)
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("vars.stack_software.%s must be a mapping", prog)
		}
		if len(oldEntry) != len(newEntry) {
			return nil, fmt.Errorf("vars.stack_software.%s proposal may not add or remove fields", prog)
		}
		for field, oldFieldVal := range oldEntry {
			newFieldVal, exists := newEntry[field]
			if !exists {
				return nil, fmt.Errorf("vars.stack_software.%s removed field %q", prog, field)
			}
			if field == "version" || field == "download_url" || field == "sha256" {
				continue
			}
			if !reflect.DeepEqual(oldFieldVal, newFieldVal) {
				return nil, fmt.Errorf("vars.stack_software.%s changed disallowed field %q", prog, field)
			}
		}
		oldVer, ok1 := oldEntry["version"].(string)
		newVer, ok2 := newEntry["version"].(string)
		oldURL, ok3 := oldEntry["download_url"].(string)
		newURL, ok4 := newEntry["download_url"].(string)
		oldHash, ok5 := oldEntry["sha256"].(string)
		newHash, ok6 := newEntry["sha256"].(string)
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
			return nil, fmt.Errorf("vars.stack_software.%s must keep string version, download_url, and sha256", prog)
		}
		_ = oldHash
		if err := validateProposalVersion(newVer); err != nil {
			return nil, fmt.Errorf("vars.stack_software.%s: %w", prog, err)
		}
		if !proposalSHA256Pattern.MatchString(newHash) {
			return nil, fmt.Errorf("vars.stack_software.%s sha256 must be 64 lowercase hexadecimal characters", prog)
		}
		if err := sameUpstreamReleaseRepo(oldURL, newURL); err != nil {
			return nil, fmt.Errorf("vars.stack_software.%s: %w", prog, err)
		}
		updates = append(updates, softwarePinUpdate{
			Program:    prog,
			OldVersion: oldVer,
			NewVersion: newVer,
			OldURL:     oldURL,
			NewURL:     newURL,
			NewSHA256:  newHash,
		})
	}
	if len(updates) == 0 {
		return nil, errors.New("mmx_project_settings.yml changed without updating any vars.stack_software pin")
	}
	return updates, nil
}

// validateSoftwareOutsideDistributionChange enforces deletion-only cleanup of
// top-level entries under software_outside_the_distribution: remaining entries
// must be completely unchanged so commands and URLs cannot be altered.
func validateSoftwareOutsideDistributionChange(oldData, newData []byte) error {
	oldMap, err := decodeSingleYAMLMapping(oldData, "software_outside_the_distribution.yml (base)")
	if err != nil {
		return err
	}
	newMap, err := decodeSingleYAMLMapping(newData, "software_outside_the_distribution.yml (proposed)")
	if err != nil {
		return err
	}
	if len(oldMap) != len(newMap) {
		return errors.New("software_outside_the_distribution.yml proposals may not add or remove top-level keys")
	}
	for k, oldVal := range oldMap {
		newVal, ok := newMap[k]
		if !ok {
			return fmt.Errorf("software_outside_the_distribution.yml removed top-level key %q", k)
		}
		if k == "software_outside_the_distribution" {
			continue
		}
		if !reflect.DeepEqual(oldVal, newVal) {
			return fmt.Errorf("software_outside_the_distribution.yml changed top-level key %q", k)
		}
	}
	oldEntries, ok1 := oldMap["software_outside_the_distribution"].(map[string]any)
	newEntries, ok2 := newMap["software_outside_the_distribution"].(map[string]any)
	if !ok1 || !ok2 {
		return errors.New("software_outside_the_distribution.yml must contain a software_outside_the_distribution mapping")
	}
	for k, newVal := range newEntries {
		oldVal, exists := oldEntries[k]
		if !exists {
			return fmt.Errorf("software_outside_the_distribution.yml proposals may only remove unused entries, not add %q", k)
		}
		if !reflect.DeepEqual(oldVal, newVal) {
			return fmt.Errorf("software_outside_the_distribution.yml proposals may only remove entire unused entries, not modify %q", k)
		}
	}
	if len(newEntries) >= len(oldEntries) {
		return errors.New("software_outside_the_distribution.yml changed without removing any entry")
	}
	return nil
}

func allowedProposalRedirectHost(initialHost, redirectHost string) bool {
	initH := strings.ToLower(initialHost)
	redirH := strings.ToLower(redirectHost)
	if initH == redirH {
		return true
	}
	switch initH {
	case "github.com":
		switch redirH {
		case "objects.githubusercontent.com", "release-assets.githubusercontent.com", "github-releases.githubusercontent.com", "codeload.github.com":
			return true
		}
	case "gitlab.com":
		return strings.HasSuffix(redirH, ".gitlab.com")
	}
	return false
}

// proposalArtifactHTTPClient builds an SSRF-safe HTTPS client that follows up
// to 5 redirects strictly to allowlisted release/CDN hosts for initialURL.
func (a *App) proposalArtifactHTTPClient(initialURL string) (*http.Client, error) {
	if a.proposalHTTPClient != nil {
		return a.proposalHTTPClient(initialURL), nil
	}
	parsed, err := url.Parse(initialURL)
	if err != nil {
		return nil, err
	}
	initialHost := strings.ToLower(parsed.Hostname())
	dialer := &net.Dialer{Timeout: 30 * time.Second}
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
		Timeout: proposalDownloadTimeout,
		Transport: &http.Transport{
			DialContext:            dialer.DialContext,
			Proxy:                  nil,
			TLSHandshakeTimeout:    30 * time.Second,
			ResponseHeaderTimeout:  30 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			MaxIdleConns:           1,
			IdleConnTimeout:        time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxProposalRedirects {
				return fmt.Errorf("more than %d redirects", maxProposalRedirects)
			}
			if req.URL.Scheme != "https" || req.URL.User != nil {
				return errors.New("redirect left HTTPS or included userinfo")
			}
			if !allowedProposalRedirectHost(initialHost, req.URL.Hostname()) {
				return fmt.Errorf("redirect to host %q is not allowlisted for %q", req.URL.Hostname(), initialHost)
			}
			return nil
		},
	}, nil
}

// verifyProposalArtifactSHA256 downloads downloadURL through the SSRF-safe
// redirect-aware client and verifies its exact SHA-256 digest.
func (a *App) verifyProposalArtifactSHA256(ctx context.Context, downloadURL, expectedSHA256 string) error {
	client, err := a.proposalArtifactHTTPClient(downloadURL)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, proposalDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "MMHotline-Proposal-Verifier")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", downloadURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected HTTP status %d", downloadURL, resp.StatusCode)
	}
	hasher := sha256.New()
	n, err := io.Copy(hasher, io.LimitReader(resp.Body, maxProposalArtifactBytes+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", downloadURL, err)
	}
	if n > maxProposalArtifactBytes {
		return fmt.Errorf("download %s exceeds maximum allowed size (%d MiB)", downloadURL, maxProposalArtifactBytes/(1<<20))
	}
	actual := hex.EncodeToString(hasher.Sum(nil))
	if actual != expectedSHA256 {
		return fmt.Errorf("SHA-256 mismatch for %s: downloaded %s, proposed %s", downloadURL, actual, expectedSHA256)
	}
	return nil
}

// runMMXValidate runs `mmx validate` against an exported candidate systems
// repository tree without touching MMHotline's working tree.
func (a *App) runMMXValidate(ctx context.Context, dir string) error {
	if a.proposalMMXValidate != nil {
		return a.proposalMMXValidate(ctx, dir)
	}
	program, err := FindMMXProgram(a.triageAgent.mmxSearchPath)
	if err != nil {
		return fmt.Errorf("cannot run mmx validate: %w", err)
	}
	runCtx, cancel := context.WithTimeout(ctx, mmxReadingTimeLimit)
	defer cancel()
	cmd := exec.CommandContext(runCtx, program, "validate")
	cmd.Dir = dir
	cmd.Env = mmxEnvironment(a.Store.Dir)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > maximumMMXMessage {
			msg = msg[:maximumMMXMessage] + "…"
		}
		return fmt.Errorf("mmx validate failed: %s", msg)
	}
	return nil
}

// validateProposalEdge enforces path allowlist, file mode restrictions, and
// structural YAML + artifact SHA-256 checks between parentCommit and commit.
func (a *App) validateProposalEdge(ctx context.Context, repoDir, parentCommit, commit string, changes []systemsrepository.ProposalFileChange, verifiedArtifacts map[string]bool) error {
	for _, ch := range changes {
		if !isAllowedProposalPath(ch.Path) {
			return fmt.Errorf("path %q is outside the 1-click proposal allowlist (only mmx_project_settings.yml, software_outside_the_distribution.yml, and triage_agent_notes/* are permitted)", ch.Path)
		}
		switch ch.Status {
		case "A", "M", "D":
		default:
			return fmt.Errorf("path %q has unsupported Git status %q", ch.Path, ch.Status)
		}
		if ch.Status != "D" && !isAllowedProposalRegularMode(ch.NewMode) {
			return fmt.Errorf("path %q has disallowed file mode %s (symlinks and submodules are not permitted)", ch.Path, ch.NewMode)
		}
		switch ch.Path {
		case "mmx_project_settings.yml":
			if ch.Status != "M" || ch.NewMode != "100644" {
				return errors.New("mmx_project_settings.yml may only be modified as a regular file")
			}
			oldData, ok1, err := systemsrepository.FileContentAtCommit(ctx, repoDir, parentCommit, ch.Path, maximumPlaybookFileBytes)
			if err != nil || !ok1 {
				return fmt.Errorf("read base mmx_project_settings.yml: %w", err)
			}
			newData, ok2, err := systemsrepository.FileContentAtCommit(ctx, repoDir, commit, ch.Path, maximumPlaybookFileBytes)
			if err != nil || !ok2 {
				return fmt.Errorf("read proposed mmx_project_settings.yml: %w", err)
			}
			updates, err := validateMMXProjectSettingsChange(oldData, newData)
			if err != nil {
				return err
			}
			for _, u := range updates {
				cacheKey := u.NewURL + "\x00" + u.NewSHA256
				if verifiedArtifacts[cacheKey] {
					continue
				}
				if err := a.verifyProposalArtifactSHA256(ctx, u.NewURL, u.NewSHA256); err != nil {
					return fmt.Errorf("vars.stack_software.%s (%s): %w", u.Program, u.NewVersion, err)
				}
				verifiedArtifacts[cacheKey] = true
			}
		case "software_outside_the_distribution.yml":
			if ch.Status != "M" || ch.NewMode != "100644" {
				return errors.New("software_outside_the_distribution.yml may only be modified as a regular file")
			}
			oldData, ok1, err := systemsrepository.FileContentAtCommit(ctx, repoDir, parentCommit, ch.Path, maximumPlaybookFileBytes)
			if err != nil || !ok1 {
				return fmt.Errorf("read base software_outside_the_distribution.yml: %w", err)
			}
			newData, ok2, err := systemsrepository.FileContentAtCommit(ctx, repoDir, commit, ch.Path, maximumPlaybookFileBytes)
			if err != nil || !ok2 {
				return fmt.Errorf("read proposed software_outside_the_distribution.yml: %w", err)
			}
			if err := validateSoftwareOutsideDistributionChange(oldData, newData); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) validateProposalTreeWithMMX(ctx context.Context, repoDir, commitID string) error {
	tmpDir, err := os.MkdirTemp("", "mmhotline-proposal-validate-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	if err := systemsrepository.ExportCommitTree(ctx, repoDir, commitID, tmpDir); err != nil {
		return fmt.Errorf("export candidate commit for validation: %w", err)
	}
	return a.runMMXValidate(ctx, tmpDir)
}

// currentValidProposalFindingIDs computes all currently active canonical
// finding IDs (from open_software_findings.md at baseCommit and optional
// tipCommit, plus current fleet-view attention checks).
func (a *App) currentValidProposalFindingIDs(ctx context.Context, repoDir, baseCommit, tipCommit string) map[string]bool {
	valid := map[string]bool{}
	addFromCommit := func(commit string) {
		if commit == "" {
			return
		}
		data, ok, err := systemsrepository.FileContentAtCommit(ctx, repoDir, commit, filepath.Join("triage_agent_notes", "open_software_findings.md"), openSoftwareFindingsMaxBytes)
		if err != nil || !ok {
			return
		}
		for _, finding := range parseOpenSoftwareFindingsText(string(data)) {
			valid[canonicalSoftwareFindingID(finding)] = true
		}
	}
	addFromCommit(baseCommit)
	if tipCommit != "" && tipCommit != baseCommit {
		addFromCommit(tipCommit)
	}
	// Also inspect live fleet view for current attention checks.
	if a.FleetViewSocket != "" {
		if fv, err := readFleetView(ctx, a.FleetViewSocket); err == nil {
			for _, node := range fv.Nodes {
				if node.Report == nil {
					continue
				}
				for _, att := range node.Report.Summary.Attention {
					if att.Check != "" {
						valid[canonicalFleetCheckID(node.Name, att.Check, att.Since)] = true
					}
				}
			}
		}
	}
	return valid
}

// decideProposeChange validates, stages, and records a 1-click proposal from
// the triage agent. Nothing is pushed or executed until an administrator
// approves it.
func (a *App) decideProposeChange(run *triageAgentActiveRun, requestID string, request triageagent.AgentRequest, bundle []byte) triageagent.Answer {
	refused := func(message string) triageagent.Answer {
		return triageagent.Answer{Outcome: triageagent.Refused, Message: message}
	}
	base := run.request.SystemsRepositoryBaseCommitID
	if base == "" {
		return refused("This run has no systems repository, so MMHotline cannot record a proposal.")
	}
	if run.purpose == "commit_review" {
		return refused("A commit review run submits no proposals. Use mmhotline triage-agent review-commit.")
	}
	if err := validateProposalPlaybook(request.Playbook, request.Inventory, request.ProposalLimitNodes, request.ProposalAllowOutsideWindow); err != nil {
		return refused("MMHotline refused the proposal: " + err.Error() + ".")
	}
	if request.ProposalBranch != "" && len(bundle) == 0 {
		return refused("MMHotline refused the proposal: --branch was given, but no commits were bundled from that branch.")
	}
	if request.ProposalBranch == "" && len(bundle) > 0 {
		return refused("MMHotline refused the proposal: commits were sent without --branch.")
	}

	// Refuse immediately if this exact proposal_key or finding_id was already
	// applied or dismissed by an administrator.
	var alreadyHandledStatus string
	if err := a.Store.WithTransaction(run.ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(run.ctx, `SELECT status FROM agent_proposals WHERE (proposal_key=? OR (? != '' AND finding_id=?)) AND status IN ('dismissed','applied') ORDER BY created_at DESC LIMIT 1`,
			request.ProposalKey, request.ProposalFindingID, request.ProposalFindingID).Scan(&alreadyHandledStatus)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}); err != nil {
		return refused("MMHotline could not check existing proposals.")
	}
	if alreadyHandledStatus != "" {
		return refused(fmt.Sprintf("MMHotline refused the proposal: an administrator already %s a proposal for this item.", alreadyHandledStatus))
	}

	repoDir := filepath.Join(a.Store.Dir, systemsrepository.DirectoryName)
	proposalID := NewID()
	var staged systemsrepository.StagedProposal
	verifiedArtifacts := map[string]bool{}
	if request.ProposalBranch != "" {
		var err error
		staged, err = systemsrepository.StageProposalBundle(
			run.ctx, repoDir, proposalID, base, request.ProposalBranch, bundle,
			func(ctx context.Context, dir, parent, commit string, changes []systemsrepository.ProposalFileChange) error {
				return a.validateProposalEdge(ctx, dir, parent, commit, changes, verifiedArtifacts)
			},
			func(ctx context.Context, dir, baseCommit, tipCommit string) error {
				return a.validateProposalTreeWithMMX(ctx, dir, tipCommit)
			},
		)
		if err != nil {
			return refused("MMHotline refused the proposal: " + err.Error())
		}
	}
	cleanupStaged := func() {
		if staged.PrivateRef != "" {
			_ = systemsrepository.DeleteProposalRef(context.WithoutCancel(run.ctx), repoDir, staged.PrivateRef)
		}
	}

	// Validate finding_id against active findings so the agent cannot pass a
	// fabricated or misspelled finding ID.
	if request.ProposalFindingID != "" {
		validIDs := a.currentValidProposalFindingIDs(run.ctx, repoDir, base, staged.CommitID)
		if !validIDs[request.ProposalFindingID] {
			cleanupStaged()
			return refused(fmt.Sprintf("MMHotline refused the proposal: --finding-id %q does not match any active finding.", request.ProposalFindingID))
		}
	}

	// Freeze playbook SHA-256 and confirm both playbook and inventory exist at
	// the target commit.
	targetCommit := staged.CommitID
	if targetCommit == "" {
		targetCommit = base
	}
	var playbookSHA256 string
	if request.Playbook != "" {
		hash, ok, err := systemsrepository.FileHashAtCommit(run.ctx, repoDir, targetCommit, request.Playbook)
		if err != nil {
			cleanupStaged()
			return refused("MMHotline could not read the playbook from the systems repository: " + err.Error())
		}
		if !ok {
			cleanupStaged()
			return refused(fmt.Sprintf("MMHotline refused the proposal: %s does not exist in the systems repository.", request.Playbook))
		}
		invPath := filepath.Join("inventories", request.Inventory+".yml")
		if _, invOK, invErr := systemsrepository.FileHashAtCommit(run.ctx, repoDir, targetCommit, invPath); invErr != nil || !invOK {
			cleanupStaged()
			return refused(fmt.Sprintf("MMHotline refused the proposal: inventory file %s does not exist in the systems repository.", invPath))
		}
		playbookSHA256 = hash
	}

	changedPathsJSON, err := json.Marshal(append([]string{}, staged.ChangedPaths...))
	if err != nil {
		cleanupStaged()
		return refused("MMHotline could not encode changed paths.")
	}
	var oldRefsToDelete []string
	now := a.Now().UTC().Unix()
	err = a.Store.WithTransaction(context.WithoutCancel(run.ctx), func(tx *sql.Tx) error {
		// Supersede any earlier open proposal with the same proposal_key.
		rows, err := tx.Query(`SELECT id, private_ref FROM agent_proposals WHERE proposal_key=? AND status=?`, request.ProposalKey, proposalStatusOpen)
		if err != nil {
			return err
		}
		var supersedeIDs []string
		for rows.Next() {
			var id, ref string
			if err := rows.Scan(&id, &ref); err != nil {
				rows.Close()
				return err
			}
			supersedeIDs = append(supersedeIDs, id)
			if ref != "" {
				oldRefsToDelete = append(oldRefsToDelete, ref)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, oldID := range supersedeIDs {
			if _, err := tx.Exec(`UPDATE agent_proposals SET status=?, decided_at=? WHERE id=?`, proposalStatusSuperseded, now, oldID); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`INSERT INTO agent_proposals(id,proposal_key,finding_id,title,summary,recommendation,status,run_id,request_id,base_commit_id,commit_id,private_ref,changed_paths_json,diff,diff_truncated,playbook,playbook_sha256,inventory,limit_nodes,allow_outside_maintenance_window,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			proposalID, request.ProposalKey, request.ProposalFindingID, strings.TrimSpace(request.ProposalTitle), strings.TrimSpace(request.ProposalSummary), request.ProposalRecommendation, proposalStatusOpen,
			run.id, requestID, base, staged.CommitID, staged.PrivateRef, string(changedPathsJSON), staged.Diff, staged.DiffTruncated,
			request.Playbook, playbookSHA256, request.Inventory, request.ProposalLimitNodes, request.ProposalAllowOutsideWindow, now)
		return err
	})
	if err != nil {
		cleanupStaged()
		return refused("MMHotline could not save the proposal.")
	}
	for _, oldRef := range oldRefsToDelete {
		_ = systemsrepository.DeleteProposalRef(context.WithoutCancel(run.ctx), repoDir, oldRef)
	}
	msg := fmt.Sprintf("MMHotline validated and recorded proposal %s (%s).", proposalID, strings.TrimSpace(request.ProposalTitle))
	if link := systemSummaryPageLink(a.WebURL, "/approvals/proposals/"+proposalID); link != "" {
		msg += " Approval link: " + link
	}
	return triageagent.Answer{Outcome: triageagent.ReportRecorded, Message: msg}
}

// Proposals lists open (including approved/applying) and recently decided
// proposals for team members.
func (a *App) Proposals(ctx context.Context, p Principal) (open, decided []AgentProposal, err error) {
	err = a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := RequireMember(ctx, tx, p, false); err != nil {
			return err
		}
		if open, err = readAgentProposals(ctx, tx, `status IN ('open','approved','applying') ORDER BY created_at DESC, id DESC`); err != nil {
			return err
		}
		decided, err = readAgentProposals(ctx, tx, `status NOT IN ('open','approved','applying') ORDER BY coalesce(NULLIF(applied_at,0), NULLIF(decided_at,0), created_at) DESC, id DESC LIMIT ?`, maxDecidedProposalsShown)
		return err
	})
	return open, decided, err
}

// ProposalByID returns one proposal by ID for any signed-in team member or
// trusted local command.
func (a *App) ProposalByID(ctx context.Context, p Principal, id string) (AgentProposal, error) {
	var out AgentProposal
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := RequireMember(ctx, tx, p, false); err != nil {
			return err
		}
		list, err := readAgentProposals(ctx, tx, `id=?`, id)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return fmt.Errorf("%w: no proposal has ID %s", ErrNotFound, id)
		}
		out = list[0]
		return nil
	})
	return out, err
}

// ApproveProposal records an administrator's approval so the background loop
// pushes the frozen commit and runs any follow-up playbook.
func (a *App) ApproveProposal(ctx context.Context, p Principal, id string) (AgentProposal, error) {
	if a.everyoneLockedOut() {
		return AgentProposal{}, fmt.Errorf("%w: %s", ErrForbidden, everyoneLockedOutReason)
	}
	now := a.Now().UTC()
	var updated AgentProposal
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		m, err := RequireMember(ctx, tx, p, true)
		if err != nil {
			return err
		}
		list, err := readAgentProposals(ctx, tx, `id=?`, id)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return fmt.Errorf("%w: no proposal has ID %s", ErrNotFound, id)
		}
		prop := list[0]
		if prop.Status != proposalStatusOpen {
			return fmt.Errorf("%w: proposal %s is no longer open (%s)", ErrConflict, id, prop.StateLabel())
		}
		decidedByName := m.Name
		if p.UnixUser != "" {
			decidedByName = p.UnixUser
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_proposals SET status=?, decided_at=?, decided_by_member_id=?, decided_by_name=? WHERE id=?`,
			proposalStatusApproved, now.Unix(), m.ID, decidedByName, id); err != nil {
			return err
		}
		prop.Status = proposalStatusApproved
		prop.DecidedAt = now
		prop.DecidedByMemberID = m.ID
		prop.DecidedByName = decidedByName
		updated = prop
		return nil
	})
	return updated, err
}

// DismissProposal marks an open proposal dismissed, cleans up its private Git
// ref, and suppresses its finding ID from nagging in future summaries.
func (a *App) DismissProposal(ctx context.Context, p Principal, id, reason string) (AgentProposal, error) {
	reason = strings.TrimSpace(reason)
	if len([]rune(reason)) > maxProposalDismissReasonCharacters {
		return AgentProposal{}, fmt.Errorf("%w: dismiss reason must be at most %d characters", ErrInvalid, maxProposalDismissReasonCharacters)
	}
	now := a.Now().UTC()
	var updated AgentProposal
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		m, err := RequireMember(ctx, tx, p, true)
		if err != nil {
			return err
		}
		list, err := readAgentProposals(ctx, tx, `id=?`, id)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return fmt.Errorf("%w: no proposal has ID %s", ErrNotFound, id)
		}
		prop := list[0]
		if prop.Status != proposalStatusOpen {
			return fmt.Errorf("%w: proposal %s is no longer open (%s)", ErrConflict, id, prop.StateLabel())
		}
		decidedByName := m.Name
		if p.UnixUser != "" {
			decidedByName = p.UnixUser
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_proposals SET status=?, decided_at=?, decided_by_member_id=?, decided_by_name=?, dismiss_reason=? WHERE id=?`,
			proposalStatusDismissed, now.Unix(), m.ID, decidedByName, reason, id); err != nil {
			return err
		}
		prop.Status = proposalStatusDismissed
		prop.DecidedAt = now
		prop.DecidedByMemberID = m.ID
		prop.DecidedByName = decidedByName
		prop.DismissReason = reason
		updated = prop
		return nil
	})
	if err == nil && updated.PrivateRef != "" {
		_ = systemsrepository.DeleteProposalRef(ctx, filepath.Join(a.Store.Dir, systemsrepository.DirectoryName), updated.PrivateRef)
	}
	return updated, err
}

// failApplyingProposalsCutByRestart marks any proposal that was mid-apply when
// MMHotline restarted as failed so it is never silently re-applied.
func failApplyingProposalsCutByRestart(ctx context.Context, tx *sql.Tx, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE agent_proposals SET status=?, apply_error=?, applied_at=? WHERE status=?`,
		proposalStatusFailed, "MMHotline restarted while this proposal was being applied. Check the systems repository and servers before retrying.", now.Unix(), proposalStatusApplying)
	return err
}

// DriveApprovedProposals claims approved proposals and applies them off the
// main background scheduler loop.
func (a *App) DriveApprovedProposals(ctx context.Context) error {
	var approved []AgentProposal
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		var e error
		approved, e = readAgentProposals(ctx, tx, `status=? ORDER BY decided_at ASC, id ASC`, proposalStatusApproved)
		if e != nil {
			return e
		}
		for _, prop := range approved {
			if _, e = tx.ExecContext(ctx, `UPDATE agent_proposals SET status=? WHERE id=?`, proposalStatusApplying, prop.ID); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, prop := range approved {
		prop := prop
		a.proposals.wg.Go(func() { a.applyApprovedProposal(ctx, prop) })
	}
	return nil
}

// recordProposalCommitAdminApproval inserts a reviewed row into
// triage_agent_refused_commits right after pushing an administrator-approved
// proposal commit so checkCommitsThrough trusts the commit cleanly under
// signed_by_a_trusted_key_or_reviewed without bypassing commit trust.
func (a *App) recordProposalCommitAdminApproval(ctx context.Context, repoDir string, prop AgentProposal, pushedCommit string) error {
	now := a.Now().UTC()
	return a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		trustedMode, err := appliedTrustedCommits(ctx, tx)
		if err != nil {
			return err
		}
		if trustedMode != commitsTrustedWhenSignedByATrustedKeyOrReviewed {
			return nil
		}
		reviewerKind := "member"
		var memberID any
		unixUser := ""
		if prop.DecidedByMemberID != "" {
			memberID = prop.DecidedByMemberID
		} else {
			reviewerKind = "unix_user"
			unixUser = prop.DecidedByName
			if unixUser == "" {
				unixUser = "root"
			}
		}
		changedJSON, _ := json.Marshal(append([]string{}, prop.ChangedPaths...))
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO triage_agent_refused_commits(commit_id,reason_kind,paths_json,changed_paths_json,author,committed_at,message,diff,diff_truncated,found_at,reviewed_at,reviewed_by_member_id,reviewed_by_unix_user,reviewer_kind,alert_sent) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			pushedCommit, "not_signed_by_a_trusted_key", "[]", string(changedJSON),
			"MMHotline (approved by "+prop.DecidedByName+")", now.Unix(),
			prop.Title, prop.Diff, prop.DiffTruncated,
			now.Unix(), now.Unix(), memberID, unixUser, reviewerKind, "")
		return err
	})
}

func (a *App) applyApprovedProposal(ctx context.Context, prop AgentProposal) {
	a.proposals.applyMu.Lock()
	defer a.proposals.applyMu.Unlock()

	ctx = context.WithoutCancel(ctx)
	repoDir := filepath.Join(a.Store.Dir, systemsrepository.DirectoryName)

	fail := func(appliedCommit, output, errMsg string) {
		now := a.Now().UTC()
		if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE agent_proposals SET status=?, applied_commit_id=?, apply_output=?, apply_error=?, applied_at=? WHERE id=?`,
				proposalStatusFailed, appliedCommit, output, errMsg, now.Unix(), prop.ID)
			return err
		}); err != nil {
			fmt.Fprintf(os.Stderr, "mmhotline: could not save failed proposal %s: %s\n", prop.ID, err)
			return
		}
		if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
			msg := fmt.Sprintf("Proposal failed while applying: %s\n\nReason: %s", prop.Title, errMsg)
			if link := systemSummaryPageLink(a.WebURL, prop.URL()); link != "" {
				msg += "\n\nDetails: " + link
			}
			return RecordSystemAlert(ctx, tx, proposalsActor, "", "warn", "Proposal failed: "+truncateRunes(prop.Title, 180), msg, now)
		}); err != nil {
			fmt.Fprintf(os.Stderr, "mmhotline: could not queue proposal failure alert for %s: %s\n", prop.ID, err)
		}
	}

	if a.everyoneLockedOut() {
		fail("", "", everyoneLockedOutReason)
		return
	}

	var targetCommit string
	var appliedCommit string
	if prop.CommitID != "" {
		commitMsg := fmt.Sprintf("%s\n\nApproved in MMHotline by %s (proposal %s).", prop.Title, prop.DecidedByName, prop.ID)
		verifiedArtifacts := map[string]bool{}
		pushed, err := systemsrepository.ApplyProposalCommit(
			ctx, repoDir, prop.PrivateRef, prop.CommitID, commitMsg,
			"MMHotline", "mmhotline@localhost",
			a.trustedCommit(nil),
			a.mayPushAgentCommits,
			func(vctx context.Context, dir, originCommit, candidateCommit string, changes []systemsrepository.ProposalFileChange) error {
				if err := a.validateProposalEdge(vctx, dir, originCommit, candidateCommit, changes, verifiedArtifacts); err != nil {
					return err
				}
				if err := a.validateProposalTreeWithMMX(vctx, dir, candidateCommit); err != nil {
					return err
				}
				if prop.Playbook != "" && prop.PlaybookSHA256 != "" {
					hash, ok, err := systemsrepository.FileHashAtCommit(vctx, dir, candidateCommit, prop.Playbook)
					if err != nil || !ok {
						return fmt.Errorf("playbook %s is missing from the merged commit", prop.Playbook)
					}
					if hash != prop.PlaybookSHA256 {
						return fmt.Errorf("playbook %s changed on origin since this proposal was created; review and re-propose", prop.Playbook)
					}
				}
				return nil
			},
			func(pctx context.Context, pushedCommit string) error {
				return a.recordProposalCommitAdminApproval(pctx, repoDir, prop, pushedCommit)
			},
		)
		if err != nil {
			fail(pushed, "", err.Error())
			return
		}
		targetCommit = pushed
		appliedCommit = pushed
	} else {
		var err error
		targetCommit, err = systemsrepository.CurrentTrustedCommit(ctx, repoDir, a.trustedCommit(nil))
		if err != nil {
			fail("", "", err.Error())
			return
		}
		if prop.Playbook != "" && prop.PlaybookSHA256 != "" {
			hash, ok, err := systemsrepository.FileHashAtCommit(ctx, repoDir, targetCommit, prop.Playbook)
			if err != nil || !ok {
				fail("", "", fmt.Sprintf("playbook %s is missing at commit %s", prop.Playbook, targetCommit))
				return
			}
			if hash != prop.PlaybookSHA256 {
				fail("", "", fmt.Sprintf("playbook %s changed on origin since this proposal was created; nothing ran", prop.Playbook))
				return
			}
		}
	}

	var applyOutput string
	if prop.Playbook != "" {
		opts := PlaybookRunOptions{LimitNodes: prop.LimitNodes}
		if prop.AllowOutsideMaintenanceWindow {
			opts.ExtraVars = []string{proposalRebootOutsideWindowVar}
		}
		decision := a.RunPlaybookWithOptions(ctx, TriageAgentPlaybookRunRequest{
			Playbook:  prop.Playbook,
			Inventory: prop.Inventory,
		}, targetCommit, opts)
		applyOutput = decision.PlaybookRunOutput
		if decision.Outcome != triageagent.RanAndSucceeded {
			errText := decision.Message
			if errText == "" {
				errText = "playbook run failed"
			}
			fail(appliedCommit, applyOutput, errText)
			return
		}
	}

	now := a.Now().UTC()
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE agent_proposals SET status=?, applied_commit_id=?, apply_output=?, apply_error='', applied_at=? WHERE id=?`,
			proposalStatusApplied, appliedCommit, applyOutput, now.Unix(), prop.ID)
		return err
	}); err != nil {
		fmt.Fprintf(os.Stderr, "mmhotline: could not save applied proposal %s: %s\n", prop.ID, err)
		return
	}
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		var details []string
		details = append(details, fmt.Sprintf("Applied proposal: %s (approved by %s).", prop.Title, prop.DecidedByName))
		if appliedCommit != "" {
			details = append(details, "Commit pushed: "+appliedCommit[:min(len(appliedCommit), 12)])
		}
		if prop.Playbook != "" {
			details = append(details, fmt.Sprintf("Playbook succeeded: %s (%s)", prop.Playbook, prop.Inventory))
		}
		if link := systemSummaryPageLink(a.WebURL, prop.URL()); link != "" {
			details = append(details, "Details: "+link)
		}
		return RecordSystemAlert(ctx, tx, proposalsActor, "", "info", "Proposal applied: "+truncateRunes(prop.Title, 180), strings.Join(details, "\n"), now)
	}); err != nil {
		fmt.Fprintf(os.Stderr, "mmhotline: could not queue proposal applied alert for %s: %s\n", prop.ID, err)
	}
}

type actionableProposalItem struct {
	FindingID string
	Kind      string
	Summary   string
}

func (a *App) unproposedActionableItems(ctx context.Context, ext systemSummaryExternalData) ([]actionableProposalItem, error) {
	covered := map[string]bool{}
	var latestAppliedAutoUpdates map[string]*CodingAgentAutoUpdate
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT finding_id FROM agent_proposals WHERE finding_id != '' AND status IN ('open','approved','applying','dismissed','applied')`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var fid string
			if err := rows.Scan(&fid); err != nil {
				rows.Close()
				return err
			}
			covered[fid] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		latestAppliedAutoUpdates, err = latestAppliedCodingAgentAutoUpdates(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	var items []actionableProposalItem
	for _, finding := range ext.OpenSoftwareFindings {
		fid := canonicalSoftwareFindingID(finding)
		if covered[fid] {
			continue
		}
		if isFindingSupersededByAnyAutoUpdate(finding, latestAppliedAutoUpdates) {
			continue
		}
		items = append(items, actionableProposalItem{
			FindingID: fid,
			Kind:      "software_finding",
			Summary:   finding,
		})
	}
	if ext.HasFleetView && ext.FleetViewError == "" {
		for _, node := range ext.FleetView.Nodes {
			if node.State == "silent" || node.Report == nil {
				continue
			}
			for _, att := range node.Report.Summary.Attention {
				if att.Check != fleetRebootCheckName {
					continue
				}
				fid := canonicalFleetCheckID(node.Name, att.Check, att.Since)
				if covered[fid] {
					continue
				}
				label := att.WhatIsChecked
				if label == "" {
					label = att.Check
				}
				items = append(items, actionableProposalItem{
					FindingID: fid,
					Kind:      "reboot_needed",
					Summary:   fmt.Sprintf("%s needs a reboot (%s)", node.Name, label),
				})
			}
		}
	}
	return items, nil
}

// availableProposalInventories lists valid inventory names from inventories/*.yml
// in MMHotline's systems repository copy so proposal_prep names the real inventory.
func availableProposalInventories(repoDir string) []string {
	entries, err := os.ReadDir(filepath.Join(repoDir, "inventories"))
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yml") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".yml")
		if triageagent.CheckInventoryName(name) == nil {
			names = append(names, name)
		}
	}
	return names
}

func buildProposalPrepPrompt(items []actionableProposalItem, inventories []string) string {
	defaultInventory := "servers"
	inventoryNote := "Use the actual inventory name from inventories/<NAME>.yml in the systems repository"
	if len(inventories) == 1 {
		defaultInventory = inventories[0]
		inventoryNote = fmt.Sprintf("This repository's inventory is %q (inventories/%s.yml)", defaultInventory, defaultInventory)
	} else if len(inventories) > 1 {
		defaultInventory = inventories[0]
		inventoryNote = fmt.Sprintf("Available inventories in this repository: %s (choose the matching inventory from inventories/<NAME>.yml)", strings.Join(inventories, ", "))
	}
	var b strings.Builder
	b.WriteString("You are preparing verified 1-click proposals for the system owner before MMHotline sends its periodic system summary.\n\n")
	b.WriteString("Rules for this run:\n")
	b.WriteString("- In this run, ONLY mmhotline triage-agent propose-change is allowed. Do NOT run playbooks or send reports directly.\n")
	b.WriteString("- " + inventoryNote + ".\n")
	b.WriteString("- Only prepare proposals for items that fit the 1-click allowlist:\n")
	b.WriteString(fmt.Sprintf("  1. Updating an existing pinned version, download_url, and verified sha256 under vars.stack_software in mmx_project_settings.yml (plus removing the covered bullet from triage_agent_notes/open_software_findings.md in the same branch), paired with --playbook playbooks/every_server.yml --inventory %s (optionally --limit <nodes> when only specific servers run that software).\n", defaultInventory))
	b.WriteString("  2. Removing an unused entry from software_outside_the_distribution.yml (and clearing its bullet in triage_agent_notes/open_software_findings.md).\n")
	b.WriteString(fmt.Sprintf("  3. Proposing --playbook playbooks/reboot_servers_after_updates.yml --inventory %s (no --limit) for servers that reboot_servers_after_updates.yml handles (not util01/database/key servers). Pass --allow-outside-maintenance-window only when rebooting a single-server pool immediately is appropriate and explicitly note the brief downtime in the summary.\n", defaultInventory))
	b.WriteString("- For every edit proposal, create a fresh Git branch from the base commit (for example: git checkout -b proposal/codex-0-172-0), commit cleanly, test/verify the download URL and SHA-256 checksum, then call mmhotline triage-agent propose-change with --branch, --finding-id (using the EXACT finding ID listed below), --proposal-key, --title, --summary-file, and --recommendation approve|optional|dismiss.\n")
	b.WriteString("- Return to the base commit between separate proposals so each proposal branch is independent and small.\n")
	b.WriteString("- Write each proposal summary in 2 to 4 plain-English sentences: what changes, why it matters (or that it is a routine update), and your clear recommendation. Skip PR numbers, token counts, and dense jargon.\n")
	b.WriteString("- If an item is NOT safely coverable by the allowlist (such as a server reboot for util01 or a complex manual migration), skip it cleanly and let the summary mention it in one short sentence.\n\n")
	b.WriteString("Unproposed items to evaluate:\n")
	for _, item := range items {
		b.WriteString(fmt.Sprintf("- [%s] (%s): %s\n", item.FindingID, item.Kind, item.Summary))
	}
	return b.String()
}

// PrepareProposalsForSummary runs a bounded proposal_prep triage-agent run when
// unproposed actionable items exist, creating verified 1-click proposals before
// the periodic summary is written. It is never called by PreviewSystemSummary.
func (a *App) PrepareProposalsForSummary(ctx context.Context, startedBy string) (createdCount int, runID string, err error) {
	if ctx.Err() != nil {
		return 0, "", ctx.Err()
	}
	a.triageAgent.mu.Lock()
	sandboxReady := a.triageAgent.runSocketPath != "" && a.triageAgent.proxySocketPath != ""
	a.triageAgent.mu.Unlock()
	if !sandboxReady {
		return 0, "", nil
	}
	if _, err := a.savedAgentRequest(ctx, triageAgentRole, "", ""); errors.Is(err, ErrInvalid) {
		return 0, "", nil
	} else if err != nil {
		return 0, "", err
	}
	ext := a.gatherSystemSummaryExternalData(ctx)
	items, err := a.unproposedActionableItems(ctx, ext)
	if err != nil || len(items) == 0 {
		return 0, "", err
	}
	var limitHolds bool
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		var e error
		limitHolds, e = runLimitHolds(ctx, tx)
		return e
	}); err != nil {
		return 0, "", err
	}
	if limitHolds {
		return 0, "", errRunLimitReached
	}
	inventories := availableProposalInventories(filepath.Join(a.Store.Dir, systemsrepository.DirectoryName))
	request, err := a.savedAgentRequest(ctx, triageAgentRole, "start", buildProposalPrepPrompt(items, inventories))
	if err != nil {
		return 0, "", err
	}
	run, err := a.startTriageAgentRun(ctx, "proposal_prep", startedBy, request, nil, func(*sql.Tx, string) error { return nil })
	if err != nil {
		return 0, "", err
	}
	stop := context.AfterFunc(ctx, func() {
		a.finishTriageAgentRun(run, triageagent.Event{Event: "failed", Reason: "Proposal preparation ended before the triage agent finished."})
	})
	<-run.done
	stop()

	err = a.Store.WithTransaction(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT count(*) FROM agent_proposals WHERE run_id=?`, run.id).Scan(&createdCount)
	})
	return createdCount, run.id, err
}

// parseOpenSoftwareFindingsText parses bullets under "Findings a person must
// act on" from raw markdown text (used both by readOpenSoftwareFindings and by
// commit-tree finding ID validation).
func parseOpenSoftwareFindingsText(raw string) []string {
	lines := strings.Split(raw, "\n")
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
		item = cleanMarkdownInline(item)
		if item == "" || strings.EqualFold(item, "No open findings.") || strings.EqualFold(item, "None.") {
			continue
		}
		findings = append(findings, truncateRunes(item, 2000))
		if len(findings) >= 10 {
			break
		}
	}
	return findings
}
