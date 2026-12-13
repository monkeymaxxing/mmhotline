package app

import (
	"net/http"
	"regexp"
	"strings"
	"time"
)

func (a *App) RegisterWeeklyReportRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /weekly-reports", a.weeklyReportsListPage)
	mux.HandleFunc("GET /weekly-reports/{id}", a.weeklyReportDetailPage)
}

type weeklyReportsListPageData struct {
	Schedule *WeeklyReportSchedule
	Zone     *time.Location
	Checks   []WeeklyReportCheck
	Reports  []WeeklyReport
}

type reportTextPart struct {
	Text string
	URL  string
}

type weeklyReportDetailPageData struct {
	Report       WeeklyReport
	SummaryLines [][]reportTextPart
	FactsLines   [][]reportTextPart
	Deliveries   []deliveryPageView
}

var reportURLPattern = regexp.MustCompile(`https?://[^\s<>()]+`)

func linkifyReportText(text string) [][]reportTextPart {
	rawLines := strings.Split(text, "\n")
	out := make([][]reportTextPart, 0, len(rawLines))
	for _, line := range rawLines {
		var parts []reportTextPart
		pos := 0
		for _, loc := range reportURLPattern.FindAllStringIndex(line, -1) {
			start, end := loc[0], loc[1]
			urlStr := line[start:end]
			trimmed := strings.TrimRight(urlStr, ".,;:!?")
			if trimmed == "" {
				continue
			}
			end = start + len(trimmed)
			if start > pos {
				parts = append(parts, reportTextPart{Text: line[pos:start]})
			}
			parts = append(parts, reportTextPart{Text: trimmed, URL: trimmed})
			pos = end
		}
		if pos < len(line) {
			parts = append(parts, reportTextPart{Text: line[pos:]})
		}
		out = append(out, parts)
	}
	return out
}

func (a *App) weeklyReportsListPage(w http.ResponseWriter, r *http.Request) {
	p, ok := a.contactMethodPrincipal(w, r)
	if !ok {
		return
	}
	reports, checks, schedule, zone, err := a.WeeklyReports(r.Context(), p)
	if err != nil {
		HTTPError(w, err)
		return
	}
	frame, ok := readFrameForPage(w)
	if !ok {
		return
	}
	data := weeklyReportsListPageData{
		Schedule: schedule,
		Zone:     zone,
		Checks:   checks,
		Reports:  reports,
	}
	renderPage(w, http.StatusOK, "Weekly reports", frame, nil, weeklyReportsListBody(frame, data))
}

func (a *App) weeklyReportDetailPage(w http.ResponseWriter, r *http.Request) {
	p, ok := a.contactMethodPrincipal(w, r)
	if !ok {
		return
	}
	m, err := a.CurrentMember(r.Context(), p)
	if err != nil {
		HTTPError(w, err)
		return
	}
	report, deliveries, err := a.WeeklyReportByID(r.Context(), p, r.PathValue("id"))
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
	var factsLines [][]reportTextPart
	if report.FactsText != "" && report.FactsText != report.FullText {
		factsLines = linkifyReportText(report.FactsText)
	}
	data := weeklyReportDetailPageData{
		Report:       report,
		SummaryLines: linkifyReportText(report.FullText),
		FactsLines:   factsLines,
		Deliveries:   deliveryViews,
	}
	renderPage(w, http.StatusOK, report.Title, frame, nil, weeklyReportDetailBody(frame, data))
}
