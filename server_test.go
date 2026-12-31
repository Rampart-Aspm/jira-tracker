package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

var bg = context.Background()

const label = "rampart-f-0123456789abcdef0123456789abcdef"

func finding() *trackerv1.IssuePayload {
	return &trackerv1.IssuePayload{Title: "SQL injection in  search\nbox", Description: "User input reaches a query.\nSee:\n```\nselect *\n```\n- one\n- two", Severity: "high", RiskScore: 81, RiskBand: "critical",
		AppName: "shop", Team: "payments", OwnerEmail: "robin@example.com", IdempotencyLabel: label, FindingUrl: "https://rampart.example.com/findings?sel=1", LocationPath: "src/search.go"}
}

func ok(t *testing.T, err error, e *trackerv1.TrackerCallError) {
	t.Helper()
	if err != nil || e != nil {
		t.Fatalf("error %v, %v", err, e)
	}
}

// both runs a test against a Jira Cloud and against a Data Center.
func both(t *testing.T, test func(t *testing.T, f *fake, s *server)) {
	for name, cloud := range map[string]bool{"cloud": true, "datacenter": false} {
		t.Run(name, func(t *testing.T) { test(t, newFake(t, cloud), newServer()) })
	}
}

func asJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestOneTicketFromOpenToClosed(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		made, err := s.CreateIssue(bg, &trackerv1.CreateIssueRequest{Target: f.target(map[string]any{"labels": []string{"security"}}), Issue: finding()})
		ok(t, err, made.GetError())
		if made.GetTicketId() != "SEC-1" || made.GetTicketUrl() != f.URL+"/browse/SEC-1" {
			t.Fatalf("ticket %q %q", made.GetTicketId(), made.GetTicketUrl())
		}
		i := f.issues[0]
		if i.Fields["summary"] != "SQL injection in search box" || asJSON(i.Fields["labels"]) != `["rampart","security","`+label+`"]` {
			t.Fatalf("ticket %v", i.Fields)
		}
		who := `{"name":"robin"}`
		if f.cloud {
			who = `{"accountId":"acc-1"}`
		}
		if asJSON(i.Fields["assignee"]) != who {
			t.Errorf("assignee %v", i.Fields["assignee"])
		}
		body := asJSON(i.Fields["description"])
		for _, want := range []string{"User input reaches a query.", "select *", "Severity: high", "Risk: 81 (critical)", "Place: src/search.go", "https://rampart.example.com/findings?sel=1"} {
			if !strings.Contains(body, want) {
				t.Errorf("the text has no %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, "robin@example.com") {
			t.Error("the text names the owner although the ticket is assigned")
		}

		found, err := s.FindIssueByLabel(bg, &trackerv1.FindIssueByLabelRequest{Target: f.target(nil), Label: label})
		ok(t, err, found.GetError())
		if !found.GetFound() || found.GetTicketId() != "SEC-1" || found.GetTicketUrl() != made.GetTicketUrl() {
			t.Fatalf("found %v", found)
		}
		none, err := s.FindIssueByLabel(bg, &trackerv1.FindIssueByLabelRequest{Target: f.target(nil), Label: "rampart-f-other"})
		ok(t, err, none.GetError())
		if none.GetFound() {
			t.Fatalf("found %v", none)
		}

		c, err := s.Comment(bg, &trackerv1.CommentRequest{Target: f.target(nil), TicketRef: "SEC-1", Body: "Seen again.\n\nTwice."})
		ok(t, err, c.GetError())
		if got := asJSON(i.Comments); f.cloud != strings.Contains(got, `"type":"doc"`) || !strings.Contains(got, "Seen again.") {
			t.Errorf("comment %s", got)
		}
		state := func() *trackerv1.PolledTicketState {
			t.Helper()
			p, err := s.PollStates(bg, &trackerv1.PollStatesRequest{Target: f.target(nil), TicketRefs: []string{"SEC-1"}})
			ok(t, err, p.GetError())
			return p.GetStates()[0]
		}
		if st := state(); st.GetClosed() || st.GetExternalStatus() != "To Do" || st.GetUpdatedAtRfc3339() != "2026-12-30T02:05:09Z" {
			t.Fatalf("state %v", st)
		}
		cl, err := s.Close(bg, &trackerv1.CloseRequest{Target: f.target(nil), TicketRef: "SEC-1"})
		ok(t, err, cl.GetError())
		if st := state(); !st.GetClosed() || st.GetExternalStatus() != "Done" {
			t.Fatalf("state %v", st)
		}
		// Closing what is closed changes nothing, whoever closed it and however.
		i.Status = "Won't Do"
		before := f.count("POST /rest/api/" + map[bool]string{true: "3", false: "2"}[f.cloud] + "/issue/SEC-1/transitions")
		cl, err = s.Close(bg, &trackerv1.CloseRequest{Target: f.target(nil), TicketRef: "SEC-1"})
		ok(t, err, cl.GetError())
		if i.Status != "Won't Do" || f.count("POST /rest/api/"+map[bool]string{true: "3", false: "2"}[f.cloud]+"/issue/SEC-1/transitions") != before {
			t.Fatalf("a ticket that was closed as %q was moved", i.Status)
		}
		r, err := s.Reopen(bg, &trackerv1.ReopenRequest{Target: f.target(nil), TicketRef: "SEC-1"})
		ok(t, err, r.GetError())
		if i.Status != "To Do" {
			t.Fatalf("reopened to %q", i.Status)
		}
	})
}

// A token that ended is not refused: Jira answers as it answers a stranger, and a stranger sees no tickets.
func TestATokenThatEndedDeletesNoTicket(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		f.add(fakeIssue{Key: "SEC-1"})
		bad := f.target(nil)
		bad.Secrets["credentials"] = "ended"
		p, err := s.PollStates(bg, &trackerv1.PollStatesRequest{Target: bad, TicketRefs: []string{"SEC-1", "SEC-9"}})
		if err != nil || len(p.GetStates()) != 0 || p.GetError().GetScope() != "tracker" || p.GetError().GetHttpStatus() != 401 || !strings.Contains(p.GetError().GetMessage(), "does not accept the token") {
			t.Fatalf("%v %v", p, err)
		}
		fd, _ := s.FindIssueByLabel(bg, &trackerv1.FindIssueByLabelRequest{Target: bad, Label: label})
		cr, _ := s.CreateIssue(bg, &trackerv1.CreateIssueRequest{Target: bad, Issue: finding()})
		ch, _ := s.Check(bg, &trackerv1.CheckRequest{Target: bad})
		lk, _ := s.Lookup(bg, &trackerv1.LookupRequest{Target: bad, Kind: "team"})
		for name, e := range map[string]*trackerv1.TrackerCallError{"find": fd.GetError(), "create": cr.GetError(), "check": ch.GetError(), "lookup": lk.GetError()} {
			if e.GetHttpStatus() != 401 || e.GetScope() != "tracker" {
				t.Errorf("%s: %v", name, e)
			}
		}
		if len(f.issues) != 1 {
			t.Error("a ticket was opened")
		}
	})
	f, s := newFake(t, true), newServer()
	f.answer = func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("X-Seraph-LoginReason", "AUTHENTICATION_DENIED")
		w.WriteHeader(403)
		return true
	}
	ch, _ := s.Check(bg, &trackerv1.CheckRequest{Target: f.target(nil)})
	if !strings.Contains(ch.GetError().GetMessage(), "in a browser") || ch.GetError().GetScope() != "tracker" {
		t.Errorf("%v", ch.GetError())
	}
}

func TestPollReadsManyAtOnce(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		var refs []string
		for n := range 230 {
			i := fakeIssue{Key: fmt.Sprintf("SEC-%d", n+1)}
			if n%2 == 0 {
				i.Status, i.Resolution = "Done", "Fixed"
			}
			f.add(i)
			refs = append(refs, i.Key)
		}
		f.issues[4].OldKey, f.issues[4].Key = "SEC-5", "PAY-77" // moved
		refs = append(refs, "SEC-999", "nonsense", " sec-1 ")
		p, err := s.PollStates(bg, &trackerv1.PollStatesRequest{Target: f.target(nil), TicketRefs: refs})
		ok(t, err, p.GetError())
		if len(p.GetStates()) != len(refs) {
			t.Fatalf("%d states of %d", len(p.GetStates()), len(refs))
		}
		for n, st := range p.GetStates() {
			want := n%2 == 0
			status := map[bool]string{true: "Done", false: "To Do"}[want]
			switch n {
			case 230, 231:
				want, status = false, ""
			case 232:
				want, status = true, "Done"
			}
			if st.GetMissing() != (n == 230 || n == 231) || st.GetCurrentRef() != map[bool]string{true: "PAY-77"}[n == 4] {
				t.Errorf("%d: %v", n, st)
			}
			if st.GetTicketRef() != refs[n] || st.GetClosed() != want || st.GetExternalStatus() != status || want && st.GetResolution() != "Fixed" {
				t.Errorf("%d: %v", n, st)
			}
		}
		if n := len(f.calls); n != 3+2+3 { // three pages, one call for each that was not in them, and who closed those of each page
			t.Errorf("%d calls: %v", n, f.calls)
		}
	})
}

func TestPollStopsWhenJiraAsksToWait(t *testing.T) {
	f, s := newFake(t, true), newServer()
	var refs []string
	for n := range 150 {
		f.add(fakeIssue{Key: fmt.Sprintf("SEC-%d", n+1)})
		refs = append(refs, fmt.Sprintf("SEC-%d", n+1))
	}
	f.answer = func(w http.ResponseWriter, _ *http.Request) bool {
		if len(f.calls) < 2 {
			return false
		}
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(429)
		return true
	}
	p, err := s.PollStates(bg, &trackerv1.PollStatesRequest{Target: f.target(nil), TicketRefs: refs})
	if err != nil || len(p.GetStates()) != 100 || p.GetError().GetRetryAfterSeconds() != 17 || p.GetError().GetScope() != "tracker" || p.GetError().GetFatal() {
		t.Fatalf("%d states, %v %v", len(p.GetStates()), p.GetError(), err)
	}
}

func TestCheck(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		r, err := s.Check(bg, &trackerv1.CheckRequest{Target: f.target(nil)})
		ok(t, err, r.GetError())
		if want := map[bool]string{true: "acc-me", false: "rampart"}[f.cloud]; !r.GetOk() || r.GetAccountId() != want {
			t.Fatalf("%v", r)
		}
		other := map[bool]string{true: "datacenter", false: "cloud"}[f.cloud]
		f.projects["SEC"].Fields = append(f.projects["SEC"].Fields, map[string]any{"fieldId": "customfield_1", "name": "Root cause", "required": true})
		for _, c := range []struct {
			config map[string]any
			want   string
		}{
			{map[string]any{"deployment": other, "email": "rampart@example.com"}, "set spec.config.deployment to"},
			{map[string]any{"defaultProject": "NOPE"}, "project NOPE: There is no such project"},
			{map[string]any{"defaultProject": "PAY", "issueType": "Story"}, "It has no type Story. It has: Task"},
			{nil, "asks for fields that Rampart does not always send: Root cause"},
		} {
			r, err := s.Check(bg, &trackerv1.CheckRequest{Target: f.target(c.config)})
			if err != nil || r.GetOk() || !strings.Contains(r.GetError().GetMessage(), c.want) {
				t.Errorf("%v: %v %v", c.config, r, err)
			}
			if r.GetError().GetScope() != "tracker" || !r.GetError().GetFatal() {
				t.Errorf("%v: %v", c.config, r.GetError())
			}
		}
		r, err = s.Check(bg, &trackerv1.CheckRequest{Target: f.target(map[string]any{"customFields": map[string]any{"customfield_1": "unknown"}})})
		ok(t, err, r.GetError())
		r, err = s.Check(bg, &trackerv1.CheckRequest{Target: f.target(map[string]any{"defaultProject": nil})})
		ok(t, err, r.GetError())
	})
}

// A Jira that tells a stranger nothing is still checked, by signing in.
func TestCheckOfAClosedJira(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		f.answer = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(401)
				return true
			}
			return false
		}
		r, err := s.Check(bg, &trackerv1.CheckRequest{Target: f.target(nil)})
		ok(t, err, r.GetError())
	})
}

func TestCheckOfSomethingThatIsNotJira(t *testing.T) {
	for want, answer := range map[string]func(w http.ResponseWriter){
		"is not Jira":      func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{}`)) },
		"there is no Jira": func(w http.ResponseWriter) { w.WriteHeader(404) },
		"sends the request on to https://sso.example. Write": func(w http.ResponseWriter) {
			w.Header().Set("Location", "https://sso.example/login?x=1")
			w.WriteHeader(302)
		},
		"cannot be read":        func(w http.ResponseWriter) { _, _ = w.Write([]byte(`<html>`)) },
		"returned 502: no reas": func(w http.ResponseWriter) { w.WriteHeader(502); _, _ = w.Write([]byte(`<html>secret page</html>`)) },
	} {
		f, s := newFake(t, false), newServer()
		f.answer = func(w http.ResponseWriter, _ *http.Request) bool { answer(w); return true }
		r, err := s.Check(bg, &trackerv1.CheckRequest{Target: f.target(nil)})
		if err != nil || r.GetOk() || !strings.Contains(r.GetError().GetMessage(), want) || strings.Contains(r.GetError().GetMessage(), "secret") {
			t.Errorf("%s: %v %v", want, r, err)
		}
		if f.count("") != 1 {
			t.Errorf("%s: a redirect was followed: %v", want, f.calls)
		}
	}
}

func TestSettings(t *testing.T) {
	parse := func(config string, secrets map[string]string) (*target, error) {
		return parseTarget(&trackerv1.TargetContext{ConfigJson: []byte(config), Secrets: secrets})
	}
	tok := map[string]string{"credentials": "abc"}
	const id = "11111111-2222-3333-4444-555555555555"
	for _, c := range []struct {
		config, base, auth string
		secrets            map[string]string
		cloud, gateway     bool
	}{
		{`{"url":"https://acme.atlassian.net/jira/software/projects/SEC","email":"a@example.com"}`, "https://acme.atlassian.net", basic("a@example.com:abc"), tok, true, false},
		{`{"url":"https://acme.atlassian.net"}`, "https://acme.atlassian.net", basic("a@example.com:abc"), map[string]string{"token": "a@example.com:abc"}, true, false},
		{`{"url":"https://api.atlassian.com/ex/jira/` + id + `/"}`, "https://api.atlassian.com/ex/jira/" + id, "Bearer abc", tok, true, true},
		{`{"url":"https://api.atlassian.com/ex/jira/` + id + `","email":"a@example.com"}`, "https://api.atlassian.com/ex/jira/" + id, basic("a@example.com:abc"), tok, true, true},
		{`{"url":"https://jira.example.com/jira/"}`, "https://jira.example.com/jira", "Bearer abc", tok, false, false},
		{`{"url":"https://jira.example.com","email":"a@example.com"}`, "https://jira.example.com", "Bearer abc", tok, false, false},
		{`{"url":"https://tickets.example.com","deployment":"Cloud","email":"a@example.com"}`, "https://tickets.example.com", basic("a@example.com:abc"), tok, true, false},
	} {
		got, err := parse(c.config, c.secrets)
		if err != nil || got.base != c.base || got.auth != c.auth || got.cloud != c.cloud || got.gateway != c.gateway {
			t.Errorf("%s: %+v %v", c.config, got, err)
		}
	}
	for config, want := range map[string]string{
		``:                                       "spec.config.url",
		`{`:                                      "cannot be read",
		`{"url":"http://jira.example.com"}`:      "https address",
		`{"url":"https://u:p@jira.example.com"}`: "https address",
		`{"url":"https://jira.example.com?x=1"}`: "https address",
		`{"url":"https://api.atlassian.com"}`:    "Cloud ID",
		`{"url":"https://acme.atlassian.net"}`:   "set spec.config.email",
		`{"url":"https://acme.atlassian.net","deployment":"datacenter"}`:          "says datacenter",
		`{"url":"https://jira.example.com","deployment":"server"}`:                "cloud or datacenter",
		`{"url":"https://jira.example.com","defaultProject":"SEC AND 1=1"}`:       "key of a project",
		`{"url":"https://jira.example.com","labels":["two words"]}`:               "no spaces",
		`{"url":"https://acme.atlassian.net","email":"a@example.com\nX-Evil: 1"}`: "more than one line",
	} {
		if _, err := parse(config, tok); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", config, err)
		}
	}
	if _, err := parse(`{"url":"https://jira.example.com"}`, nil); err == nil || !strings.Contains(err.Error(), "token is required") {
		t.Error(err)
	}
}

func TestEveryCallRefusesABadConnection(t *testing.T) {
	s, bad := newServer(), &trackerv1.TargetContext{}
	a, _ := s.Check(bg, &trackerv1.CheckRequest{Target: bad})
	b, _ := s.CreateIssue(bg, &trackerv1.CreateIssueRequest{Target: bad})
	c, _ := s.FindIssueByLabel(bg, &trackerv1.FindIssueByLabelRequest{Target: bad})
	d, _ := s.Comment(bg, &trackerv1.CommentRequest{Target: bad})
	e, _ := s.Close(bg, &trackerv1.CloseRequest{Target: bad})
	f, _ := s.Reopen(bg, &trackerv1.ReopenRequest{Target: bad})
	g, _ := s.PollStates(bg, &trackerv1.PollStatesRequest{Target: bad})
	h, _ := s.Describe(bg, &trackerv1.DescribeRequest{Target: bad})
	i, _ := s.Lookup(bg, &trackerv1.LookupRequest{Target: bad})
	j, _ := s.Preview(bg, &trackerv1.PreviewRequest{Target: bad})
	k, _ := s.Show(bg, &trackerv1.ShowRequest{Target: bad})
	l, _ := s.Act(bg, &trackerv1.ActRequest{Target: bad})
	for n, e := range []*trackerv1.TrackerCallError{a.GetError(), b.GetError(), c.GetError(), d.GetError(), e.GetError(), f.GetError(), g.GetError(), h.GetError(), i.GetError(), j.GetError(), k.GetError(), l.GetError()} {
		if !e.GetFatal() || !strings.Contains(e.GetMessage(), "spec.config.url") {
			t.Errorf("call %d: %v", n, e)
		}
	}
}

func TestWhoseFaultARefusedTicketIs(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		create := func(config map[string]any, mapped map[string]string) *trackerv1.TrackerCallError {
			iss := finding()
			iss.Mapped = mapped
			r, err := s.CreateIssue(bg, &trackerv1.CreateIssueRequest{Target: f.target(config), Issue: iss})
			if err != nil {
				t.Fatal(err)
			}
			return r.GetError()
		}
		for _, c := range []struct {
			name   string
			config map[string]any
			mapped map[string]string
			scope  string
		}{
			{"the project of the connection is gone", map[string]any{"defaultProject": "GONE"}, nil, "tracker"},
			{"the type is unknown", map[string]any{"issueType": "Epic"}, nil, "tracker"},
			{"the project of a team is gone", nil, map[string]string{"team": "GONE"}, "ticket"},
			{"no project at all", map[string]any{"defaultProject": nil}, nil, ""},
			{"what was chosen is no key", nil, map[string]string{"team": `X" OR 1=1`}, "ticket"},
		} {
			if e := create(c.config, c.mapped); e.GetScope() != c.scope || !e.GetFatal() || e.GetHttpStatus() != 400 {
				t.Errorf("%s: %v", c.name, e)
			}
		}
		f.projects["SEC"].Fields = f.projects["SEC"].Fields[:4] // no description on the form
		if e := create(nil, nil); e.GetScope() != "ticket" || !strings.Contains(e.GetMessage(), "description") {
			t.Errorf("another field: %v", e)
		}
	})
}

// A person who may not be assigned, or a project without priorities, costs the ticket that field and not its life.
func TestWhatJiraRefusesIsLeftOut(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		p := f.projects["SEC"]
		p.Fields = slices.DeleteFunc(slices.Clone(p.Fields), func(x map[string]any) bool { return x["fieldId"] == "priority" || x["fieldId"] == "assignee" })
		iss := finding()
		iss.Mapped = map[string]string{"severity": "2"}
		r, err := s.CreateIssue(bg, &trackerv1.CreateIssueRequest{Target: f.target(nil), Issue: iss})
		ok(t, err, r.GetError())
		i := f.issues[0]
		if i.Fields["assignee"] != nil || i.Fields["priority"] != nil || !strings.Contains(asJSON(i.Fields["description"]), "Owner in Rampart: robin@example.com") {
			t.Fatalf("%v", i.Fields)
		}
		if n := f.count("POST /rest/api/3/issue") + f.count("POST /rest/api/2/issue"); n != 2 {
			t.Errorf("%d tries", n)
		}
	})
}

func way(id, name, category string, fields string) transition {
	x := transition{ID: id, Name: "to " + name, To: status{Name: name}}
	x.To.Category.Key = category
	if fields != "" {
		if err := json.Unmarshal([]byte(fields), &x.Fields); err != nil {
			panic(err)
		}
	}
	return x
}

func TestTheWayToDone(t *testing.T) {
	const needs = `{"customfield_1":{"name":"Root cause","required":true}}`
	for _, c := range []struct {
		name  string
		ways  []transition
		named string
		to    []string
		want  string
	}{
		{"a name that says repaired", []transition{way("1", "Cancelled", "done", ""), way("2", "Archived", "done", ""), way("3", "Resolved", "done", "")}, "", []string{"done"}, "3"},
		{"else one that does not say the opposite", []transition{way("1", "Won't Do", "done", ""), way("2", "Released", "done", "")}, "", []string{"done"}, "2"},
		{"else what is left", []transition{way("1", "Rejected", "done", ""), way("2", "Testing", "indeterminate", "")}, "", []string{"done"}, "1"},
		{"the status of the settings", []transition{way("1", "Done", "done", ""), way("2", "Verified", "done", "")}, "verified", []string{"done"}, "2"},
		{"the name of the way itself", []transition{way("1", "Done", "done", ""), way("2", "Verified", "done", "")}, "TO verified", []string{"done"}, "2"},
		{"a named status that is not done", []transition{way("1", "Closed", "indeterminate", ""), way("2", "Released", "done", "")}, "Closed", []string{"done"}, "2"},
		{"around a way that asks for something", []transition{way("1", "Done", "done", needs), way("2", "Released", "done", "")}, "", []string{"done"}, "2"},
		{"reopen to do first", []transition{way("1", "Doing", "indeterminate", ""), way("2", "Open", "new", ""), way("3", "Done", "done", "")}, "", []string{"new", "indeterminate"}, "2"},
		{"reopen in progress when there is no other", []transition{way("3", "Done", "done", ""), way("1", "Doing", "indeterminate", "")}, "", []string{"new", "indeterminate"}, "1"},
		{"none", []transition{way("1", "Doing", "indeterminate", "")}, "", []string{"done"}, ""},
	} {
		got, _ := choose(c.ways, c.named, c.to)
		if id := ""; got == nil && c.want != id || got != nil && got.ID != c.want {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
	if got, blocked := choose([]transition{way("1", "Done", "done", needs)}, "", []string{"done"}); got != nil || blocked == nil || blocked.asks()[0] != "Root cause" {
		t.Errorf("%v %v", got, blocked)
	}
}

func TestClosingFillsTheResolutionIn(t *testing.T) {
	const asks = `{"resolution":{"name":"Resolution","required":true,"allowedValues":[{"name":"Won't Fix"},{"name":"Duplicate"},{"name":"Fixed"},{"name":"Released"}]}}`
	both(t, func(t *testing.T, f *fake, s *server) {
		f.ways = []transition{way("31", "Done", "done", asks)}
		i := f.add(fakeIssue{Key: "SEC-1"})
		r, err := s.Close(bg, &trackerv1.CloseRequest{Target: f.target(nil), TicketRef: "SEC-1"})
		ok(t, err, r.GetError())
		if i.Status != "Done" || i.Resolution != "Fixed" {
			t.Fatalf("%+v", i)
		}
		i.Status = "To Do"
		r, err = s.Close(bg, &trackerv1.CloseRequest{Target: f.target(map[string]any{"closeResolution": "released"}), TicketRef: "SEC-1"})
		ok(t, err, r.GetError())
		if i.Resolution != "Released" {
			t.Fatalf("%+v", i)
		}
	})
	if got := resolution([]string{"Won't Do", "Cannot Reproduce", "Not a bug"}, ""); got != "" && got != "Cannot Reproduce" {
		t.Errorf("a repaired finding ended as %q", got)
	}
}

func TestTicketsThatCannotBeMoved(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		f.add(fakeIssue{Key: "SEC-1"})
		f.ways = []transition{way("1", "Doing", "indeterminate", "")}
		want := func(ref, msg string, code int32) {
			t.Helper()
			r, err := s.Close(bg, &trackerv1.CloseRequest{Target: f.target(nil), TicketRef: ref})
			if e := r.GetError(); err != nil || !strings.Contains(e.GetMessage(), msg) || e.GetScope() != "ticket" || !e.GetFatal() || e.GetHttpStatus() != code {
				t.Errorf("%s: %v %v", ref, r, err)
			}
		}
		want("SEC-1", `no way from "To Do" to a status that is done`, 400)
		f.ways = []transition{way("1", "Done", "done", `{"customfield_1":{"name":"Root cause","required":true}}`)}
		want("SEC-1", "asks for Root cause", 400)
		want("SEC-7", "returned 404", 404)
		want("../../user?x=", "not the key of a ticket", 400)
		f.issues[0].Status, f.ways = "Done", nil
		r, _ := s.Reopen(bg, &trackerv1.ReopenRequest{Target: f.target(nil), TicketRef: "SEC-1"})
		if !strings.Contains(r.GetError().GetMessage(), "a status that is open") {
			t.Errorf("%v", r)
		}
	})
}

func signed(secret, body string) map[string]string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return map[string]string{"x-hub-signature": "sha256=" + hex.EncodeToString(mac.Sum(nil)), "x-atlassian-webhook-identifier": "d-1"}
}

// The value that Atlassian gives in its documentation to test an implementation with.
func TestTheSignatureOfTheDocumentation(t *testing.T) {
	if got := signed("It's a Secret to Everybody", "Hello World!")["x-hub-signature"]; got != "sha256=a4771c39fbe90f317c7824e83ddef3caae9cb3d976c214ace1f2937e133263c9" {
		t.Fatal(got)
	}
}

func TestWebhook(t *testing.T) {
	cloud, dc := newFake(t, true).target(nil), newFake(t, false).target(nil)
	const user = `"user":{"accountId":"acc-1","name":"robin"}`
	update := func(status, category, resolution, field string) string {
		return `{"webhookEvent":"jira:issue_updated","issue_event_type_name":"issue_generic",` + user + `,"issue":{"key":"SEC-1","fields":{"status":{"name":"` + status + `","statusCategory":{"key":"` + category + `"}},"resolution":` + resolution +
			`}},"changelog":{"items":[{"field":"priority"},{"field":"` + field + `"}]}}`
	}
	const said = `"comment":{"body":"see [this|https://example.com]","author":{"accountId":"acc-2","name":"sam"}}`
	const about = `"issue":{"key":"SEC-1","fields":{}}`
	for _, c := range []struct {
		name         string
		target       *trackerv1.TargetContext
		body, action string
		resolution   string
		actor        string
		comment      string
	}{
		{"closed", cloud, update("Shipped", "done", `{"name":"Fixed"}`, "status"), "closed", "Fixed", "acc-1", ""},
		{"closed, without a resolution", dc, update("Closed", "done", "null", "status"), "closed", "", "robin", ""},
		{"opened again", cloud, update("Backlog", "new", "null", "status"), "reopened", "", "acc-1", ""},
		{"a name that means nothing", cloud, update("Done", "indeterminate", "null", "status"), "reopened", "", "acc-1", ""},
		{"it has somebody else", cloud, update("To Do", "new", "null", "assignee"), "read", "", "acc-1", ""},
		{"the reason was changed", dc, update("Done", "done", `{"name":"Won't Do"}`, "resolution"), "read", "", "robin", ""},
		{"deleted", dc, `{"webhookEvent":"jira:issue_deleted",` + user + `,` + about + `}`, "read", "", "robin", ""},
		{"moved to another project", cloud, `{"webhookEvent":"jira:issue_updated","issue_event_type_name":"issue_moved",` + user + `,"issue":{"key":"PAY-9","fields":{}},"changelog":{"items":[{"field":"project","fromString":"Security"},{"field":"Key","fromString":"SEC-1","toString":"PAY-9"}]}}`, "read", "", "acc-1", ""},
		{"moved, and its status with it", cloud, `{"webhookEvent":"jira:issue_updated",` + user + `,"issue":{"key":"PAY-9","fields":{"status":{"name":"Open","statusCategory":{"key":"new"}}}},"changelog":{"items":[{"field":"status"},{"field":"Key","fromString":"SEC-1","toString":"PAY-9"}]}}`, "reopened", "", "acc-1", ""},
		{"another field of a closed ticket", cloud, update("Done", "done", `{"name":"Fixed"}`, "summary"), "ignored", "", "", ""},
		{"a comment", cloud, `{"webhookEvent":"comment_created",` + about + `,` + said + `}`, "commented", "", "acc-2", "see [this|https://example.com]"},
		{"a comment of Data Center", dc, `{"webhookEvent":"jira:issue_updated","issue_event_type_name":"issue_commented",` + user + `,` + about + `,` + said + `}`, "commented", "", "sam", "see [this|https://example.com]"},
		{"the second message about it", dc, `{"webhookEvent":"comment_created",` + about + `,` + said + `}`, "ignored", "", "", ""},
		{"a new ticket", cloud, `{"webhookEvent":"jira:issue_created",` + about + `}`, "ignored", "", "", ""},
		{"no ticket", cloud, `{"webhookEvent":"project_created"}`, "ignored", "", "", ""},
		{"a key that is none", cloud, strings.Replace(update("Done", "done", "null", "status"), "SEC-1", "../x", 1), "ignored", "", "", ""},
		{"no JSON", cloud, `hello`, "ignored", "", "", ""},
	} {
		r, err := newServer().ParseWebhook(bg, &trackerv1.ParseWebhookRequest{Target: c.target, Headers: signed("s3cret", c.body), Body: []byte(c.body), WebhookSecret: "s3cret"})
		action := c.action
		if action == "read" { // the action says nothing, and Rampart reads the ticket
			action = "ignored"
		}
		if err != nil || !r.GetVerified() || r.GetEventAction() != action || r.GetResolution() != c.resolution || r.GetActorId() != c.actor || r.GetComment() != c.comment || r.GetDeliveryId() != "d-1" {
			t.Errorf("%s: %v %v", c.name, r, err)
		}
		if want := map[bool]string{true: "", false: "SEC-1"}[c.action == "ignored"]; r.GetExternalRef() != want {
			t.Errorf("%s: about %q", c.name, r.GetExternalRef())
		}
	}
}

func TestWebhooksThatProveNothing(t *testing.T) {
	f, body := newFake(t, true), `{"webhookEvent":"jira:issue_updated"}`
	for name, c := range map[string]struct {
		secret  string
		headers map[string]string
	}{
		"no secret in Rampart":    {"", signed("", body)},
		"no signature":            {"s", nil},
		"another secret":          {"s", signed("t", body)},
		"another body":            {"s", signed("s", body+" ")},
		"another way of counting": {"s", map[string]string{"x-hub-signature": "sha1=" + signed("s", body)["x-hub-signature"][7:]}},
		"the header of GitHub":    {"s", map[string]string{"x-hub-signature-256": signed("s", body)["x-hub-signature"]}},
	} {
		r, err := newServer().ParseWebhook(bg, &trackerv1.ParseWebhookRequest{Target: f.target(nil), Headers: c.headers, Body: []byte(body), WebhookSecret: c.secret})
		if err != nil || r.GetVerified() || r.GetRejectReason() == "" || r.GetEventAction() != "" {
			t.Errorf("%s: %v %v", name, r, err)
		}
	}
	h := signed("s", body)
	delete(h, "x-atlassian-webhook-identifier")
	read := func(b string) string {
		h := signed("s", b)
		delete(h, "x-atlassian-webhook-identifier")
		r, _ := newServer().ParseWebhook(bg, &trackerv1.ParseWebhookRequest{Target: f.target(nil), Headers: h, Body: []byte(b), WebhookSecret: "s"})
		return r.GetDeliveryId()
	}
	first, again, other := read(body), read(body), read(body+" ")
	if first == "" || first != again || first == other {
		t.Error("without a number of its own, a message is known by its content")
	}
}

func TestTheGatewayKnowsTheAddressOfTheSite(t *testing.T) {
	f, s := newFake(t, true), newServer()
	tg, err := parseTarget(f.target(nil))
	if err != nil {
		t.Fatal(err)
	}
	tg.gateway = true
	if got := link(s.jira.site(bg, tg), "SEC-1"); got != "https://jira.example.com/browse/SEC-1" {
		t.Error(got)
	}
	s.jira.site(bg, tg)
	if f.count("GET /rest/api/2/serverInfo") != 1 {
		t.Error("it was asked twice in a minute")
	}
	f.Close()
	if got := link(newServer().jira.site(bg, tg), "SEC-1"); got != "" {
		t.Errorf("a link that leads nowhere: %q", got)
	}
}

func TestMetadata(t *testing.T) {
	m, err := newServer().GetMetadata(bg, &trackerv1.GetMetadataRequest{})
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	if err != nil || m.GetProvider() != "jira" || json.Unmarshal([]byte(m.GetConfigSchemaJson()), &schema) != nil || !slices.Contains(m.GetCapabilities(), "poll") {
		t.Fatal(m, err)
	}
	var known map[string]any
	_ = json.Unmarshal([]byte(asJSON(settings{})), &known)
	for k := range known {
		if schema.Properties[k] == nil {
			t.Errorf("the setting %s is not in the schema", k)
		}
	}
	if len(known) != len(schema.Properties) {
		t.Errorf("the schema names a setting that is not read: %v", schema.Properties)
	}
	if h, err := newServer().HealthCheck(bg, nil); err != nil || h.GetStatus() != trackerv1.HealthCheckResponse_SERVING {
		t.Error(h, err)
	}
}

func TestLoadConfig(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if c, err := loadConfig(env(nil)); err != nil || c.Listen != ":50051" {
		t.Error(c, err)
	}
	if c, err := loadConfig(env(map[string]string{"TRACKER_LISTEN": " :9 ", "TLS_CERT_FILE": "a", "TLS_KEY_FILE": "b"})); err != nil || c.Listen != ":9" || c.TLSKeyFile != "b" {
		t.Error(c, err)
	}
	if _, err := loadConfig(env(map[string]string{"TLS_CERT_FILE": "a"})); err == nil {
		t.Error("a certificate without its key was taken")
	}
}
