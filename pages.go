package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

// The pages that this container adds to Rampart: the projects it uses and the tickets in them. Only projects of the connection are read or changed,
// and only tickets that came from Rampart.

const (
	maxProjects = 20 // of one page: each is a call or two
	maxTickets  = 100
)

var pages = []*trackerv1.ScreenPage{
	{Id: "projects", Title: "Projects", Help: "Whether Jira takes a ticket in each project that is used."},
	{Id: "tickets", Title: "Tickets", Help: "The open tickets that came from Rampart. Open one by hand, comment, assign, start the work, add a follower."},
}

func cell(text string) *trackerv1.PageCell { return &trackerv1.PageCell{Text: text} }
func toned(text, tone string) *trackerv1.PageCell {
	return &trackerv1.PageCell{Text: text, Tone: tone}
}
func linked(text, link string) *trackerv1.PageCell {
	return &trackerv1.PageCell{Text: text, Link: link}
}

func (s *server) Show(ctx context.Context, req *trackerv1.ShowRequest) (*trackerv1.ShowResponse, error) {
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return &trackerv1.ShowResponse{Error: badRequest(err.Error())}, nil
	}
	keys, block := t.used(req.GetPlaces()), &trackerv1.PageBlock{}
	if len(keys) > maxProjects {
		block.Text = fmt.Sprintf("The first %d of %d projects are read.", maxProjects, len(keys))
		keys = keys[:maxProjects]
	}
	out := &trackerv1.ShowResponse{Blocks: []*trackerv1.PageBlock{block}}
	switch req.GetPage() {
	case "projects":
		block.Table, err = s.showProjects(ctx, t, keys)
	case "tickets":
		block.Table, err = s.showTickets(ctx, t, keys, block)
		out.Actions = ticketActions(t, keys)
	default:
		return &trackerv1.ShowResponse{Error: &trackerv1.TrackerCallError{HttpStatus: http.StatusNotFound, Fatal: true, Message: "Jira has no page " + req.GetPage()}}, nil
	}
	if err != nil {
		return &trackerv1.ShowResponse{Error: callError(err, false)}, nil
	}
	return out, nil
}

const noProject = "No project is chosen. Choose one for a team or an application, or set defaultProject."

// showProjects reads the form of a new ticket in each project, and compares it with what Rampart sends.
func (s *server) showProjects(ctx context.Context, t *target, keys []string) (*trackerv1.PageTable, error) {
	table := &trackerv1.PageTable{Columns: []string{"Project", "Tickets", "Assignee", "Priority"}, Empty: noProject}
	site := s.jira.site(ctx, t)
	for _, key := range keys {
		f, err := s.form(ctx, t, key)
		if err != nil {
			return nil, err
		}
		row := &trackerv1.PageRow{Id: key, Cells: []*trackerv1.PageCell{linked(key, link(site, key))}}
		if f.problem != "" {
			row.Cells = append(row.Cells, toned(f.problem, "bad"), cell(""), cell(""))
		} else {
			row.Cells = append(row.Cells, toned("Can be opened", "good"), onForm(f.has["assignee"]), onForm(f.has["priority"]))
		}
		table.Rows = append(table.Rows, row)
	}
	return table, nil
}

func onForm(has bool) *trackerv1.PageCell {
	if has {
		return cell("Set")
	}
	return toned("Not in this project, left out", "warning")
}

// form is what a project asks of a new ticket.
type form struct {
	problem string // why Jira would refuse a ticket. Empty: it would not
	has     map[string]bool
}

// sentAlways are the fields of every ticket that Rampart opens. Jira fills in the reporter from the token.
var sentAlways = []string{"project", "issuetype", "summary", "description", "labels", "reporter"}

func (s *server) form(ctx context.Context, t *target, project string) (form, error) {
	base := t.api("/issue/createmeta/" + url.PathEscape(project) + "/issuetypes")
	type kind struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	var types struct {
		Cloud      []kind `json:"issueTypes"`
		DataCenter []kind `json:"values"`
	}
	err := s.jira.list(ctx, t, base+"?maxResults=200", &types)
	all := append(types.Cloud, types.DataCenter...)
	if err != nil && unanswered(err) || err == nil && len(all) == 0 {
		return form{problem: "There is no such project, or this token may not open tickets in it"}, nil
	}
	if err != nil {
		return form{}, err
	}
	id, names := "", []string{}
	for _, k := range all {
		names = append(names, k.Name)
		if strings.EqualFold(k.Name, t.settings.IssueType) {
			id = k.ID
		}
	}
	if id == "" {
		return form{problem: fmt.Sprintf("It has no type %s. It has: %s", t.settings.IssueType, strings.Join(names, ", "))}, nil
	}
	type field struct {
		ID         string `json:"fieldId"`
		Name       string `json:"name"`
		Required   bool   `json:"required"`
		HasDefault bool   `json:"hasDefaultValue"`
	}
	var fields struct {
		Cloud      []field `json:"fields"`
		Results    []field `json:"results"` // the documentation of Cloud names both
		DataCenter []field `json:"values"`
	}
	if err := s.jira.list(ctx, t, base+"/"+url.PathEscape(id)+"?maxResults=200", &fields); err != nil {
		return form{}, err
	}
	f, missing := form{has: map[string]bool{}}, []string{}
	for _, x := range slices.Concat(fields.Cloud, fields.Results, fields.DataCenter) {
		f.has[x.ID] = true
		if _, custom := t.settings.CustomFields[x.ID]; x.Required && !x.HasDefault && !custom && !slices.Contains(sentAlways, x.ID) && !slices.Contains(missing, x.Name) {
			missing = append(missing, x.Name)
		}
	}
	switch {
	case len(missing) > 0:
		f.problem = "It asks for fields that Rampart does not always send: " + strings.Join(missing, ", ") + ". Set them in customFields"
	case !f.has["labels"]:
		f.problem = "Labels is not a field of a new ticket here, and Rampart finds its tickets by them. A Jira administrator adds Labels to the screens of the project"
	}
	return f, nil
}

func (s *server) showTickets(ctx context.Context, t *target, keys []string, block *trackerv1.PageBlock) (*trackerv1.PageTable, error) {
	table := &trackerv1.PageTable{Columns: []string{"Ticket", "Title", "Status", "Assignee", "Opened"}, Empty: "No open ticket came from Rampart."}
	if len(keys) == 0 {
		table.Empty = noProject
	}
	var open []issue
	var silent []string
	for _, key := range keys {
		// The key stands in quotes: a project may be called AND.
		found, err := s.search(ctx, t, fmt.Sprintf(`project = "%s" AND labels = %s AND statusCategory != Done ORDER BY created DESC`, key, ownLabel), maxTickets,
			"summary", "status", "assignee", "created", "labels")
		if err != nil && !unanswered(err) {
			return nil, err
		}
		if err != nil {
			silent = append(silent, key)
		}
		open = append(open, found...)
	}
	if len(silent) > 0 {
		block.Text = strings.TrimSpace(block.Text + " This token may not read them in " + strings.Join(silent, ", ") + ".")
	}
	slices.SortStableFunc(open, func(a, b issue) int { return strings.Compare(rfc3339(b.Fields.Created), rfc3339(a.Fields.Created)) })
	if len(open) > maxTickets {
		block.Text = strings.TrimSpace(fmt.Sprintf("%s The newest %d tickets are shown.", block.Text, maxTickets))
		open = open[:maxTickets]
	}
	site := s.jira.site(ctx, t)
	for _, i := range open {
		who, can := "", []string{"comment", "assign", "follow"}
		if i.Fields.Assignee != nil {
			who = i.Fields.Assignee.title(t)
		}
		if i.Fields.Status.Category.Key == "new" {
			can = append(can, "start")
		}
		if !i.ofFinding() { // Rampart closes the ticket of a finding by itself, when the finding is closed
			can = append(can, "close")
		}
		table.Rows = append(table.Rows, &trackerv1.PageRow{Id: i.Key, Actions: can, Cells: []*trackerv1.PageCell{
			linked(i.Key, link(site, i.Key)), cell(cut(i.Fields.Summary, 120)), cell(i.Fields.Status.Name), cell(who), cell(day(i.Fields.Created)),
		}})
	}
	return table, nil
}

// ofFinding says whether a ticket is one of Rampart, and not one that a person opened on the page.
func (i issue) ofFinding() bool {
	return slices.ContainsFunc(i.Fields.Labels, func(l string) bool { return strings.HasPrefix(l, findingLabel) })
}

func (i issue) ours() bool { return i.ofFinding() || slices.Contains(i.Fields.Labels, ownLabel) }

func day(at string) string {
	d, err := time.Parse(time.RFC3339, rfc3339(at))
	if err != nil {
		return ""
	}
	return d.Format("2006-01-02 15:04") + " UTC"
}

func ticketActions(t *target, keys []string) []*trackerv1.PageAction {
	person := func(help string, required bool) []*trackerv1.ActionField {
		return []*trackerv1.ActionField{{Name: "person", Title: "Person", Help: help, Kind: "lookup", LookupKind: "person", Required: required}}
	}
	out := []*trackerv1.PageAction{
		{Id: "comment", Title: "Comment", OnRow: true, Fields: []*trackerv1.ActionField{{Name: "text", Title: "Comment", Kind: "long_text", Required: true}}},
		{Id: "assign", Title: "Assign", OnRow: true, Fields: person("Leave it empty to take the ticket off everybody.", false)},
		{Id: "follow", Title: "Add a follower", OnRow: true, Fields: person("Jira gives a ticket to one person. Others can follow it and hear of each change. The person must be allowed to see the project.", true)},
		{Id: "start", Title: "Start the work", OnRow: true, Confirm: "Move this ticket to a status that is in progress?"},
		{Id: "close", Title: "Close", OnRow: true, Confirm: "Close this ticket?"},
	}
	if len(keys) == 0 {
		return out
	}
	open := &trackerv1.PageAction{Id: "open", Title: "Open a ticket", Help: "One that belongs to no finding. Tickets of findings are opened by Rampart.", Fields: []*trackerv1.ActionField{
		{Name: "project", Title: "Project", Kind: "choice", Required: true, Value: keys[0]},
		{Name: "title", Title: "Title", Kind: "text", Required: true},
		{Name: "text", Title: "Text", Kind: "long_text"},
		{Name: "person", Title: "Assignee", Kind: "lookup", LookupKind: "person"},
		{Name: "priority", Title: "Priority", Kind: "lookup", LookupKind: "priority"},
	}}
	for _, k := range keys {
		open.Fields[0].Choices = append(open.Fields[0].Choices, &trackerv1.LookupItem{Id: k, Name: k})
	}
	return append([]*trackerv1.PageAction{open}, out...)
}

func refused(msg string) (*trackerv1.ActResponse, error) {
	return &trackerv1.ActResponse{Error: badRequest(msg)}, nil
}

// tell gives the result of a call, or what Jira said against it.
func tell(err error, message, link string) (*trackerv1.ActResponse, error) {
	if err != nil {
		return &trackerv1.ActResponse{Error: callError(err, false)}, nil
	}
	return &trackerv1.ActResponse{Message: message, Link: link}, nil
}

func (s *server) Act(ctx context.Context, req *trackerv1.ActRequest) (*trackerv1.ActResponse, error) {
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return refused(err.Error())
	}
	if req.GetPage() != "tickets" {
		return refused("the page " + req.GetPage() + " of Jira has no actions")
	}
	keys, v := t.used(req.GetPlaces()), req.GetValues()
	if req.GetAction() == "open" {
		if !slices.Contains(keys, v["project"]) {
			return refused("choose one of the projects that are used")
		}
		return s.openByHand(ctx, t, v)
	}
	key := req.GetRow()
	if m := ticketKey.FindStringSubmatch(key); m == nil || !slices.Contains(keys, m[1]) {
		return refused("this row is not of a project that is used")
	}
	return s.actOnTicket(ctx, t, key, req.GetAction(), v)
}

func (s *server) openByHand(ctx context.Context, t *target, v map[string]string) (*trackerv1.ActResponse, error) {
	d := draft{iss: &trackerv1.IssuePayload{Description: v["text"]}, project: v["project"], title: cut(strings.Join(strings.Fields(v["title"]), " "), maxTitle),
		labels: append([]string{ownLabel}, t.settings.Labels...), assignee: v["person"], priority: v["priority"]}
	if d.title == "" {
		return refused("a ticket needs a title")
	}
	site := s.jira.site(ctx, t)
	var made issue
	err := s.jira.do(ctx, t, http.MethodPost, t.api("/issue"), map[string]any{"fields": d.fields(t)}, &made)
	return tell(err, "Ticket "+made.Key+" is open.", link(site, made.Key))
}

func (s *server) actOnTicket(ctx context.Context, t *target, key, action string, v map[string]string) (*trackerv1.ActResponse, error) {
	path := t.issuePath(key)
	var i issue
	if err := s.jira.do(ctx, t, http.MethodGet, path+"?fields=labels,status", nil, &i); err != nil {
		return tell(err, "", "")
	}
	if i.Key != key || !i.ours() {
		return refused(key + " did not come from Rampart, so it is left alone")
	}
	page := link(s.jira.site(ctx, t), key)
	switch action {
	case "comment":
		if strings.TrimSpace(v["text"]) == "" {
			return refused("a comment needs a text")
		}
		return tell(s.comment(ctx, t, key, v["text"]), "The comment is on "+key+".", page)
	case "assign":
		var who any // null takes the ticket off everybody
		done := "Nobody is assigned to " + key + " now."
		if v["person"] != "" {
			who, done = v["person"], key+" has a new assignee."
		}
		field := "name"
		if t.cloud {
			field = "accountId"
		}
		return tell(s.jira.do(ctx, t, http.MethodPut, path+"/assignee", map[string]any{field: who}, nil), done, page)
	case "follow":
		if v["person"] == "" {
			return refused("choose a person")
		}
		return tell(s.jira.do(ctx, t, http.MethodPost, path+"/watchers", v["person"], nil), "The person follows "+key+" now.", page)
	case "start":
		return tell(s.move(ctx, t, key, "indeterminate"), "The work on "+key+" has started.", page)
	case "close":
		if i.ofFinding() {
			return refused(key + " is the ticket of a finding. Rampart closes it when the finding is closed")
		}
		return tell(s.move(ctx, t, key, "done"), key+" is closed.", page)
	}
	return refused("there is no action " + action + " for a ticket")
}
