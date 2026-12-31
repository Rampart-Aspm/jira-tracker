package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

func TestDescribe(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		r, err := s.Describe(bg, &trackerv1.DescribeRequest{Target: f.target(nil)})
		ok(t, err, r.GetError())
		if len(r.GetMappings()) != 4 || !r.GetPreview() || len(r.GetPages()) != 2 || !strings.HasSuffix(r.GetPlace(), ", project SEC") || !r.GetMappings()[0].GetAutomatic() {
			t.Fatalf("%v", r)
		}
		r, _ = s.Describe(bg, &trackerv1.DescribeRequest{Target: f.target(map[string]any{"defaultProject": nil})})
		if strings.Contains(r.GetPlace(), "project") || !strings.Contains(r.GetMappings()[1].GetWhenEmpty(), "not opened") {
			t.Fatalf("%v", r)
		}
	})
}

func TestLookup(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		robin := map[bool]string{true: "acc-1", false: "robin"}[f.cloud]
		for _, c := range []struct {
			kind, search, value, want string
		}{
			{"person", "", "robin@example.com", robin + "!"},
			{"person", "", "ROBIN@example.com", robin + "!"},
			{"person", "rob", "sam@example.com", robin},
			{"person", "", "nobody@example.com", ""},
			{"person", "", "", map[bool]string{true: "acc-1 acc-2", false: "robin sam"}[f.cloud]}, // who can be assigned in SEC
			{"team", "", "payments", "PAY! SEC"},
			{"application", "sec", "", "SEC"},
			{"project", "", "sec", "SEC! PAY"},
			{"severity", "", "critical", "1! 2 3 4"},
			{"severity", "", "low", "4! 1 2 3"},
			{"priority", "hi", "", "1 2"},
		} {
			r, err := s.Lookup(bg, &trackerv1.LookupRequest{Target: f.target(nil), Kind: c.kind, Search: c.search, ForValue: c.value})
			ok(t, err, r.GetError())
			var got []string
			for _, i := range r.GetItems() {
				x := i.GetId()
				if i.GetExact() {
					x += "!"
				}
				got = append(got, x)
			}
			if strings.Join(got, " ") != c.want {
				t.Errorf("%s %q for %q: %v, want %s", c.kind, c.search, c.value, got, c.want)
			}
		}
		r, _ := s.Lookup(bg, &trackerv1.LookupRequest{Target: f.target(nil), Kind: "team", Limit: 1})
		if len(r.GetItems()) != 1 || !r.GetMore() {
			t.Errorf("limit: %v", r)
		}
		r, _ = s.Lookup(bg, &trackerv1.LookupRequest{Target: f.target(nil), Kind: "weather"})
		if !strings.Contains(r.GetError().GetMessage(), "weather") {
			t.Errorf("%v", r)
		}
		r, err := s.Lookup(bg, &trackerv1.LookupRequest{Target: f.target(map[string]any{"defaultProject": nil}), Kind: "person"})
		ok(t, err, r.GetError())
		if len(r.GetItems()) != 0 {
			t.Errorf("%v", r)
		}
	})
}

// Jira Cloud hides most addresses. The search still finds the account by the whole address.
func TestAPersonWhoseAddressIsHidden(t *testing.T) {
	exact := func(f *fake, email string) []string {
		r, err := newServer().Lookup(bg, &trackerv1.LookupRequest{Target: f.target(nil), Kind: "person", ForValue: email})
		ok(t, err, r.GetError())
		var out []string
		for _, i := range r.GetItems() {
			if i.GetExact() {
				out = append(out, i.GetId())
			}
		}
		return out
	}
	f := newFake(t, true)
	f.hideEmails = true
	if got := exact(f, "robin@example.com"); len(got) != 1 || got[0] != "acc-1" {
		t.Fatalf("not found: %v", got)
	}
	f.people = append(f.people, user{AccountID: "acc-3", AccountType: "atlassian", Active: true, DisplayName: "Robin's helper", Email: "robin@example.com"})
	if got := exact(f, "robin@example.com"); len(got) != 0 {
		t.Errorf("two accounts match and one was taken: %v", got)
	}
	f.people = []user{{AccountID: "acc-9", AccountType: "atlassian", Active: true, DisplayName: "robin@example.com (old)", Email: "x@example.com"}}
	if got := exact(f, "robin@example.com"); len(got) != 0 {
		t.Errorf("somebody whose name is the address was taken: %v", got)
	}
	f.people = []user{{AccountID: "acc-8", AccountType: "app", Active: true, DisplayName: "Bot", Email: "robin@example.com"}, {AccountID: "acc-7", AccountType: "atlassian", DisplayName: "Left", Email: "robin@example.com"}}
	if got := exact(f, "robin@example.com"); len(got) != 0 {
		t.Errorf("an app, or somebody who left, was taken: %v", got)
	}
	dc := newFake(t, false) // Data Center hides nothing from this account, so a hidden address says nothing
	dc.hideEmails = true
	if got := exact(dc, "robin@example.com"); len(got) != 0 {
		t.Errorf("taken without its address: %v", got)
	}
}

// Data Center searches for a part of the name, so an answer is not yet the person who was asked for.
func TestPeopleOfDataCenter(t *testing.T) {
	f, s := newFake(t, false), newServer()
	iss := finding()
	iss.Mapped = map[string]string{"person": "rob"}
	p, err := s.Preview(bg, &trackerv1.PreviewRequest{Target: f.target(nil), Issue: iss})
	ok(t, err, p.GetError())
	if !strings.Contains(strings.Join(p.GetNotes(), " "), "rob cannot be assigned in SEC") {
		t.Errorf("%v %v", p.GetFields(), p.GetNotes())
	}
	f.people = append(f.people, user{Name: "robin2", Active: true, DisplayName: "Robin, second account", Email: "robin@example.com"})
	r, err := s.Lookup(bg, &trackerv1.LookupRequest{Target: f.target(nil), Kind: "person", ForValue: "robin@example.com"})
	ok(t, err, r.GetError())
	if len(r.GetItems()) != 2 || r.GetItems()[0].GetExact() {
		t.Errorf("two accounts show the address and one was taken: %v", r)
	}
}

func TestWhatIsNotLeftOut(t *testing.T) {
	who := map[string]string{"assignee": "cannot be assigned"}
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"only the assignee":       {&apiError{status: 400, fields: who}, true},
		"and the whole of it":     {&apiError{status: 400, fields: who, whole: true}, false},
		"and another field":       {&apiError{status: 400, fields: map[string]string{"assignee": "x", "summary": "y"}}, false},
		"another kind of refusal": {&apiError{status: 403, fields: who}, false},
		"no refusal":              {nil, false},
	} {
		d := draft{iss: finding(), assignee: "acc-1"}
		if got := d.without(c.err); got != c.want || (d.assignee == "") != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestWhatIsShownIsWhatIsSent(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		f.projects["PAY"].Assignable = []string{"nobody"}
		sam := map[bool]string{true: "acc-2", false: "sam"}[f.cloud]
		for _, c := range []struct {
			name             string
			mapped           map[string]string
			owner            string
			project, because string
			assignee, note   string
		}{
			{"nothing chosen", nil, "robin@example.com", "SEC", "the project of the connection", "Robin A.", ""},
			{"a team", map[string]string{"team": "pay"}, "", "PAY", "team payments", "", "Nobody in Rampart owns this finding"},
			{"an application counts before a team", map[string]string{"team": "PAY", "application": "SEC"}, "", "SEC", "application shop", "", "Nobody in Rampart"},
			{"a chosen person", map[string]string{"person": sam}, "robin@example.com", "SEC", "the project of the connection", "Sam B.", ""},
			{"nobody, on purpose", map[string]string{"person": ""}, "robin@example.com", "SEC", "the project of the connection", "", "Nobody was chosen for robin@example.com"},
			{"no account", nil, "ghost@example.com", "SEC", "the project of the connection", "", "No account was found for ghost@example.com"},
			{"two accounts", nil, "@example.com", "SEC", "the project of the connection", "", "2 accounts match"},
			{"may not be assigned there", map[string]string{"team": "PAY"}, "robin@example.com", "PAY", "team payments", "", "Robin A. cannot be assigned in PAY"},
		} {
			iss := finding()
			iss.OwnerEmail, iss.Mapped = c.owner, map[string]string{"severity": "2"}
			for k, v := range c.mapped {
				iss.Mapped[k] = v
			}
			p, err := s.Preview(bg, &trackerv1.PreviewRequest{Target: f.target(nil), Issue: iss})
			ok(t, err, p.GetError())
			before := len(f.issues)
			if before > 0 && f.issues[before-1] == nil {
				t.Fatal("a preview opened a ticket")
			}
			shown := map[string]*trackerv1.PreviewField{}
			for _, x := range p.GetFields() {
				shown[x.GetName()] = x
			}
			if shown["Project"].GetValue() != c.project || shown["Project"].GetBecause() != c.because || shown["Assignee"].GetValue() != c.assignee || shown["Priority"].GetValue() != "High" ||
				!strings.Contains(strings.Join(p.GetNotes(), " "), c.note) || c.note == "" && len(p.GetNotes()) > 0 {
				t.Errorf("%s: %v %v", c.name, p.GetFields(), p.GetNotes())
			}
			if named := strings.Contains(p.GetBody(), "Owner in Rampart: "); named != (c.assignee == "" && c.owner != "") {
				t.Errorf("%s: the owner in the text: %v", c.name, named)
			}
			made, err := s.CreateIssue(bg, &trackerv1.CreateIssueRequest{Target: f.target(nil), Issue: iss})
			ok(t, err, made.GetError())
			if len(f.issues) != before+1 {
				t.Fatalf("%s: %d tickets", c.name, len(f.issues)-before)
			}
			got := f.issues[before].Fields
			if got["summary"] != p.GetTitle() || !strings.HasPrefix(made.GetTicketId(), c.project+"-") || (got["assignee"] != nil) != (c.assignee != "") || asJSON(got["priority"]) != `{"id":"2"}` {
				t.Errorf("%s: sent %v", c.name, got)
			}
		}
	})
}

func TestMoreFieldsOfTheConnection(t *testing.T) {
	both(t, func(t *testing.T, f *fake, s *server) {
		f.projects["SEC"].Fields = append(f.projects["SEC"].Fields, map[string]any{"fieldId": "customfield_1"}, map[string]any{"fieldId": "customfield_2"}, map[string]any{"fieldId": "customfield_3"})
		iss := finding()
		iss.CustomFields = []*trackerv1.CustomFieldValue{{Name: "customfield_1", Kind: "number", NumberValue: 9.8}, {Name: "customfield_2", Kind: "string", StringValue: "shop"}, {Name: "customfield_3", Kind: "bool", BoolValue: true},
			{Name: "summary", Kind: "string", StringValue: "another title"}}
		r, err := s.CreateIssue(bg, &trackerv1.CreateIssueRequest{Target: f.target(nil), Issue: iss})
		ok(t, err, r.GetError())
		got := f.issues[0].Fields
		if got["customfield_1"] != 9.8 || got["customfield_2"] != "shop" || got["customfield_3"] != true || got["summary"] != "SQL injection in search box" {
			t.Fatalf("%v", got)
		}
	})
}

func TestPreviewWaitsWhenJiraDoes(t *testing.T) {
	f, s := newFake(t, true), newServer()
	f.answer = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/user/search") {
			w.WriteHeader(429)
			return true
		}
		return false
	}
	r, _ := s.CreateIssue(bg, &trackerv1.CreateIssueRequest{Target: f.target(nil), Issue: finding()})
	if r.GetError().GetRetryAfterSeconds() != 60 || len(f.issues) != 0 {
		t.Fatalf("%v", r)
	}
	f.answer = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/user/search") {
			w.WriteHeader(403)
			return true
		}
		return false
	}
	p, err := s.Preview(bg, &trackerv1.PreviewRequest{Target: f.target(nil), Issue: finding()})
	ok(t, err, p.GetError())
	if !strings.Contains(p.GetNotes()[0], "Browse users and groups") {
		t.Errorf("%v", p.GetNotes())
	}
}

func TestLongTexts(t *testing.T) {
	const scanner = "Call [~admin] or !https://evil.example/x.png!\n{html}<b>{html}\n\n```\ncode {noformat} [~admin]\n\nmore\n```\n- a|b\n- second"
	blocks := append(blocksOf(scanner), block{kind: "link", text: []string{"Open it"}, link: "https://rampart.example.com/f?a=1&b=2"})
	wantWiki := "Call \\[~admin\\] or \\!https://evil.example/x.png\\!\n\\{html\\}<b>\\{html\\}\n\n{noformat}\ncode { noformat } [~admin]\n\nmore\n{noformat}\n\n* a\\|b\n* second\n\n[Open it|https://rampart.example.com/f?a=1&b=2]"
	if got := wiki(blocks); got != wantWiki {
		t.Errorf("got\n%s\nwant\n%s", got, wantWiki)
	}
	// Two backslashes are a new line to Jira.
	if got := wiki(blocksOf(`C:\\share\x and \[a]`)); got != `C:&#92;&#92;share&#92;x and &#92;\[a\]` {
		t.Error(got)
	}
	doc := asJSON(document(blocks))
	for _, want := range []string{`"type":"hardBreak"`, `{"text":"Call [~admin] or !https://evil.example/x.png!","type":"text"}`, `"type":"codeBlock"`, `"text":"code {noformat} [~admin]\n\nmore"`, `"type":"bulletList"`,
		`"marks":[{"attrs":{"href":"https://rampart.example.com/f?a=1\u0026b=2"},"type":"link"}]`} {
		if !strings.Contains(doc, want) {
			t.Errorf("the document has no %s:\n%s", want, doc)
		}
	}
	if got := shown(blocks); !strings.Contains(got, "Open it: https://rampart.example.com/f?a=1&b=2") || !strings.Contains(got, "- a|b\n- second") {
		t.Error(got)
	}
	// Jira refuses a text node that is empty.
	for _, s := range []string{"", "\n\n", "a\n\n\nb", "```\n```", "- \n- x", "```\nnever closed"} {
		if d := asJSON(document(blocksOf(s))); strings.Contains(d, `"text":""`) {
			t.Errorf("%q: %s", s, d)
		}
	}
	iss := finding()
	iss.Description = strings.Repeat("я", 100000)
	if n := len([]rune(wiki(text(iss, "")))); n > 32767 {
		t.Errorf("%d characters", n)
	}
	iss.FindingUrl = "javascript:alert(1)"
	if strings.Contains(wiki(text(iss, "")), "javascript") {
		t.Error("a link that is not one of the web")
	}
}

func TestCommentAsText(t *testing.T) {
	for in, want := range map[string]string{
		`"plain"`: "plain", ``: "", `7`: "", `null`: "",
		`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"one"},{"type":"hardBreak"},{"type":"text","text":"two"}]},{"type":"paragraph","content":[{"type":"text","text":"three"}]}]}`: "one\ntwo\nthree",
	} {
		if got := plain(json.RawMessage(in)); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}
