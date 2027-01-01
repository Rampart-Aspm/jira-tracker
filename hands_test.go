package main

import (
	"net/http"
	"strings"
	"testing"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

func eachJira(t *testing.T, run func(t *testing.T, f *fake)) {
	for name, cloud := range map[string]bool{"Cloud": true, "Data Center": false} {
		t.Run(name, func(t *testing.T) { run(t, newFake(t, cloud)) })
	}
}

func TestFindingATicketThatSomebodyOpened(t *testing.T) {
	eachJira(t, func(t *testing.T, f *fake) {
		s := newServer()
		f.projects["OPS"] = f.projects["PAY"]
		for _, i := range []fakeIssue{{Key: "SEC-7"}, {Key: "PAY-2"}, {Key: "OPS-1"}, {Key: "PAY-9", OldKey: "SEC-8"}, {Key: "OPS-9", OldKey: "SEC-9"}} {
			i.Fields = map[string]any{"summary": "Old work"}
			f.add(i)
		}
		find := func(text string) *trackerv1.FindTicketResponse {
			t.Helper()
			res, err := s.FindTicket(bg, &trackerv1.FindTicketRequest{Target: f.target(nil), Text: text, Places: []string{"pay"}})
			if err != nil {
				t.Fatal(err)
			}
			return res
		}
		for text, want := range map[string]string{
			"SEC-7": "SEC-7", " sec-7 ": "SEC-7", "7": "SEC-7", "PAY-2": "PAY-2", "SEC-8": "PAY-9",
			f.URL + "/browse/SEC-7": "SEC-7", f.URL + "/browse/SEC-7?focusedCommentId=1#c": "SEC-7", f.URL + "/browse/SEC-7/": "SEC-7",
			f.URL + "/jira/software/projects/SEC/boards/1?selectedIssue=PAY-2": "PAY-2",
			f.URL + "/projects/SEC/issues/SEC-7":                               "SEC-7",
		} {
			if res := find(text); !res.GetFound() || res.GetTicketId() != want || res.GetTitle() != "Old work" || res.GetTicketUrl() != f.URL+"/browse/"+want {
				t.Errorf("%q: %v", text, res)
			}
		}
		for text, why := range map[string]string{
			"SEC-99": "", "OPS-1": "OPS is not a project of this connection", f.URL + "/browse/OPS-1": "OPS is not a project", "SEC-9": "The ticket is OPS-9 now",
			"https://jira.else.example/browse/SEC-7": "not an address of", f.URL + "/projects/SEC": "no key", f.URL: "no key", "://": "not an address of",
			"": "Write the key", "SEC": "Write the key", "SEC-0": "Write the key", "acme/x#1": "Write the key", "SEC-7 or 1=1": "Write the key",
		} {
			before := f.count("GET /rest/api/" + map[bool]string{true: "3", false: "2"}[f.cloud] + "/issue/OPS")
			if res := find(text); res.GetFound() || res.GetError() != nil || !strings.Contains(res.GetReason(), why) || why == "" && res.GetReason() != "" {
				t.Errorf("%q: %v, expected %q", text, res, why)
			}
			if f.count("GET /rest/api/"+map[bool]string{true: "3", false: "2"}[f.cloud]+"/issue/OPS") != before {
				t.Errorf("%q: a ticket of another project was read", text)
			}
		}
		for _, code := range []int{401, 500} {
			f.answer = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(code); return true }
			if res := find("SEC-7"); res.GetFound() || res.GetError() == nil {
				t.Errorf("%d: %v", code, res)
			}
		}
		f.answer = nil
		if res, _ := s.FindTicket(bg, &trackerv1.FindTicketRequest{Target: f.target(map[string]any{"defaultProject": nil}), Text: "7"}); res.GetFound() || !strings.Contains(res.GetReason(), "Write the key") {
			t.Errorf("a number without a project: %v", res)
		}
		if res, err := s.FindTicket(bg, &trackerv1.FindTicketRequest{Text: "SEC-7"}); err != nil || res.GetError() == nil {
			t.Errorf("without settings: %v %v", res, err)
		}
	})
}

func TestGivingATicketToSomebody(t *testing.T) {
	eachJira(t, func(t *testing.T, f *fake) {
		s := newServer()
		robin, sam, field := "robin", "sam", "name"
		if f.cloud {
			robin, sam, field = "acc-1", "acc-2", "accountId"
		}
		i := f.add(fakeIssue{Key: "SEC-7"})
		give := func(ref, email, account string) *trackerv1.AssignResponse {
			t.Helper()
			res, err := s.Assign(bg, &trackerv1.AssignRequest{Target: f.target(nil), TicketRef: ref, Email: email, Account: account})
			if err != nil {
				t.Fatal(err)
			}
			return res
		}
		has := func() any {
			a, _ := i.Fields["assignee"].(map[string]any)
			return a[field]
		}
		for _, c := range []struct {
			email, account, name, why string
			want                      any
		}{
			{"robin@example.com", "", "Robin A.", "", robin},
			{"robin@example.com", sam, "Sam B.", "", sam}, // what was chosen on the screen counts first
			{"nobody@example.com", "", "", "No account was found for nobody@example.com.", sam},
			{"", "", "", "", nil},
			{"", robin, "Robin A.", "", robin},
		} {
			res := give("SEC-7", c.email, c.account)
			if res.GetError() != nil || res.GetAssigned() != (c.why == "") || res.GetReason() != c.why || res.GetAssigneeName() != c.name || has() != c.want {
				t.Errorf("%q %q: %v, and %v has it", c.email, c.account, res, has())
			}
		}
		f.projects["SEC"].Assignable = []string{robin}
		if res := give("SEC-7", "sam@example.com", ""); res.GetAssigned() || !strings.Contains(res.GetReason(), "cannot be assigned in SEC") || has() != robin {
			t.Errorf("may not have tickets there: %v, and %v has it", res, has())
		}
		if res := give("SEC-99", "robin@example.com", ""); res.GetError().GetHttpStatus() != 404 || res.GetError().GetScope() != "ticket" {
			t.Errorf("a ticket that is not there: %v", res)
		}
		if res := give("nonsense", "robin@example.com", ""); res.GetError().GetScope() != "ticket" {
			t.Errorf("no ticket: %v", res)
		}
		f.answer = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(500); return true }
		if res := give("SEC-7", "robin@example.com", ""); res.GetAssigned() || res.GetError() == nil {
			t.Errorf("Jira is down: %v", res)
		}
	})
}
