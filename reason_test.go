package main

import (
	"net/http"
	"strings"
	"testing"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

func TestReason(t *testing.T) {
	for _, c := range []struct{ resolution, status, want string }{
		{"Fixed", "Done", fixed}, {"Done", "Closed", fixed}, {"", "Done", fixed}, {"Done", "Released", fixed},
		{"Won't Do", "Done", wontDo}, {"Won’t  fix", "Closed", wontDo}, {"", "Won't Do", wontDo},
		{"Done", "Won't Do", wontDo}, // the workflow gives every closed ticket the resolution Done
		{"Duplicate", "Won't Do", duplicate}, {"False Positive", "Done", falsePositive}, {"Not affected", "Done", notAffected},
		{"Cannot Reproduce", "Done", other}, {"", "Released", other}, {"", "", other}, {"Not Fixed", "Closed", other}, {"Cancelled", "Cancelled", other},
	} {
		if got := (&target{}).reason(c.resolution, c.status); got != c.want {
			t.Errorf("%q in %q: %s, expected %s", c.resolution, c.status, got, c.want)
		}
	}
	// What the connection says comes first, the resolution before the status.
	own := &target{settings: settings{CloseReasons: map[string]string{"declined": wontDo, "done": other, "archived": falsePositive}}}
	for _, c := range []struct{ resolution, status, want string }{
		{"Declined", "Archived", wontDo}, {"", "ARCHIVED", falsePositive}, {"Done", "Won't Do", other}, {"Fixed", "Closed", fixed},
	} {
		if got := own.reason(c.resolution, c.status); got != c.want {
			t.Errorf("own names: %q in %q: %s, expected %s", c.resolution, c.status, got, c.want)
		}
	}
}

func TestCloseReasonsAreRead(t *testing.T) {
	f := newFake(t, true)
	tg, err := parseTarget(f.target(map[string]any{"closeReasons": map[string]string{" Won’t  Happen ": "wont_do"}}))
	if err != nil || tg.settings.CloseReasons["won't happen"] != wontDo {
		t.Fatal(tg, err)
	}
	if _, err := parseTarget(f.target(map[string]any{"closeReasons": map[string]string{"Rejected": "nonsense"}})); err == nil || !strings.Contains(err.Error(), "Rejected") || !strings.Contains(err.Error(), "false_positive") {
		t.Fatal(err)
	}
}

func moved(at, who string, fields ...string) change {
	c := change{Author: user{DisplayName: who}, Created: at}
	for _, f := range fields {
		c.Items = append(c.Items, struct {
			Field string `json:"field"`
		}{f})
	}
	return c
}

func TestPollSaysWhatPeopleDid(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		who := map[string]any{"accountId": "acc-1"}
		if !f.cloud {
			who = map[string]any{"name": "robin"}
		}
		f.add(fakeIssue{Key: "SEC-1", Fields: map[string]any{"assignee": who}})
		f.add(fakeIssue{Key: "SEC-2", Status: "In Progress"})
		f.add(fakeIssue{Key: "SEC-3", Status: "Won't Do", Resolution: "Done", History: []change{
			moved("2026-12-30T09:00:00.000+0000", "Sam B.", "status", "resolution"), // closed first
			moved("2026-12-30T10:00:00.000+0000", "Lee C.", "status"),               // opened again
			moved("2026-12-30T13:30:00.000+0200", "Robin A.", "resolution", "status"),
			moved("2026-12-30T12:00:00.000+0000", "Sam B.", "labels"), // something else, later
		}})
		f.add(fakeIssue{Key: "PAY-8", OldKey: "SEC-4", Status: "Done", History: []change{moved("2026-12-30T09:00:00.000+0000", "Sam B.", "status")}})
		p, err := s.PollStates(bg, &trackerv1.PollStatesRequest{Target: f.target(nil), TicketRefs: []string{"SEC-1", "SEC-2", "SEC-3", "SEC-4", "SEC-5"}})
		ok(t, err, p.GetError())
		x := p.GetStates()
		if len(x) != 5 {
			t.Fatal(x)
		}
		for n, want := range []struct{ category, reason, assignee, by, id, ref, url string }{
			{"todo", "", "Robin A.", "", "10001", "", "/browse/SEC-1"},
			{"doing", "", "", "", "10002", "", "/browse/SEC-2"},
			{"done", wontDo, "", "Robin A.", "10003", "", "/browse/SEC-3"},
			{"done", fixed, "", "Sam B.", "10004", "PAY-8", "/browse/PAY-8"},
		} {
			if g := x[n]; g.GetCategory() != want.category || g.GetReason() != want.reason || g.GetAssigneeName() != want.assignee || g.GetClosedByName() != want.by || g.GetPlatformId() != want.id ||
				g.GetCurrentRef() != want.ref || g.GetTicketUrl() != f.URL+want.url || g.GetMissing() {
				t.Errorf("%d: %v", n, g)
			}
		}
		if g := x[4]; !g.GetMissing() || g.GetClosed() || g.GetCategory() != "" || g.GetTicketRef() != "SEC-5" {
			t.Errorf("gone: %v", g)
		}
	})
}

// Who closed a ticket is a name to read. Without it, the rest still counts.
func TestPollWithoutTheHistory(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		f.add(fakeIssue{Key: "SEC-1", Status: "Done"})
		f.answer = func(w http.ResponseWriter, _ *http.Request) bool {
			if len(f.calls) < 2 {
				return false
			}
			w.WriteHeader(500)
			return true
		}
		p, err := s.PollStates(bg, &trackerv1.PollStatesRequest{Target: f.target(nil), TicketRefs: []string{"SEC-1"}})
		ok(t, err, p.GetError())
		if x := p.GetStates(); len(x) != 1 || x[0].GetReason() != fixed || x[0].GetClosedByName() != "" {
			t.Fatal(x)
		}
		// Tickets that are open need no history.
		f.answer, f.calls, f.issues[0].Status = nil, nil, "To Do"
		if _, err := s.PollStates(bg, &trackerv1.PollStatesRequest{Target: f.target(nil), TicketRefs: []string{"SEC-1"}}); err != nil || len(f.calls) != 1 {
			t.Fatal(f.calls, err)
		}
	})
}
