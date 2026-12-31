package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

// The screen of Jira in Rampart. It is described here as data, drawn by Rampart, and stored there.

const maxLookup = 50

func (s *server) Describe(ctx context.Context, req *trackerv1.DescribeRequest) (*trackerv1.DescribeResponse, error) {
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return &trackerv1.DescribeResponse{Error: badRequest(err.Error())}, nil
	}
	place := t.base
	if site := s.jira.site(ctx, t); site != "" {
		place = site
	}
	if u, err := url.Parse(place); err == nil && u.Host != "" {
		place = u.Host
	}
	inDefault := "The ticket has no project and is not opened."
	if p := t.settings.DefaultProject; p != "" {
		place += ", project " + p
		inDefault = "The ticket goes to " + p + "."
	}
	return &trackerv1.DescribeResponse{
		Place: place, Preview: true, Pages: pages,
		Mappings: []*trackerv1.MappingKind{
			{Kind: "person", Title: "Assignee", Automatic: true,
				Help:      "Who in Jira gets the ticket of somebody's finding. Jira is asked for the e-mail address.",
				WhenEmpty: "The ticket has no assignee and names the owner in its text."},
			{Kind: "team", Title: "Project", Help: "The Jira project that gets the tickets of a team.", WhenEmpty: inDefault},
			{Kind: "application", Title: "Project", Help: "The Jira project that gets the tickets of an application. It counts before the project of the team.",
				WhenEmpty: "The project of the team. Without one: " + inDefault},
			{Kind: "severity", Title: "Priority", Help: "The Jira priority of a ticket.", WhenEmpty: "Jira sets its own default."},
		},
	}, nil
}

func (s *server) Lookup(ctx context.Context, req *trackerv1.LookupRequest) (*trackerv1.LookupResponse, error) {
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return &trackerv1.LookupResponse{Error: badRequest(err.Error())}, nil
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > maxLookup {
		limit = maxLookup
	}
	search, value := strings.TrimSpace(req.GetSearch()), strings.TrimSpace(req.GetForValue())
	var items []*trackerv1.LookupItem
	var more bool
	switch req.GetKind() {
	case "person":
		if search == "" {
			search = value
		}
		items, more, err = s.people(ctx, t, search, value)
	case "team", "application", "project":
		items, more, err = s.projects(ctx, t, search, value)
	case "severity", "priority":
		items, err = s.priorities(ctx, t, search, value)
	default:
		return &trackerv1.LookupResponse{Error: badRequest(fmt.Sprintf("Jira has no counterpart for %q", req.GetKind()))}, nil
	}
	if err != nil {
		return &trackerv1.LookupResponse{Error: callError(err, false)}, nil
	}
	// What fits certainly comes first, so that a cut never hides it.
	slices.SortStableFunc(items, func(a, b *trackerv1.LookupItem) int {
		switch {
		case a.GetExact() == b.GetExact():
			return 0
		case a.GetExact():
			return -1
		}
		return 1
	})
	if len(items) > limit {
		items, more = items[:limit], true
	}
	return &trackerv1.LookupResponse{Items: items, More: more}, nil
}

// user is an account. Cloud knows it by accountId, Data Center by its name.
type user struct {
	AccountID   string `json:"accountId"`
	AccountType string `json:"accountType"`
	Name        string `json:"name"`
	Active      bool   `json:"active"`
	DisplayName string `json:"displayName"`
	Email       string `json:"emailAddress"`
}

func (u user) id(t *target) string {
	if t.cloud {
		return u.AccountID
	}
	return u.Name
}

func (u user) title(t *target) string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.id(t)
}

// named says which account is meant, in the words of this Jira.
func (t *target) named(id string) map[string]string {
	if t.cloud {
		return map[string]string{"accountId": id}
	}
	return map[string]string{"name": id}
}

// asked is the parameter that a search for people has.
func (t *target) asked() string {
	if t.cloud {
		return "query"
	}
	return "username"
}

// people searches accounts. The search matches names and addresses, also addresses that Jira Cloud hides. An account is certain when it alone shows
// the wanted address, or when the whole address finds exactly one account, that account hides its address, and its name is not an address itself:
// then nothing but the hidden address can have matched.
func (s *server) people(ctx context.Context, t *target, search, email string) ([]*trackerv1.LookupItem, bool, error) {
	q := url.Values{"maxResults": {strconv.Itoa(maxLookup)}}
	path := "/user/search"
	if search == "" {
		if t.settings.DefaultProject == "" {
			return nil, false, nil // Jira wants something to search for
		}
		path = "/user/assignable/search"
		q.Set("project", t.settings.DefaultProject)
	} else {
		q.Set(t.asked(), search)
	}
	var users []user
	if err := s.jira.list(ctx, t, t.api(path)+"?"+q.Encode(), &users); err != nil {
		return nil, false, err
	}
	more := len(users) >= maxLookup
	users = slices.DeleteFunc(users, func(u user) bool { return !u.Active || u.id(t) == "" || t.cloud && u.AccountType != "atlassian" })
	same := func(u user) bool { return strings.Contains(email, "@") && strings.EqualFold(u.Email, email) }
	showing := 0
	for _, u := range users {
		if same(u) {
			showing++
		}
	}
	var items []*trackerv1.LookupItem
	for _, u := range users {
		hidden := t.cloud && len(users) == 1 && !more && u.Email == "" && strings.Contains(email, "@") && strings.EqualFold(search, email) && !strings.Contains(u.DisplayName, "@")
		items = append(items, &trackerv1.LookupItem{Id: u.id(t), Name: u.title(t), Hint: u.Email, Exact: same(u) && showing == 1 && !more || hidden})
	}
	return items, more, nil
}

func (s *server) projects(ctx context.Context, t *target, search, value string) ([]*trackerv1.LookupItem, bool, error) {
	type project struct {
		Key      string `json:"key"`
		Name     string `json:"name"`
		Archived bool   `json:"archived"`
	}
	var all []project
	more := false
	if t.cloud { // only those in which this token may open tickets
		q := url.Values{"maxResults": {strconv.Itoa(maxLookup)}, "action": {"create"}, "orderBy": {"name"}}
		if search != "" {
			q.Set("query", search)
		}
		var page struct {
			IsLast *bool     `json:"isLast"`
			Values []project `json:"values"`
		}
		if err := s.jira.list(ctx, t, t.api("/project/search")+"?"+q.Encode(), &page); err != nil {
			return nil, false, err
		}
		all, more = page.Values, page.IsLast != nil && !*page.IsLast
	} else { // all that the token may see: this list has no other question
		if err := s.jira.list(ctx, t, t.api("/project"), &all); err != nil {
			return nil, false, err
		}
		want := strings.ToLower(search)
		all = slices.DeleteFunc(all, func(p project) bool {
			return p.Archived || !strings.Contains(strings.ToLower(p.Key+" "+p.Name), want)
		})
	}
	var items []*trackerv1.LookupItem
	for _, p := range all {
		items = append(items, &trackerv1.LookupItem{Id: p.Key, Name: p.Name, Hint: p.Key,
			Exact: value != "" && (strings.EqualFold(p.Name, value) || strings.EqualFold(p.Key, value))})
	}
	return items, more, nil
}

// priorityNames are what a severity is called among the priorities that Jira comes with. A site can have others.
var priorityNames = map[string][]string{
	"critical": {"highest", "critical", "blocker"},
	"high":     {"high"},
	"medium":   {"medium"},
	"low":      {"low"},
}

func (s *server) priorities(ctx context.Context, t *target, search, severity string) ([]*trackerv1.LookupItem, error) {
	type priority struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	var all []priority
	if t.cloud {
		var page struct {
			Values []priority `json:"values"`
		}
		if err := s.jira.list(ctx, t, t.api("/priority/search")+"?maxResults=50", &page); err != nil {
			return nil, err
		}
		all = page.Values
	} else if err := s.jira.list(ctx, t, t.api("/priority"), &all); err != nil {
		return nil, err
	}
	best := ""
	for _, name := range priorityNames[strings.ToLower(severity)] {
		for _, p := range all {
			if best == "" && strings.EqualFold(p.Name, name) {
				best = p.ID
			}
		}
	}
	var items []*trackerv1.LookupItem
	for _, p := range all {
		if strings.Contains(strings.ToLower(p.Name), strings.ToLower(search)) {
			items = append(items, &trackerv1.LookupItem{Id: p.ID, Name: p.Name, Exact: p.ID == best})
		}
	}
	return items, nil
}

// draft is a ticket before it is sent: what Jira gets, and what a person reads about it.
type draft struct {
	iss      *trackerv1.IssuePayload
	project  string
	title    string
	labels   []string
	priority string
	assignee string
	shown    []*trackerv1.PreviewField
	notes    []string
}

// plan decides where a ticket goes, who gets it and how urgent it is. Preview and CreateIssue both use it, so that what is shown is what is sent.
func (s *server) plan(ctx context.Context, t *target, iss *trackerv1.IssuePayload) (draft, error) {
	d := draft{iss: iss, title: cut(strings.Join(strings.Fields(iss.GetTitle()), " "), maxTitle)}
	show := func(name, value, because string) {
		d.shown = append(d.shown, &trackerv1.PreviewField{Name: name, Value: value, Because: because})
	}
	chosen, because := iss.GetMapped(), "the project of the connection"
	switch {
	case chosen["application"] != "":
		d.project, because = chosen["application"], "application "+iss.GetAppName()
	case chosen["team"] != "":
		d.project, because = chosen["team"], "team "+iss.GetTeam()
	case iss.GetProject() != "":
		d.project = iss.GetProject()
	default:
		d.project = t.settings.DefaultProject
	}
	d.project = strings.ToUpper(strings.TrimSpace(d.project))
	if d.project == "" {
		return d, &apiError{status: http.StatusBadRequest, msg: "no Jira project is chosen for this ticket, and the connection has no defaultProject"}
	}
	if !projectKey.MatchString(d.project) {
		return d, &apiError{status: http.StatusBadRequest, msg: fmt.Sprintf("%q is not the key of a project, as SEC", d.project)}
	}
	show("Project", d.project, because)
	show("Type", t.settings.IssueType, "")

	if id := chosen["severity"]; id != "" {
		d.priority = id
		name := id
		if all, err := s.priorities(ctx, t, "", ""); err == nil {
			for _, p := range all {
				if p.GetId() == id {
					name = p.GetName()
				}
			}
		} else if !unanswered(err) {
			return d, err
		}
		show("Priority", name, "severity "+strings.ToLower(iss.GetSeverity()))
	}

	id, name, note, err := s.assignee(ctx, t, d.project, iss)
	if err != nil {
		return d, err
	}
	if d.assignee = id; id != "" {
		show("Assignee", name, iss.GetOwnerEmail())
	} else {
		d.notes = append(d.notes, note)
	}

	d.labels = append([]string{ownLabel}, t.settings.Labels...)
	if l := iss.GetIdempotencyLabel(); l != "" {
		d.labels = append(d.labels, l)
	}
	show("Labels", strings.Join(d.labels, ", "), "")
	for _, cf := range iss.GetCustomFields() {
		show(cf.GetName(), fmt.Sprint(customValue(cf)), "customFields of the connection")
	}
	return d, nil
}

// assignee is who gets the ticket, or a sentence that says why nobody does.
func (s *server) assignee(ctx context.Context, t *target, project string, iss *trackerv1.IssuePayload) (id, name, note string, err error) {
	owner := iss.GetOwnerEmail()
	id, decided := iss.GetMapped()["person"]
	switch {
	case id != "":
		name = id
	case owner == "":
		return "", "", "Nobody in Rampart owns this finding, so the ticket has no assignee.", nil
	case decided:
		return "", "", "Nobody was chosen for " + owner + ", so the ticket has no assignee.", nil
	default:
		items, _, err := s.people(ctx, t, owner, owner)
		if err != nil && !unanswered(err) {
			return "", "", "", err
		}
		for _, it := range items {
			if it.GetExact() {
				id, name = it.GetId(), it.GetName()
			}
		}
		switch {
		case err != nil:
			return "", "", "Jira could not be asked for " + owner + ", so the ticket has no assignee. The token needs the permission \"Browse users and groups\".", nil
		case id == "" && len(items) > 1:
			return "", "", fmt.Sprintf("%d accounts match %s, so the ticket has no assignee.", len(items), owner), nil
		case id == "":
			return "", "", "No account was found for " + owner + ", so the ticket has no assignee.", nil
		}
	}
	// Jira refuses the whole ticket for an assignee who may not have it.
	ask := url.Values{"project": {project}, "maxResults": {strconv.Itoa(maxLookup)}}
	if t.cloud {
		ask.Set("accountId", id)
	} else {
		ask.Set("username", id)
	}
	var users []user
	err = s.jira.list(ctx, t, t.api("/user/assignable/search")+"?"+ask.Encode(), &users)
	if err != nil {
		if unanswered(err) {
			return id, name, "", nil // not known: the ticket is tried with this person, and again without
		}
		return "", "", "", err
	}
	for _, u := range users {
		if u.id(t) == id {
			return id, u.title(t), "", nil
		}
	}
	return "", "", name + " cannot be assigned in " + project + ", so the ticket has no assignee.", nil
}

func customValue(cf *trackerv1.CustomFieldValue) any {
	switch cf.GetKind() {
	case "number":
		return cf.GetNumberValue()
	case "bool":
		return cf.GetBoolValue()
	}
	return cf.GetStringValue()
}

// body is the text of the ticket. It names the owner when nobody is assigned.
func (d *draft) body() []block {
	owner := ""
	if d.assignee == "" {
		owner = d.iss.GetOwnerEmail()
	}
	return text(d.iss, owner)
}

// fields is the ticket as Jira takes it.
func (d *draft) fields(t *target) map[string]any {
	f := map[string]any{}
	for _, cf := range d.iss.GetCustomFields() {
		f[cf.GetName()] = customValue(cf)
	}
	maps.Copy(f, map[string]any{
		"project":     map[string]string{"key": d.project},
		"summary":     d.title,
		"issuetype":   map[string]string{"name": t.settings.IssueType},
		"labels":      d.labels,
		"description": t.long(d.body()),
	})
	if d.priority != "" {
		f["priority"] = map[string]string{"id": d.priority}
	}
	if d.assignee != "" {
		f["assignee"] = t.named(d.assignee)
	}
	return f
}

func asAPI(err error, e **apiError) bool { return errors.As(err, e) }

// without drops the assignee and the priority when they alone are what Jira refused: a person who may not be assigned in this project, or a
// project that has no priorities. A ticket without them is better than none. It says whether something was dropped.
func (d *draft) without(err error) bool {
	var e *apiError
	if !asAPI(err, &e) || e.status != http.StatusBadRequest || e.whole {
		return false
	}
	for f := range e.fields {
		if f != "assignee" && f != "priority" {
			return false
		}
	}
	dropped := false
	if e.fields["assignee"] != "" && d.assignee != "" {
		d.assignee, dropped = "", true
	}
	if e.fields["priority"] != "" && d.priority != "" {
		d.priority, dropped = "", true
	}
	return dropped
}

func (s *server) Preview(ctx context.Context, req *trackerv1.PreviewRequest) (*trackerv1.PreviewResponse, error) {
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return &trackerv1.PreviewResponse{Error: badRequest(err.Error())}, nil
	}
	d, err := s.plan(ctx, t, req.GetIssue())
	if err != nil {
		return &trackerv1.PreviewResponse{Error: callError(err, d.project != t.settings.DefaultProject)}, nil
	}
	return &trackerv1.PreviewResponse{Title: d.title, Body: shown(d.body()), Fields: d.shown, Notes: d.notes}, nil
}
