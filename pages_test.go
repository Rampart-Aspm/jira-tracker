package main

import (
	"fmt"
	"strings"
	"testing"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

func rows(t *testing.T, r *trackerv1.ShowResponse, err error) map[string]string {
	t.Helper()
	ok(t, err, r.GetError())
	out := map[string]string{}
	for _, row := range r.GetBlocks()[0].GetTable().GetRows() {
		var cells []string
		for _, c := range row.GetCells() {
			x := c.GetText()
			if c.GetTone() != "" {
				x += "(" + c.GetTone() + ")"
			}
			cells = append(cells, x)
		}
		out[row.GetId()] = strings.Join(cells, " | ") + " # " + strings.Join(row.GetActions(), " ")
	}
	return out
}

func TestPageOfProjects(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		f.projects["OPS"] = &fakeProject{Name: "Operations", Types: []string{"Incident"}}
		f.projects["OLD"] = &fakeProject{Name: "Old", Types: []string{"Task"}, Fields: f.projects["SEC"].Fields[:3]}
		f.projects["PAY"].Fields = f.projects["PAY"].Fields[:5]
		r, err := s.Show(bg, &trackerv1.ShowRequest{Target: f.target(nil), Page: "projects", Places: []string{"PAY", "sec", "OPS", "GONE", "OLD", "not a key"}})
		got := rows(t, r, err)
		for key, want := range map[string]string{
			"SEC":  "SEC | Can be opened(good) | Set | Set # ",
			"PAY":  "PAY | Can be opened(good) | Not in this project, left out(warning) | Not in this project, left out(warning) # ",
			"OPS":  "OPS | It has no type Task. It has: Incident(bad) |  |  # ",
			"GONE": "GONE | There is no such project, or this token may not open tickets in it(bad) |  |  # ",
			"OLD":  "OLD | Labels is not a field of a new ticket here, and Rampart finds its tickets by them. A Jira administrator adds Labels to the screens of the project(bad) |  |  # ",
		} {
			if got[key] != want {
				t.Errorf("%s: %q", key, got[key])
			}
		}
		if len(got) != 5 {
			t.Errorf("%v", got)
		}
		r, err = s.Show(bg, &trackerv1.ShowRequest{Target: f.target(map[string]any{"defaultProject": nil}), Page: "projects"})
		if len(rows(t, r, err)) != 0 || !strings.Contains(r.GetBlocks()[0].GetTable().GetEmpty(), "No project is chosen") {
			t.Errorf("%v", r)
		}
		r, _ = s.Show(bg, &trackerv1.ShowRequest{Target: f.target(nil), Page: "weather"})
		if r.GetError().GetHttpStatus() != 404 {
			t.Errorf("%v", r)
		}
		many := []string{}
		for n := range 30 {
			many = append(many, fmt.Sprintf("P%d", n))
		}
		r, err = s.Show(bg, &trackerv1.ShowRequest{Target: f.target(nil), Page: "projects", Places: many})
		if len(rows(t, r, err)) != maxProjects || !strings.Contains(r.GetBlocks()[0].GetText(), "first 20 of 31") {
			t.Errorf("%v", r.GetBlocks()[0].GetText())
		}
	})
}

func TestPageOfTickets(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		f.add(fakeIssue{Key: "SEC-1", Fields: map[string]any{"summary": "Of a finding", "assignee": map[string]any{"accountId": "acc-1", "name": "robin"}}})
		f.add(fakeIssue{Key: "SEC-2", Status: "In Progress", Fields: map[string]any{"summary": "By hand", "labels": []any{"rampart"}}})
		f.add(fakeIssue{Key: "SEC-3", Status: "Done"})
		f.add(fakeIssue{Key: "SEC-4", Fields: map[string]any{"labels": []any{"other"}}})
		f.add(fakeIssue{Key: "PAY-5"})
		r, err := s.Show(bg, &trackerv1.ShowRequest{Target: f.target(nil), Page: "tickets", Places: []string{"GONE"}})
		got := rows(t, r, err)
		if len(got) != 2 || got["SEC-1"] != "SEC-1 | Of a finding | To Do | Robin A. | 2026-12-29 04:05 UTC # comment assign follow start" || got["SEC-2"] != "SEC-2 | By hand | In Progress |  | 2026-12-29 04:05 UTC # comment assign follow close" {
			t.Errorf("%v", got)
		}
		if !strings.Contains(r.GetBlocks()[0].GetText(), "may not read them in GONE") || r.GetActions()[0].GetId() != "open" || len(r.GetActions()[0].GetFields()[0].GetChoices()) != 2 {
			t.Errorf("%v", r)
		}
		named := map[string]bool{}
		for _, a := range r.GetActions() {
			named[a.GetId()] = true
		}
		for _, a := range []string{"comment", "assign", "follow", "start", "close"} {
			if !named[a] {
				t.Errorf("a row has the button %s and the page does not", a)
			}
		}
	})
}

func TestButtons(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		sam := map[bool]string{true: "acc-2", false: "sam"}[f.cloud]
		one := f.add(fakeIssue{Key: "SEC-1"})
		hand := f.add(fakeIssue{Key: "SEC-2", Fields: map[string]any{"labels": []any{"rampart"}}})
		other := f.add(fakeIssue{Key: "SEC-3", Fields: map[string]any{"labels": []any{"other"}}})
		f.add(fakeIssue{Key: "PAY-4"})
		moved := f.add(fakeIssue{Key: "PAY-9", OldKey: "SEC-9"})
		act := func(action, row string, v map[string]string) *trackerv1.ActResponse {
			t.Helper()
			r, err := s.Act(bg, &trackerv1.ActRequest{Target: f.target(nil), Page: "tickets", Action: action, Row: row, Values: v})
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		for _, c := range []struct {
			action, row string
			v           map[string]string
			is          func() bool
		}{
			{"comment", "SEC-1", map[string]string{"text": "hello"}, func() bool { return strings.Contains(asJSON(one.Comments), "hello") }},
			{"assign", "SEC-1", map[string]string{"person": sam}, func() bool { return strings.Contains(asJSON(one.Fields["assignee"]), sam) }},
			{"assign", "SEC-1", nil, func() bool { return strings.HasSuffix(asJSON(one.Fields["assignee"]), ":null}") }},
			{"follow", "SEC-1", map[string]string{"person": sam}, func() bool { return len(one.Watchers) == 1 && one.Watchers[0] == sam }},
			{"start", "SEC-1", nil, func() bool { return one.Status == "In Progress" }},
			{"close", "SEC-2", nil, func() bool { return hand.Status == "Done" }},
			{"open", "", map[string]string{"project": "SEC", "title": " A \n title ", "text": "- x", "person": sam, "priority": "2"}, func() bool {
				i := f.issues[len(f.issues)-1]
				return i.Fields["summary"] == "A title" && asJSON(i.Fields["labels"]) == `["rampart"]` && strings.Contains(asJSON(i.Fields["assignee"]), sam) && asJSON(i.Fields["priority"]) == `{"id":"2"}`
			}},
		} {
			if r := act(c.action, c.row, c.v); r.GetError() != nil || r.GetMessage() == "" || !strings.HasPrefix(r.GetLink(), f.URL+"/browse/SEC-") || !c.is() {
				t.Errorf("%s: %v", c.action, r)
			}
		}
		n := len(f.issues)
		for _, c := range []struct {
			action, row, want string
			v                 map[string]string
		}{
			{"close", "SEC-1", "is the ticket of a finding", nil},
			{"comment", "SEC-3", "did not come from Rampart", map[string]string{"text": "x"}},
			{"comment", "PAY-4", "not of a project that is used", map[string]string{"text": "x"}},
			{"comment", "SEC-9", "did not come from Rampart", map[string]string{"text": "x"}},
			{"comment", "SEC-1/../../x", "not of a project that is used", map[string]string{"text": "x"}},
			{"comment", "SEC-1", "needs a text", map[string]string{"text": " "}},
			{"follow", "SEC-1", "choose a person", nil},
			{"explode", "SEC-1", "no action explode", nil},
			{"open", "", "choose one of the projects", map[string]string{"project": "PAY", "title": "x"}},
			{"open", "", "needs a title", map[string]string{"project": "SEC", "title": " "}},
			{"comment", "SEC-77", "returned 404", map[string]string{"text": "x"}},
		} {
			if r := act(c.action, c.row, c.v); !strings.Contains(r.GetError().GetMessage(), c.want) || !r.GetError().GetFatal() {
				t.Errorf("%s %s: %v", c.action, c.row, r)
			}
		}
		if len(f.issues) != n || len(other.Comments)+len(moved.Comments) != 0 || len(one.Comments) != 1 {
			t.Error("a refused button did something")
		}
		r, _ := s.Act(bg, &trackerv1.ActRequest{Target: f.target(nil), Page: "projects", Action: "open"})
		if !strings.Contains(r.GetError().GetMessage(), "has no actions") {
			t.Errorf("%v", r)
		}
	})
}
