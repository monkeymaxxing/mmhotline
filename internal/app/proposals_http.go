package app

import (
	"net/http"
)

type proposalPageData struct {
	Proposal        AgentProposal
	IsAdministrator bool
	CSRF            string
	Error           string
}

func (a *App) RegisterProposalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /approvals/proposals/{proposal_id}", func(w http.ResponseWriter, r *http.Request) {
		a.renderProposalPage(w, r, 200, "")
	})
	mux.HandleFunc("POST /approvals/proposals/{proposal_id}/approve", a.approveProposalHTTP)
	mux.HandleFunc("POST /approvals/proposals/{proposal_id}/dismiss", a.dismissProposalHTTP)
}

func (a *App) renderProposalPage(w http.ResponseWriter, r *http.Request, status int, message string) {
	p, ok := a.pagePrincipal(w, r)
	if !ok {
		return
	}
	member, err := a.CurrentMember(r.Context(), p)
	if err != nil {
		HTTPError(w, err)
		return
	}
	proposal, err := a.ProposalByID(r.Context(), p, r.PathValue("proposal_id"))
	if err != nil {
		HTTPError(w, err)
		return
	}
	frame, ok := readFrameForPage(w)
	if !ok {
		return
	}
	data := proposalPageData{
		Proposal:        proposal,
		IsAdministrator: member.Role == RoleAdministrator,
		CSRF:            a.CSRFToken(w, r),
		Error:           message,
	}
	renderPage(w, status, proposal.Title, frame, proposalPageHeading(frame, proposal), proposalPageBody(frame, data))
}

func (a *App) approveProposalHTTP(w http.ResponseWriter, r *http.Request) {
	p, ok := a.pagePrincipal(w, r)
	if !ok {
		return
	}
	if err := a.CheckBrowserMutation(w, r); err != nil {
		HTTPError(w, err)
		return
	}
	id := r.PathValue("proposal_id")
	if _, err := a.ApproveProposal(r.Context(), p, id); err != nil {
		a.renderProposalPage(w, r, errorStatus(err), publicError(err))
		return
	}
	http.Redirect(w, r, "/approvals/proposals/"+id, http.StatusSeeOther)
}

func (a *App) dismissProposalHTTP(w http.ResponseWriter, r *http.Request) {
	p, ok := a.pagePrincipal(w, r)
	if !ok {
		return
	}
	if err := a.CheckBrowserMutation(w, r); err != nil {
		HTTPError(w, err)
		return
	}
	id := r.PathValue("proposal_id")
	if _, err := a.DismissProposal(r.Context(), p, id, r.PostForm.Get("reason")); err != nil {
		a.renderProposalPage(w, r, errorStatus(err), publicError(err))
		return
	}
	http.Redirect(w, r, "/approvals/proposals/"+id, http.StatusSeeOther)
}
