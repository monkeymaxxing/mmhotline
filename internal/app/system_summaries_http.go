package app

import (
	"net/http"
	"regexp"
	"strings"
	"time"
)

func (a *App) RegisterSystemSummaryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /summaries", a.systemSummariesListPage)
	mux.HandleFunc("GET /summaries/{id}", a.systemSummaryDetailPage)
}

type systemSummariesListPageData struct {
	Schedule  *SystemSummarySchedule
	Zone      *time.Location
	Checks    []SystemSummaryCheck
	Summaries []SystemSummary
}

type summaryTextPart struct {
	Text string
	URL  string
}

type systemSummaryDetailPageData struct {
	Summary      SystemSummary
	SummaryLines [][]summaryTextPart
	FactsLines   [][]summaryTextPart
	Deliveries   []deliveryPageView
}

var summaryURLPattern = regexp.MustCompile(`https?://[^\s<>()]+`)

func linkifySummaryText(text string) [][]summaryTextPart {
	rawLines := strings.Split(text, "\n")
	out := make([][]summaryTextPart, 0, len(rawLines))
	for _, line := range rawLines {
		var parts []summaryTextPart
		pos := 0
		for _, loc := range summaryURLPattern.FindAllStringIndex(line, -1) {
			start, end := loc[0], loc[1]
			urlStr := line[start:end]
			trimmed := strings.TrimRight(urlStr, ".,;:!?")
			if trimmed == "" {
				continue
			}
			end = start + len(trimmed)
			if start > pos {
				parts = append(parts, summaryTextPart{Text: line[pos:start]})
			}
			parts = append(parts, summaryTextPart{Text: trimmed, URL: trimmed})
			pos = end
		}
		if pos < len(line) {
			parts = append(parts, summaryTextPart{Text: line[pos:]})
		}
		out = append(out, parts)
	}
	return out
}

func (a *App) systemSummariesListPage(w http.ResponseWriter, r *http.Request) {
	p, ok := a.contactMethodPrincipal(w, r)
	if !ok {
		return
	}
	summaries, checks, schedule, zone, err := a.SystemSummaries(r.Context(), p)
	if err != nil {
		HTTPError(w, err)
		return
	}
	frame, ok := readFrameForPage(w)
	if !ok {
		return
	}
	data := systemSummariesListPageData{
		Schedule:  schedule,
		Zone:      zone,
		Checks:    checks,
		Summaries: summaries,
	}
	renderPage(w, http.StatusOK, "Summaries", frame, nil, systemSummariesListBody(frame, data))
}

func (a *App) systemSummaryDetailPage(w http.ResponseWriter, r *http.Request) {
	p, ok := a.contactMethodPrincipal(w, r)
	if !ok {
		return
	}
	m, err := a.CurrentMember(r.Context(), p)
	if err != nil {
		HTTPError(w, err)
		return
	}
	summary, deliveries, err := a.SystemSummaryByID(r.Context(), p, r.PathValue("id"))
	if err != nil {
		HTTPError(w, err)
		return
	}
	people, err := a.membersForHistory(r.Context(), p)
	if err != nil {
		HTTPError(w, err)
		return
	}
	owners := map[string]string{}
	for _, person := range people {
		owners[person.ID] = person.Name
	}
	var deliveryViews []deliveryPageView
	for _, d := range deliveries {
		deliveryViews = append(deliveryViews, viewDelivery(d, m.ID, owners))
	}
	frame, ok := readFrameForPage(w)
	if !ok {
		return
	}
	var factsLines [][]summaryTextPart
	if summary.FactsText != "" && summary.FactsText != summary.FullText {
		factsLines = linkifySummaryText(summary.FactsText)
	}
	data := systemSummaryDetailPageData{
		Summary:      summary,
		SummaryLines: linkifySummaryText(summary.FullText),
		FactsLines:   factsLines,
		Deliveries:   deliveryViews,
	}
	renderPage(w, http.StatusOK, summary.Title, frame, nil, systemSummaryDetailBody(frame, data))
}
