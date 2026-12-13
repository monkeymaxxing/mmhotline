package app

import (
	"net/http"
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

type weeklyReportDetailPageData struct {
	Report     WeeklyReport
	Deliveries []deliveryPageView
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
	data := weeklyReportDetailPageData{
		Report:     report,
		Deliveries: deliveryViews,
	}
	renderPage(w, http.StatusOK, report.Title, frame, nil, weeklyReportDetailBody(frame, data))
}
