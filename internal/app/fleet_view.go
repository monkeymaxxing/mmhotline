package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The dashboard's picture of the system reads the monitoring tool's fleet
// view: docs/changing-mmhotline/design/interface.md#the-monitoring-tools-fleet-view.

// fleetViewTimeLimit bounds one read of the fleet view, the command's run
// included. The fleet view answers from the hub's memory in about a second
// even for a large fleet; a hung command must not hold the dashboard longer.
// The service unit's RuntimeMaxSec=20 then ends the command itself.
const fleetViewTimeLimit = 10 * time.Second

// fleetViewSizeLimit bounds the answer MMHotline reads into memory to
// decode. A fleet view takes a few KiB for each server, so 64 MiB fits a
// fleet of more than ten thousand servers; a wrong command that prints
// without end must not fill the memory of the process that sends every alert.
const fleetViewSizeLimit = 64 << 20

// fleetView is the part of the fleet view MMHotline reads; it ignores every
// other field.
type fleetView struct {
	Nodes []fleetViewNode `json:"nodes"`
	// SetAsideFindingCount counts the findings below sos that the fleet
	// hub sets aside after an investigation, on NodesWithSetAsideFindings
	// servers (MMWatchdog 0.2.0 and later; older ones leave them out, which
	// reads as none). Such a finding leaves its server's exit code and
	// attention list, so the dashboard shows the count on a line of its
	// own, as MMWatchdog's fleet view does, rather than not at all.
	SetAsideFindingCount      int `json:"set_aside_finding_count"`
	NodesWithSetAsideFindings int `json:"nodes_with_set_aside_findings"`
}

// setAsideLine is the servers part's line about set-aside findings, as
// "Set aside after an investigation: 1 finding on 5000 servers", or "".
func (view fleetView) setAsideLine() string {
	if view.SetAsideFindingCount == 0 {
		return ""
	}
	return "Set aside after an investigation: " + countedNoun(view.SetAsideFindingCount, "finding", "findings") + " on " + countedNoun(view.NodesWithSetAsideFindings, "server", "servers") + ". sudo mmwatchdog fleet set-aside-findings on the fleet hub lists them."
}

func countedNoun(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

type fleetViewNode struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	ExitCode int    `json:"exit_code"`
	// NodeGroups are the node groups the server is in; a server can be in
	// several, or in none.
	NodeGroups           []string  `json:"this_node_is_in_node_groups"`
	LastReportReceivedAt time.Time `json:"last_report_received_at"`
	SilenceAlertSeverity string    `json:"silence_alert_severity"`
	Report               *struct {
		AlertSeverityWhenThisNodeGoesSilent string `json:"alert_severity_when_this_node_goes_silent"`
		Summary                             struct {
			Attention []fleetViewAttention `json:"attention"`
		} `json:"summary"`
	} `json:"report"`
}

// fleetViewAttention is one check on a server that needs attention.
type fleetViewAttention struct {
	Check         string    `json:"check"`
	WhatIsChecked string    `json:"what_is_checked,omitempty"`
	Finding       string    `json:"finding"`
	State         string    `json:"state"`
	AlertSeverity string    `json:"alert_severity"`
	Since         time.Time `json:"since"`
	Message       string    `json:"message"`
}

// fleetServer is one server of the fleet view as the dashboard shows it.
type fleetServer struct {
	Name string
	// Groups names its node groups in plain words, such as "App servers,
	// Frankfurt"; "" for a server in none.
	Groups string
	// Severity is the worst alert severity among the server's silence and
	// attention checks ("sos", "warn", or "info"); "" for healthy servers.
	Severity string
	// A server that needs attention, whose exit code is not 0, shows why:
	// its silence, with when its last report arrived, the checks of its last
	// report that need attention, or, with neither, its exit code.
	Silent               bool
	LastReportReceivedAt time.Time
	Checks               []fleetViewAttention
	ExitCode             int
}

// readFleetView connects to the fleet view socket, where systemd runs the
// command as root for each connection, and reads its output until the
// command ends.
func readFleetView(ctx context.Context, socket string) (fleetView, error) {
	ctx, cancel := context.WithTimeout(ctx, fleetViewTimeLimit)
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return fleetView{}, fmt.Errorf("MMHotline could not connect to the fleet view socket %s, which sudo mmhotline install sets up: %w", socket, err)
	}
	defer connection.Close()
	deadline, _ := ctx.Deadline()
	_ = connection.SetDeadline(deadline)
	output, err := io.ReadAll(io.LimitReader(connection, fleetViewSizeLimit+1))
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return fleetView{}, fmt.Errorf("the fleet view command did not finish within %s", durationText(fleetViewTimeLimit))
	case err != nil:
		return fleetView{}, fmt.Errorf("MMHotline could not read the fleet view: %w", err)
	}
	return decodeFleetView(output)
}

// decodeFleetView reads what the fleet view command printed.
func decodeFleetView(output []byte) (fleetView, error) {
	switch {
	case len(output) > fleetViewSizeLimit:
		return fleetView{}, errors.New("the fleet view is larger than MMHotline's 64 MiB limit for the fleet view")
	case len(strings.TrimSpace(string(output))) == 0:
		return fleetView{}, errors.New("the fleet view command printed nothing; check the command's errors with sudo journalctl -u 'mmhotline-fleet-view@*'")
	}
	var view fleetView
	if err := json.Unmarshal(output, &view); err != nil {
		return fleetView{}, fmt.Errorf("the fleet view command printed invalid JSON (%v); check the command's errors with sudo journalctl -u 'mmhotline-fleet-view@*'", err)
	}
	if view.Nodes == nil {
		return fleetView{}, errors.New(`the fleet view command printed JSON without a "nodes" list`)
	}
	return view, nil
}

// normalizeAttentionSeverity maps an alert_severity field to "sos", "warn",
// or "info". Missing or unrecognized values default safely to "sos" so urgent
// issues from older monitoring tools are never downgraded.
func normalizeAttentionSeverity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "sos":
		return "sos"
	case "warn":
		return "warn"
	case "info":
		return "info"
	default:
		return "sos"
	}
}

func attentionSeverityRank(severity string) int {
	switch severity {
	case "sos":
		return 3
	case "warn":
		return 2
	case "info":
		return 1
	default:
		return 0
	}
}

// serverSeverity returns the worst alert severity among a server's silence
// state and attention checks. A server with neither silence nor checks is
// "warn" for exit code 3 (unknown monitoring health) and "sos" otherwise.
func serverSeverity(node fleetViewNode, silent bool, checks []fleetViewAttention) string {
	if !silent && len(checks) == 0 {
		if node.ExitCode == 3 {
			return "warn"
		}
		return "sos"
	}
	worst := ""
	consider := func(s string) {
		s = normalizeAttentionSeverity(s)
		if attentionSeverityRank(s) > attentionSeverityRank(worst) {
			worst = s
		}
	}
	if silent {
		silenceSeverity := strings.TrimSpace(node.SilenceAlertSeverity)
		if silenceSeverity == "" && node.Report != nil {
			silenceSeverity = strings.TrimSpace(node.Report.AlertSeverityWhenThisNodeGoesSilent)
		}
		consider(silenceSeverity)
	}
	for _, check := range checks {
		consider(check.AlertSeverity)
	}
	return worst
}

// fleetServers lists the fleet view's servers that need attention (sorted by
// worst severity first, then by name) and the healthy ones (sorted by name).
// A server is listed once, whatever groups it is in, so no failing server is
// left out of the picture.
func fleetServers(view fleetView) (needAttention, healthy []fleetServer) {
	for _, node := range view.Nodes {
		server := fleetServer{Name: node.Name, Groups: plainGroupNames(node.NodeGroups), ExitCode: node.ExitCode}
		if node.ExitCode == 0 {
			healthy = append(healthy, server)
			continue
		}
		server.Silent, server.LastReportReceivedAt = node.State == "silent", node.LastReportReceivedAt
		if node.Report != nil {
			server.Checks = node.Report.Summary.Attention
		}
		server.Severity = serverSeverity(node, server.Silent, server.Checks)
		needAttention = append(needAttention, server)
	}
	byName := func(a, b fleetServer) int { return strings.Compare(a.Name, b.Name) }
	bySeverityThenName := func(a, b fleetServer) int {
		if order := cmp.Compare(attentionSeverityRank(b.Severity), attentionSeverityRank(a.Severity)); order != 0 {
			return order
		}
		return strings.Compare(a.Name, b.Name)
	}
	slices.SortStableFunc(needAttention, bySeverityThenName)
	slices.SortStableFunc(healthy, byName)
	return needAttention, healthy
}

// plainGroupNames writes node groups' names in plain words, as a person
// says them: app_servers is "App servers".
func plainGroupNames(groups []string) string {
	names := make([]string, 0, len(groups))
	for _, group := range groups {
		names = append(names, capitalize(strings.ReplaceAll(group, "_", " ")))
	}
	return strings.Join(names, ", ")
}
