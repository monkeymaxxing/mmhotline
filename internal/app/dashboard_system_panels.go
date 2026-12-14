package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"mmhotline/internal/systemsrepository"
)

// The dashboard's parts below the incidents: the servers, what changed in
// the systems repository, and the checklist's items that need a person
// (docs/changing-mmhotline/design/interface.md#dashboard). None has a setting of its own; a
// missing source makes its part say so in one line.

// checklistFileName is the checklist at the root of the systems repository,
// in the Monkeymaxxing Stack's format.
const checklistFileName = "monkeymaxxing_stack_checklist.yml"

// latestCommitCount: ten commits fit one screen; the Git host keeps the rest.
const latestCommitCount = 10

// systemPanelsReadEvery is how long one read of the three sources serves
// every viewer. It equals the page's refresh, so any number of open
// dashboards start the fleet view command, which runs as root, and Git at
// most once in 10 seconds, and nothing runs while nobody looks.
const systemPanelsReadEvery = 10 * time.Second

// systemPanels is one read of the three sources. Each part holds its rows,
// or why it has none.
type systemPanels struct {
	ServersNeedingAttention, HealthyServers []fleetServer
	ServersUnavailable                      unavailablePart
	// ServersSetAside is the line about the findings the fleet hub sets
	// aside, or "" (fleetView.setAsideLine).
	ServersSetAside    string
	Changes            []changeView
	ChangesUnavailable unavailablePart
	// ChecklistHasItems is true when the checklist parsed at least one item
	// (distinguishing an empty or misspelled YAML mapping from a complete
	// checklist). ChecklistOpenItems are the setup items needing a person
	// (open, due again, or malformed), of ChecklistSetupTotal applicable
	// setup items. ChecklistCustomChoices holds valid deviated items from
	// both setup and later_when_it_happens. ChecklistLater holds valid
	// applicable non-deviated later_when_it_happens items.
	ChecklistHasItems      bool
	ChecklistOpenItems     []checklistItemView
	ChecklistSetupTotal    int
	ChecklistCustomChoices []checklistItemView
	ChecklistLater         []checklistItemView
	ChecklistUnavailable   unavailablePart
}

// unavailablePart says why a part has nothing to show: Reason in one plain
// line, and Detail, the technical cause, such as an error or the directory
// MMHotline looked in, which the page folds away. Both are "" while the
// part shows its rows.
type unavailablePart struct{ Reason, Detail string }

type changeView struct {
	ShortID, Subject string
	CommittedAt      time.Time
}

// checklistItemView is one item that needs a person as the dashboard shows it.
type checklistItemView struct {
	Title, Status, Detail, ProtectsAgainst string
	// A done item whose verification is due again was last verified at
	// LastVerifiedAt, and is due again since DueAgainSince, every
	// VerifyAgainEvery. Another done item has only LastVerifiedAt, when
	// verified_at reads. Zero times for every other item.
	LastVerifiedAt, DueAgainSince time.Time
	VerifyAgainEvery              string
	// Question is the prompt that "Copy a question for your coding agent"
	// copies.
	Question string
}

// ServersSeverity returns the worst severity among ServersNeedingAttention
// ("sos", "warn", or "info"), or "" when all servers are healthy.
func (p systemPanels) ServersSeverity() string {
	worst := ""
	for _, server := range p.ServersNeedingAttention {
		severity := normalizeAttentionSeverity(server.Severity)
		if attentionSeverityRank(severity) > attentionSeverityRank(worst) {
			worst = severity
		}
	}
	return worst
}

// ServersSummary counts the servers and those that need attention, for the
// part's heading: "Healthy", "All 5 healthy", "2 of 4 have warnings",
// "2 urgent · 1 warning".
func (p systemPanels) ServersSummary() string {
	all := len(p.ServersNeedingAttention) + len(p.HealthyServers)
	if len(p.ServersNeedingAttention) == 0 {
		if all == 1 {
			return "Healthy"
		}
		return "All " + strconv.Itoa(all) + " healthy"
	}
	var sos, warn, info int
	for _, server := range p.ServersNeedingAttention {
		switch normalizeAttentionSeverity(server.Severity) {
		case "sos":
			sos++
		case "warn":
			warn++
		case "info":
			info++
		}
	}
	switch {
	case sos > 0 && warn == 0 && info == 0:
		return strconv.Itoa(sos) + " of " + strconv.Itoa(all) + " SOS"
	case warn > 0 && sos == 0 && info == 0:
		if warn == 1 {
			return "1 of " + strconv.Itoa(all) + " has a warning"
		}
		return strconv.Itoa(warn) + " of " + strconv.Itoa(all) + " have warnings"
	case info > 0 && sos == 0 && warn == 0:
		if info == 1 {
			return "1 of " + strconv.Itoa(all) + " has an info alert"
		}
		return strconv.Itoa(info) + " of " + strconv.Itoa(all) + " have info alerts"
	default:
		var parts []string
		if sos > 0 {
			parts = append(parts, strconv.Itoa(sos)+" SOS")
		}
		if warn > 0 {
			parts = append(parts, countedNoun(warn, "warning", "warnings"))
		}
		if info > 0 {
			parts = append(parts, countedNoun(info, "info", "info"))
		}
		return strings.Join(parts, " · ")
	}
}

// ServerAlertsURL links to the alert history filtered for a server's name.
func ServerAlertsURL(name string) string {
	return "/alerts?q=" + url.QueryEscape(name)
}

// ChecklistDone counts the applicable setup items that are settled
// (done or deviated).
func (p systemPanels) ChecklistDone() int { return p.ChecklistSetupTotal - len(p.ChecklistOpenItems) }

// ChecklistComplete reports whether the checklist was read, contains at least
// one item, and has no open, due-again, or malformed setup items.
func (p systemPanels) ChecklistComplete() bool {
	return p.ChecklistUnavailable.Reason == "" && p.ChecklistHasItems && len(p.ChecklistOpenItems) == 0
}

// ChecklistNext is the first open setup item to do next, or nil when none
// needs a person.
func (p systemPanels) ChecklistNext() *checklistItemView {
	if len(p.ChecklistOpenItems) == 0 {
		return nil
	}
	return &p.ChecklistOpenItems[0]
}

// ChecklistOthers are the remaining open setup items, which the page folds.
func (p systemPanels) ChecklistOthers() []checklistItemView {
	if len(p.ChecklistOpenItems) <= 1 {
		return nil
	}
	return p.ChecklistOpenItems[1:]
}

// ChecklistLaterDueAgain counts the items for later whose verification is
// due again.
func (p systemPanels) ChecklistLaterDueAgain() int {
	due := 0
	for _, item := range p.ChecklistLater {
		if item.Status == "Open again" {
			due++
		}
	}
	return due
}

// systemPanelsCache holds the latest read; its lock also makes concurrent
// viewers wait for one read rather than start one each.
type systemPanelsCache struct {
	mu     sync.Mutex
	readAt time.Time
	panels systemPanels
}

// readSystemPanels returns the latest read of the three sources, reading
// them again when it is older than systemPanelsReadEvery.
func (a *App) readSystemPanels(ctx context.Context) systemPanels {
	cache := &a.systemPanelsCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := a.Now()
	if age := now.Sub(cache.readAt); !cache.readAt.IsZero() && age >= 0 && age < systemPanelsReadEvery {
		return cache.panels
	}
	// Every viewer shares this read, so one viewer leaving must not cut it short.
	ctx = context.WithoutCancel(ctx)
	var panels systemPanels
	panels.ServersNeedingAttention, panels.HealthyServers, panels.ServersSetAside, panels.ServersUnavailable = a.readServers(ctx)
	a.readSystemsRepositoryPanels(ctx, now, &panels)
	cache.readAt, cache.panels = now, panels
	return panels
}

func (a *App) readServers(ctx context.Context) (needAttention, healthy []fleetServer, setAside string, unavailable unavailablePart) {
	if len(a.fleetViewCommand()) == 0 {
		return nil, nil, "", unavailablePart{Reason: "The settings file has no fleet_view_command, so MMHotline shows no servers."}
	}
	if a.FleetViewSocket == "" {
		return nil, nil, "", unavailablePart{Reason: "MMHotline cannot show the servers: mmhotline serve was started without --fleet-view-socket."}
	}
	view, err := readFleetView(ctx, a.FleetViewSocket)
	if err != nil {
		return nil, nil, "", unavailablePart{Reason: "MMHotline cannot show the servers.", Detail: err.Error() + "."}
	}
	if len(view.Nodes) == 0 {
		return nil, nil, "", unavailablePart{Reason: "The fleet view lists no servers yet."}
	}
	needAttention, healthy = fleetServers(view)
	return needAttention, healthy, view.setAsideLine(), unavailablePart{}
}

// readSystemsRepositoryPanels reads what changed and the checklist from the
// same commit, the newest of the branch MMHotline's copy has checked out,
// into panels.
func (a *App) readSystemsRepositoryPanels(ctx context.Context, now time.Time, panels *systemPanels) {
	directory := filepath.Join(a.Store.Dir, systemsrepository.DirectoryName)
	if _, err := os.Stat(filepath.Join(directory, ".git")); errors.Is(err, os.ErrNotExist) {
		where := "MMHotline looks for the systems repository copy at " + directory + "."
		panels.ChangesUnavailable = unavailablePart{"MMHotline has no copy of the systems repository.", where}
		panels.ChecklistUnavailable = unavailablePart{"MMHotline has no copy of the systems repository, so there is no checklist.", where}
		return
	}
	commits, err := systemsrepository.LatestCommits(ctx, directory, latestCommitCount)
	if err != nil {
		unreadable := unavailablePart{"MMHotline cannot read its copy of the systems repository.", err.Error() + "."}
		panels.ChangesUnavailable, panels.ChecklistUnavailable = unreadable, unreadable
		return
	}
	for _, commit := range commits {
		panels.Changes = append(panels.Changes, changeView{ShortID: commit.ID[:12], CommittedAt: commit.CommittedAt, Subject: commit.Subject})
	}
	cannotRead := "MMHotline cannot read " + checklistFileName + "."
	text, found, err := systemsrepository.FileAtCommitIfPresent(ctx, directory, commits[0].ID, checklistFileName) //nolint:nilaway // LatestCommits returns at least one commit, HEAD, or an error.
	switch {
	case err != nil:
		panels.ChecklistUnavailable = unavailablePart{cannotRead, err.Error() + "."}
		return
	case !found:
		panels.ChecklistUnavailable = unavailablePart{Reason: "The systems repository has no " + checklistFileName + " at its root."}
		return
	}
	all, err := checklistItems([]byte(text))
	if err != nil {
		panels.ChecklistUnavailable = unavailablePart{cannotRead, err.Error() + "."}
		return
	}
	if len(all) == 0 {
		return
	}
	panels.ChecklistHasItems = true
	for _, item := range all {
		view, bucket := classifyChecklistItem(item, now)
		switch bucket {
		case checklistBucketOpen:
			panels.ChecklistOpenItems = append(panels.ChecklistOpenItems, view)
			panels.ChecklistSetupTotal++
		case checklistBucketDone:
			panels.ChecklistSetupTotal++
		case checklistBucketCustom:
			panels.ChecklistCustomChoices = append(panels.ChecklistCustomChoices, view)
			if item.Part != checklistPartLater {
				panels.ChecklistSetupTotal++
			}
		case checklistBucketLater:
			panels.ChecklistLater = append(panels.ChecklistLater, view)
		case checklistBucketNotApplicable:
			// Settled and omitted from the dashboard.
		}
	}
}

// The checklist's two parts. An item without part is a setup item, as every
// item was before the checklist had parts, and so is each app's item.
const (
	checklistPartSetup = "setup"
	checklistPartLater = "later_when_it_happens"
)

// checklistItem is one item of the checklist, with the fields the dashboard
// reads; it ignores the others.
type checklistItem struct {
	ID               string `yaml:"id"`
	Title            string `yaml:"title"`
	Part             string `yaml:"part"`
	State            string `yaml:"state"`
	ProtectsAgainst  string `yaml:"protects_against"`
	WaitsFor         string `yaml:"waits_for"`
	Deviation        string `yaml:"deviation"`
	VerifiedAt       string `yaml:"verified_at"`
	VerifyAgainEvery string `yaml:"verify_again_every"`
}

// checklistItems returns the checklist's items in the file's order, which is
// the order the system is built in: the top-level items list and each app's
// items, wherever each stands in the file. Every other section, such as
// what_this_system_does_not_survive, holds no items.
func checklistItems(text []byte) ([]checklistItem, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(text, &document); err != nil {
		return nil, err
	}
	if len(document.Content) == 0 || document.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("monkeymaxxing_stack_checklist.yml must contain a YAML mapping with items and apps")
	}
	root := document.Content[0]
	var items []checklistItem
	for index := 0; index+1 < len(root.Content); index += 2 {
		value := root.Content[index+1]
		switch root.Content[index].Value {
		case "items":
			var list []checklistItem
			if err := value.Decode(&list); err != nil {
				return nil, fmt.Errorf("items: %w", err)
			}
			items = append(items, list...)
		case "apps":
			if value.Kind != yaml.MappingNode {
				return nil, errors.New("apps is not a mapping from each app's name to its items")
			}
			for app := 0; app+1 < len(value.Content); app += 2 {
				var appItems struct {
					Items []checklistItem `yaml:"items"`
				}
				if err := value.Content[app+1].Decode(&appItems); err != nil {
					return nil, fmt.Errorf("apps, %s: %w", value.Content[app].Value, err)
				}
				items = append(items, appItems.Items...)
			}
		}
	}
	return items, nil
}

type checklistBucket int

const (
	checklistBucketOpen checklistBucket = iota
	checklistBucketDone
	checklistBucketCustom
	checklistBucketLater
	checklistBucketNotApplicable
)

// classifyChecklistItem validates an item's part, state, and supplied times
// before routing it to its dashboard section. Any malformed item surfaces in
// checklistBucketOpen so a typing mistake never hides silently in a fold.
func classifyChecklistItem(item checklistItem, now time.Time) (checklistItemView, checklistBucket) {
	view := checklistItemView{Title: item.Title, ProtectsAgainst: item.ProtectsAgainst, Status: "Open"}
	if view.Title == "" {
		view.Title = item.ID
	}
	itemRef := "'" + view.Title + "'"
	if item.ID != "" {
		itemRef += " (" + item.ID + " in " + checklistFileName + ")"
	}
	view.Question = "Explain checklist item " + itemRef + " of my system and what it protects against."
	if item.Part != "" && item.Part != checklistPartSetup && item.Part != checklistPartLater {
		view.Detail = fmt.Sprintf("The checklist item has part %q. A checklist item's part must be %s or %s.", item.Part, checklistPartSetup, checklistPartLater)
		return view, checklistBucketOpen
	}
	switch item.State {
	case "open", "done", "deviated", "not_applicable":
	default:
		view.Detail = fmt.Sprintf("The checklist item has state %q. A checklist item must be open, done, deviated, or not_applicable.", item.State)
		return view, checklistBucketOpen
	}
	var parsedVerifiedAt time.Time
	if item.VerifiedAt != "" {
		var err error
		parsedVerifiedAt, err = time.Parse(time.RFC3339, item.VerifiedAt)
		if err != nil {
			if item.State == "done" && item.VerifyAgainEvery != "" {
				view.Status = "Open again"
			}
			view.Detail = fmt.Sprintf("The checklist item has verified_at %q, which is not a time such as 2026-11-03T04:12:00Z. MMHotline cannot determine the last verification time.", item.VerifiedAt)
			return view, checklistBucketOpen
		}
	}
	if item.VerifyAgainEvery != "" {
		if _, ok := addVerificationInterval(time.Unix(0, 0).UTC(), item.VerifyAgainEvery); !ok {
			if item.State == "done" {
				view.Status = "Open again"
			}
			view.Detail = fmt.Sprintf("The checklist item has verify_again_every %q, which is not an interval such as 7d or 6 months. MMHotline cannot determine the next verification time.", item.VerifyAgainEvery)
			return view, checklistBucketOpen
		}
	}
	switch item.State {
	case "done":
		if item.VerifyAgainEvery != "" {
			verifiedAt, due, problem := verificationDue(item)
			if problem != "" {
				view.Status = "Open again"
				view.Detail = problem
				return view, checklistBucketOpen
			}
			if !now.Before(due) {
				view.Status = "Open again"
				view.LastVerifiedAt, view.DueAgainSince, view.VerifyAgainEvery = verifiedAt, due, item.VerifyAgainEvery
				if item.Part == checklistPartLater {
					return view, checklistBucketLater
				}
				return view, checklistBucketOpen
			}
			view.Status = "Done"
			view.LastVerifiedAt = verifiedAt
			if item.Part == checklistPartLater {
				return view, checklistBucketLater
			}
			return view, checklistBucketDone
		}
		view.Status = "Done"
		view.LastVerifiedAt = parsedVerifiedAt
		if item.Part == checklistPartLater {
			return view, checklistBucketLater
		}
		return view, checklistBucketDone
	case "deviated":
		view.Status = ""
		view.Detail = item.Deviation
		view.ProtectsAgainst = ""
		view.Question = "Explain our custom choice for checklist item " + itemRef + " and whether we should keep or change it."
		return view, checklistBucketCustom
	case "not_applicable":
		return checklistItemView{}, checklistBucketNotApplicable
	default: // "open"
		if item.WaitsFor != "" {
			view.Detail = "Waits for: " + item.WaitsFor
		}
		if item.Part == checklistPartLater {
			view.Status = "When it happens"
			return view, checklistBucketLater
		}
		return view, checklistBucketOpen
	}
}

// verificationDue reads when a done item was last verified and when it is
// due again, or says why MMHotline cannot tell.
func verificationDue(item checklistItem) (verifiedAt, due time.Time, problem string) {
	verifiedAt, err := time.Parse(time.RFC3339, item.VerifiedAt)
	if err != nil {
		return verifiedAt, due, fmt.Sprintf("The checklist item has verified_at %q, which is not a time such as 2026-11-03T04:12:00Z. MMHotline cannot determine the last verification time.", item.VerifiedAt)
	}
	due, ok := addVerificationInterval(verifiedAt, item.VerifyAgainEvery)
	if !ok {
		return verifiedAt, due, fmt.Sprintf("The checklist item has verify_again_every %q, which is not an interval such as 7d or 6 months. MMHotline cannot determine the next verification time.", item.VerifyAgainEvery)
	}
	return verifiedAt, due, ""
}

// verificationIntervalPattern reads verify_again_every, such as 7d, 2 weeks,
// 6 months, or 1 year. A bare m is refused: it could mean minutes or months.
var verificationIntervalPattern = regexp.MustCompile(`^([1-9][0-9]{0,3}) ?(h|hours?|d|days?|w|weeks?|months?|years?)$`)

func addVerificationInterval(t time.Time, interval string) (time.Time, bool) {
	match := verificationIntervalPattern.FindStringSubmatch(strings.TrimSpace(interval))
	if match == nil {
		return time.Time{}, false
	}
	count, _ := strconv.Atoi(match[1])
	switch match[2][0] {
	case 'h':
		return t.Add(time.Duration(count) * time.Hour), true
	case 'd':
		return t.AddDate(0, 0, count), true
	case 'w':
		return t.AddDate(0, 0, 7*count), true
	case 'm':
		return t.AddDate(0, count, 0), true
	default: // 'y'
		return t.AddDate(count, 0, 0), true
	}
}

// serverCheckGroup groups attention entries that share a check key under one
// plain heading.
type serverCheckGroup struct {
	RawCheck string
	Title    string
	Findings []serverFindingView
}

// serverFindingView is one formatted finding or check status inside a
// serverCheckGroup.
type serverFindingView struct {
	Finding   string
	State     string
	Severity  string
	Since     time.Time
	Message   string
	Reference string
}

// plainCheckName turns a check key such as "disk/root_disk_usage" or
// "installed_packages/known_exploited_flaws" into a plain heading.
func plainCheckName(raw string) string {
	name := strings.TrimSpace(raw)
	if i := strings.LastIndex(name, "/"); i >= 0 && i+1 < len(name) {
		name = name[i+1:]
	}
	return capitalize(strings.ReplaceAll(name, "_", " "))
}

// groupServerChecks groups matching check keys in first-seen order and cleans
// each finding's message for display on a server card.
func groupServerChecks(checks []fleetViewAttention) []serverCheckGroup {
	var groups []serverCheckGroup
	indexByCheck := make(map[string]int, len(checks))
	for _, check := range checks {
		message, reference := splitTrailingURLReference(check.Message)
		message = trimFindingPrefix(check.Finding, message)
		finding := serverFindingView{
			Finding:   strings.TrimSpace(check.Finding),
			State:     strings.TrimSpace(check.State),
			Severity:  normalizeAttentionSeverity(check.AlertSeverity),
			Since:     check.Since,
			Message:   message,
			Reference: reference,
		}
		rawCheck := strings.TrimSpace(check.Check)
		if rawCheck != "" {
			if idx, ok := indexByCheck[rawCheck]; ok {
				groups[idx].Findings = append(groups[idx].Findings, finding)
				continue
			}
			indexByCheck[rawCheck] = len(groups)
		}
		title := capitalize(strings.TrimSpace(check.WhatIsChecked))
		if title == "" {
			title = plainCheckName(rawCheck)
		}
		groups = append(groups, serverCheckGroup{
			RawCheck: rawCheck,
			Title:    title,
			Findings: []serverFindingView{finding},
		})
	}
	return groups
}

// hasTechnicalDetails reports whether a card has raw check keys or split
// reference details worth showing in its Technical details fold.
func hasTechnicalDetails(groups []serverCheckGroup) bool {
	for _, group := range groups {
		if group.RawCheck != "" {
			return true
		}
		for _, finding := range group.Findings {
			if finding.Reference != "" {
				return true
			}
		}
	}
	return false
}

// splitTrailingURLReference splits a trailing parenthetical containing an
// http(s) URL, such as " (CISA: ...; https://...)", out of a check message so
// the main card stays scannable while keeping the reference in Technical details.
func splitTrailingURLReference(message string) (body, reference string) {
	trimmed := strings.TrimSpace(message)
	end := len(trimmed)
	if strings.HasSuffix(trimmed, ").") {
		end--
	}
	if end == 0 || trimmed[end-1] != ')' {
		return trimmed, ""
	}
	depth, open := 0, -1
	for i := end - 1; i >= 0; i-- {
		switch trimmed[i] {
		case ')':
			depth++
		case '(':
			depth--
			if depth == 0 {
				open = i
			}
		}
		if open >= 0 {
			break
		}
	}
	if open < 0 {
		return trimmed, ""
	}
	inside := strings.TrimSpace(trimmed[open+1 : end-1])
	if !strings.Contains(inside, "https://") && !strings.Contains(inside, "http://") {
		return trimmed, ""
	}
	body = strings.TrimSpace(trimmed[:open])
	if body == "" {
		return trimmed, ""
	}
	return body, inside
}

// trimFindingPrefix removes a repeated finding identifier from the start of a
// check message so the finding name is not printed twice.
func trimFindingPrefix(finding, message string) string {
	finding = strings.TrimSpace(finding)
	message = strings.TrimSpace(message)
	if finding == "" || message == "" {
		return message
	}
	const systemdPrefix = "systemd unit "
	if len(message) >= len(systemdPrefix) && strings.EqualFold(message[:len(systemdPrefix)], systemdPrefix) {
		if rest, ok := stripLeadingToken(message[len(systemdPrefix):], finding); ok {
			return rest
		}
	}
	if rest, ok := stripLeadingToken(message, finding); ok {
		return rest
	}
	if first, _, hasSpace := strings.Cut(finding, " "); hasSpace && first != "" {
		if rest, ok := stripLeadingToken(message, first); ok {
			return rest
		}
	}
	return message
}

func stripLeadingToken(message, token string) (string, bool) {
	if !strings.HasPrefix(message, token) {
		return message, false
	}
	rest := message[len(token):]
	switch {
	case rest == "":
		return "", true
	case rest[0] == ' ':
		return strings.TrimSpace(rest), true
	case rest[0] == ':':
		return strings.TrimSpace(rest[1:]), true
	default:
		return message, false
	}
}

func findingStatusWhen(finding serverFindingView, clock func(time.Time) string) string {
	switch {
	case finding.State != "" && !finding.Since.IsZero():
		return finding.State + " since " + clock(finding.Since)
	case !finding.Since.IsZero():
		return "since " + clock(finding.Since)
	default:
		return finding.State
	}
}

func serverTagClass(severity string) string {
	switch normalizeAttentionSeverity(severity) {
	case "sos":
		return "tag sos"
	case "warn":
		return "tag warn"
	default:
		return "tag"
	}
}

func serverCardClass(severity string) string {
	switch normalizeAttentionSeverity(severity) {
	case "sos":
		return "server sos"
	case "warn":
		return "server warn"
	default:
		return "server info"
	}
}

func serverSeverityLabel(severity string) string {
	switch normalizeAttentionSeverity(severity) {
	case "sos":
		return "SOS"
	case "warn":
		return "Warning"
	default:
		return "Info"
	}
}

// copyQuestionScript copies an item's question. It listens on the document,
// because the refresh replaces the sections and their buttons. Without the
// clipboard, such as on a page opened over plain HTTP from another address,
// it shows the question to copy by hand.
const copyQuestionScript = `"use strict";document.addEventListener("click",async event=>{const button=event.target.closest("[data-copy-question]");if(!button)return;const status=button.nextElementSibling;try{await navigator.clipboard.writeText(button.dataset.copyQuestion);status.textContent="Question copied. Paste the question into your coding agent.";}catch(_){status.textContent="Your browser did not allow copying. The question: "+button.dataset.copyQuestion;}});`
