package main

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

// What a person does with a ticket from Rampart: link one that is there, give it to somebody.

// pasted reads what a person typed: the key of a ticket, its number in the project of the connection, or an address with the key in it. why
// says what is wrong with it.
func (s *server) pasted(ctx context.Context, t *target, text string) (key, why string) {
	text = strings.TrimSpace(text)
	if !strings.Contains(text, "://") {
		if key = strings.ToUpper(text); ticketKey.MatchString(key) {
			return key, ""
		}
		if own := t.settings.DefaultProject + "-" + key; ticketKey.MatchString(own) {
			return own, ""
		}
		return "", "Write the key of a ticket, as SEC-104, or paste its address."
	}
	site := s.jira.site(ctx, t)
	if site == "" {
		return "", "Jira did not say what its address is. Write the key of the ticket, as SEC-104."
	}
	u, err := url.Parse(text)
	home, homeErr := url.Parse(site)
	if err != nil || homeErr != nil || !strings.EqualFold(u.Host, home.Host) {
		return "", "This is not an address of " + site + ", which this connection uses."
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for _, k := range []string{u.Query().Get("selectedIssue"), parts[len(parts)-1]} { // a board has the ticket that is open in the first
		if k = strings.ToUpper(k); ticketKey.MatchString(k) {
			return k, ""
		}
	}
	return "", "There is no key of a ticket in this address."
}

func projectOf(key string) string { return key[:strings.LastIndexByte(key, '-')] }

// FindTicket finds a ticket that is there already. It must be in a project that this connection uses: Rampart will comment on it and close it.
func (s *server) FindTicket(ctx context.Context, req *trackerv1.FindTicketRequest) (*trackerv1.FindTicketResponse, error) {
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return &trackerv1.FindTicketResponse{Error: badRequest(err.Error())}, nil
	}
	no := func(why string) (*trackerv1.FindTicketResponse, error) {
		return &trackerv1.FindTicketResponse{Reason: why}, nil
	}
	uses := func(key string) bool { return slices.Contains(t.used(req.GetPlaces()), projectOf(key)) }
	key, why := s.pasted(ctx, t, req.GetText())
	if why != "" {
		return no(why)
	}
	if !uses(key) {
		return no(projectOf(key) + " is not a project of this connection.")
	}
	var i issue
	err = s.jira.do(ctx, t, http.MethodGet, t.issuePath(key)+"?fields=summary", nil, &i)
	if c := statusOf(err); c == http.StatusNotFound || c == http.StatusGone {
		return no("")
	}
	if err != nil {
		return &trackerv1.FindTicketResponse{Error: callError(err, true)}, nil
	}
	if !ticketKey.MatchString(i.Key) {
		return no("")
	}
	if !uses(i.Key) { // Jira answers for the old key of a ticket that was moved
		return no("The ticket is " + i.Key + " now, and " + projectOf(i.Key) + " is not a project of this connection.")
	}
	return &trackerv1.FindTicketResponse{Found: true, TicketId: i.Key, TicketUrl: link(s.jira.site(ctx, t), i.Key), Title: i.Fields.Summary}, nil
}

// Assign gives a ticket to a person, or to nobody.
func (s *server) Assign(ctx context.Context, req *trackerv1.AssignRequest) (*trackerv1.AssignResponse, error) {
	t, key, e := onTicket(req.GetTarget(), req.GetTicketRef())
	if e != nil {
		return &trackerv1.AssignResponse{Error: e}, nil
	}
	failed := func(err error) (*trackerv1.AssignResponse, error) {
		return &trackerv1.AssignResponse{Error: callError(err, true)}, nil
	}
	var id, name string
	if req.GetEmail() != "" || req.GetAccount() != "" {
		person := &trackerv1.IssuePayload{OwnerEmail: req.GetEmail()}
		if req.GetAccount() != "" {
			person.Mapped = map[string]string{"person": req.GetAccount()}
		}
		s.jira.forget(t) // the person may have just added the account in Jira
		var why string
		var err error
		if id, name, why, err = s.assignee(ctx, t, projectOf(key), person); err != nil {
			return failed(err)
		}
		if id == "" {
			return &trackerv1.AssignResponse{Reason: why + "."}, nil
		}
	}
	if err := s.assign(ctx, t, key, id); err != nil {
		return failed(err)
	}
	return &trackerv1.AssignResponse{Assigned: true, AssigneeName: name}, nil
}

// assign gives a ticket to an account. Without one it is taken off everybody.
func (s *server) assign(ctx context.Context, t *target, key, id string) error {
	var who any
	if id != "" {
		who = id
	}
	field := "name"
	if t.cloud {
		field = "accountId"
	}
	return s.jira.do(ctx, t, http.MethodPut, t.issuePath(key)+"/assignee", map[string]any{field: who}, nil)
}
