package app

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// FuzzFleetView reads fuzzed output of the fleet view command, which runs as
// root and prints the monitoring tool's fleet view. A refusal gives no view.
// From a view, the dashboard lists each server once: those whose exit code
// is not 0 as needing attention (sorted by worst severity, then name), the
// others as healthy (sorted by name), so no failing server is left out of the
// picture (docs/changing-mmhotline/design/interface.md#the-monitoring-tools-fleet-view).
func FuzzFleetView(f *testing.F) {
	for _, seed := range []string{
		fleetViewFixture,
		`{"nodes": [{"name": "app001", "state": "reporting", "exit_code": 0, "this_node_is_in_node_groups": ["app_servers"]}]}`,
		`{"nodes": []}`,
		`{"nodes": null}`,
		`{"nodes": [{"name": "db02", "state": "silent", "exit_code": 2, "last_report_received_at": "0001-01-01T00:00:00Z", "report": null}]}`,
		" \n",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, output []byte) {
		view, err := decodeFleetView(output)
		if err != nil {
			if view.Nodes != nil {
				t.Fatalf("a refusal gave the view %+v", view)
			}
			return
		}
		needAttention, healthy := fleetServers(view)
		failing := 0
		for _, node := range view.Nodes {
			if node.ExitCode != 0 {
				failing++
			}
		}
		if len(needAttention) != failing || len(healthy) != len(view.Nodes)-failing {
			t.Fatalf("%d servers need attention and %d are healthy, of %d with %d failing", len(needAttention), len(healthy), len(view.Nodes), failing)
		}
		byName := func(a, b fleetServer) int { return strings.Compare(a.Name, b.Name) }
		bySeverityThenName := func(a, b fleetServer) int {
			if order := cmp.Compare(attentionSeverityRank(b.Severity), attentionSeverityRank(a.Severity)); order != 0 {
				return order
			}
			return strings.Compare(a.Name, b.Name)
		}
		if !slices.IsSortedFunc(needAttention, bySeverityThenName) || !slices.IsSortedFunc(healthy, byName) {
			t.Fatalf("servers out of order: %+v, %+v", needAttention, healthy)
		}
		for _, server := range needAttention {
			if server.ExitCode == 0 {
				t.Fatalf("the healthy server %q is listed as needing attention", server.Name)
			}
			if server.Severity != "sos" && server.Severity != "warn" && server.Severity != "info" {
				t.Fatalf("server %q has invalid severity %q", server.Name, server.Severity)
			}
		}
		for _, server := range healthy {
			if server.ExitCode != 0 {
				t.Fatalf("the failing server %q is listed as healthy", server.Name)
			}
			if server.Severity != "" {
				t.Fatalf("healthy server %q has severity %q", server.Name, server.Severity)
			}
		}
	})
}

// checklistInterval is the documented form of verify_again_every.
var checklistInterval = regexp.MustCompile(`^[0-9]+ ?(h|d|w|hours?|days?|weeks?|months?|years?)$`)

// FuzzChecklistYAML reads a fuzzed monkeymaxxing_stack_checklist.yml. A file
// MMHotline cannot read gives no items. Each item is judged on its own. A
// typing mistake never hides an item: any invalid part, unknown state, or
// unreadable supplied time lands in checklistBucketOpen
// (docs/changing-mmhotline/design/interface.md#checklist). Every shown item
// has a question that names it.
func FuzzChecklistYAML(f *testing.F) {
	f.Add([]byte(checklistFixture))
	f.Add([]byte("items:\n  - id: a\n    state: done\n    verified_at: 2026-10-19T04:12:00Z\n    verify_again_every: 7 m\n"))
	f.Add([]byte("items:\n  - id: b\n    state: not_applicable\n    reason: none\n"))
	f.Add([]byte("items:\n  - id: b_bad\n    state: not_applicable\n    verified_at: yesterday\n"))
	f.Add([]byte("items:\n  - id: c\n    part: later_when_it_happens\n    state: Done\n"))
	f.Add([]byte("items:\n  - id: d\n    state: done\n    verified_at: yesterday\n"))
	f.Add([]byte("items:\n  - id: e\n    state: deviated\n    verify_again_every: 7m\n"))
	f.Add([]byte("apps: [shop]\n"))
	f.Add([]byte("- not a mapping\n"))
	f.Add([]byte("items: &a [*a]\n"))
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, text []byte) {
		items, err := checklistItems(text)
		if err != nil {
			if items != nil {
				t.Fatalf("a refusal gave the items %+v", items)
			}
			return
		}
		for _, item := range items {
			view, bucket := classifyChecklistItem(item, now)
			validPart := item.Part == "" || item.Part == checklistPartSetup || item.Part == checklistPartLater
			if bucket != checklistBucketOpen {
				if item.VerifiedAt != "" {
					if _, err := time.Parse(time.RFC3339, item.VerifiedAt); err != nil {
						t.Fatalf("the item %+v left open though verified_at does not read", item)
					}
				}
				if item.VerifyAgainEvery != "" {
					if !checklistInterval.MatchString(strings.TrimSpace(item.VerifyAgainEvery)) {
						t.Fatalf("the item %+v left open though verify_again_every does not read", item)
					}
				}
			}
			switch bucket {
			case checklistBucketOpen:
				if !strings.Contains(view.Question, "'"+view.Title+"'") || (item.Title != "" || item.ID != "") && view.Title == "" {
					t.Fatalf("the open item %+v is shown as %+v", item, view)
				}
			case checklistBucketCustom:
				if !validPart || item.State != "deviated" {
					t.Fatalf("the item %+v landed in custom choices", item)
				}
				if !strings.Contains(view.Question, "'"+view.Title+"'") || (item.Title != "" || item.ID != "") && view.Title == "" {
					t.Fatalf("the custom choice %+v is shown as %+v", item, view)
				}
			case checklistBucketLater:
				if item.Part != checklistPartLater || (item.State != "open" && item.State != "done") {
					t.Fatalf("the item %+v landed in later", item)
				}
				if item.State == "done" && item.VerifyAgainEvery != "" {
					if _, err := time.Parse(time.RFC3339, item.VerifiedAt); err != nil {
						t.Fatalf("the recurring done later item %+v has no valid verified_at", item)
					}
				}
				if !strings.Contains(view.Question, "'"+view.Title+"'") || (item.Title != "" || item.ID != "") && view.Title == "" {
					t.Fatalf("the later item %+v is shown as %+v", item, view)
				}
			case checklistBucketDone:
				if !validPart || item.Part == checklistPartLater || item.State != "done" {
					t.Fatalf("the item %+v was hidden as done", item)
				}
				if item.VerifyAgainEvery != "" {
					if _, err := time.Parse(time.RFC3339, item.VerifiedAt); err != nil {
						t.Fatalf("the recurring done item %+v is hidden without valid verified_at", item)
					}
				}
			case checklistBucketNotApplicable:
				if !validPart || item.State != "not_applicable" {
					t.Fatalf("the item %+v was hidden as not_applicable", item)
				}
			default:
				t.Fatalf("unexpected bucket %v for %+v", bucket, item)
			}
		}
	})
}
