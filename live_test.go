//go:build live

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

// These tests talk to the container at LIVE_ADDR, and it talks to a real Jira: the Data Center at LIVE_JIRA that scripts/jira.sh starts, and the two
// public sites of Atlassian.

func dial(t *testing.T) trackerv1.TrackerServiceClient {
	t.Helper()
	conn, err := grpc.NewClient(os.Getenv("LIVE_ADDR"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return trackerv1.NewTrackerServiceClient(conn)
}

func soon(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func until(t *testing.T, what string, most time.Duration, is func() bool) {
	t.Helper()
	for end := time.Now().Add(most); time.Now().Before(end); time.Sleep(2 * time.Second) {
		if is() {
			return
		}
	}
	t.Fatalf("not within %s: %s", most, what)
}

func connection(token string, config map[string]any) *trackerv1.TargetContext {
	raw, _ := json.Marshal(config)
	return &trackerv1.TargetContext{ConfigJson: raw, Secrets: map[string]string{"credentials": token}}
}

func TestSmoke(t *testing.T) {
	c := dial(t)
	h, err := c.HealthCheck(soon(t), &trackerv1.HealthCheckRequest{}, grpc.WaitForReady(true))
	if err != nil || h.GetStatus() != trackerv1.HealthCheckResponse_SERVING {
		t.Fatal(h, err)
	}
	m, err := c.GetMetadata(soon(t), &trackerv1.GetMetadataRequest{})
	if err != nil || m.GetProvider() != "jira" {
		t.Fatal(m, err)
	}
	// It reaches the real Jira, of both kinds, checks its certificate, and says what a token that is none means.
	for site, kind := range map[string]string{"https://ecosystem.atlassian.net": "cloud", "https://jira.atlassian.com": "datacenter"} {
		other := map[string]string{"cloud": "datacenter", "datacenter": "cloud"}[kind]
		r, err := c.Check(soon(t), &trackerv1.CheckRequest{Target: connection("not-a-token", map[string]any{"url": site, "email": "nobody@example.com"})})
		if err != nil || r.GetOk() || r.GetError().GetHttpStatus() != 401 || r.GetError().GetScope() != "tracker" {
			t.Errorf("%s: %v %v", site, r, err)
		}
		// Such a token must not make a ticket that is there look deleted.
		p, err := c.PollStates(soon(t), &trackerv1.PollStatesRequest{Target: connection("not-a-token", map[string]any{"url": site, "email": "nobody@example.com"}), TicketRefs: []string{"AC-1"}})
		if err != nil || len(p.GetStates()) != 0 || p.GetError().GetHttpStatus() != 401 {
			t.Errorf("%s: %v %v", site, p, err)
		}
		if kind == "cloud" {
			continue // its address says what it is
		}
		r, err = c.Check(soon(t), &trackerv1.CheckRequest{Target: connection("not-a-token", map[string]any{"url": site, "email": "nobody@example.com", "deployment": other})})
		if err != nil || !strings.Contains(r.GetError().GetMessage(), "set spec.config.deployment to "+kind) {
			t.Errorf("%s: %v %v", site, r, err)
		}
	}
	t.Logf("version %s", m.GetVersion())
}

func adminToken(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(os.Getenv("LIVE_JIRA_TOKEN_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// admin calls Jira as its administrator, for what the tracker itself never does.
func admin(t *testing.T, method, path string, body, out any) int {
	t.Helper()
	code, got := call(t, method, path, body, out)
	if code >= 300 {
		t.Logf("%s %s: %d %s", method, path, code, cut(got, 600))
	}
	return code
}

func quietly(t *testing.T, method, path string, body, out any) int {
	t.Helper()
	code, _ := call(t, method, path, body, out)
	return code
}

func call(t *testing.T, method, path string, body, out any) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(soon(t), method, os.Getenv("LIVE_JIRA")+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+adminToken(t))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atlassian-Token", "no-check")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 300 && out != nil {
		if err := json.Unmarshal(got, out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, got)
		}
	}
	return resp.StatusCode, string(got)
}

// addToScreens puts fields on every screen, as an administrator does by hand. Jira names no list of the screens, so their ids are tried.
func addToScreens(t *testing.T, fields ...string) {
	t.Helper()
	done := 0
	for _, from := range []int{1, 10000} {
		for id := from; id < from+30; id++ {
			at := fmt.Sprintf("/rest/api/2/screens/%d/tabs", id)
			var tabs []struct{ ID int }
			if quietly(t, "GET", at, nil, &tabs) >= 300 || len(tabs) == 0 {
				continue
			}
			for _, f := range fields { // 400 when it is there already
				if quietly(t, "POST", fmt.Sprintf("%s/%d/fields", at, tabs[0].ID), map[string]string{"fieldId": f}, nil) < 300 {
					done++
				}
			}
		}
	}
	t.Logf("%d fields were added to screens", done)
}

func TestLiveTicket(t *testing.T) {
	c := dial(t)
	must := func(code int) {
		t.Helper()
		if code >= 300 {
			t.Fatalf("setting Jira up: %d", code)
		}
	}
	// Two projects: a plain one, whose workflow closes a ticket without a resolution, and a board, whose workflow gives one.
	must(admin(t, "POST", "/rest/api/2/project", map[string]any{"key": "SEC", "name": "Security", "projectTypeKey": "software", "lead": "admin"}, nil))
	must(admin(t, "POST", "/rest/api/2/project", map[string]any{"key": "PAY", "name": "Payments", "projectTypeKey": "software", "projectTemplateKey": "com.pyxis.greenhopper.jira:gh-kanban-template", "lead": "admin"}, nil))
	must(admin(t, "POST", "/rest/api/2/user", map[string]any{"name": "robin", "password": "robin", "emailAddress": "robin@example.com", "displayName": "Robin A.", "applicationKeys": []string{"jira-software"}}, nil))

	target := connection(adminToken(t), map[string]any{"url": os.Getenv("LIVE_JIRA"), "defaultProject": "SEC"})
	// A project that is made without a template gets screens of its own, and they have neither Labels nor Assignee. The check says so before a
	// ticket is lost by it.
	chk, err := c.Check(soon(t), &trackerv1.CheckRequest{Target: target})
	if err != nil || chk.GetOk() || !strings.Contains(chk.GetError().GetMessage(), "adds Labels to the screens") {
		t.Errorf("a project without Labels: %v %v", chk, err)
	}
	addToScreens(t, "labels", "assignee")
	chk, err = c.Check(soon(t), &trackerv1.CheckRequest{Target: target})
	ok(t, err, chk.GetError())
	if chk.GetAccountId() != "admin" {
		t.Errorf("account %q", chk.GetAccountId())
	}

	messages := listen(t)

	look := func(kind, search, value string) []*trackerv1.LookupItem {
		t.Helper()
		r, err := c.Lookup(soon(t), &trackerv1.LookupRequest{Target: target, Kind: kind, Search: search, ForValue: value})
		ok(t, err, r.GetError())
		return r.GetItems()
	}
	if x := look("person", "", "robin@example.com"); len(x) != 1 || x[0].GetId() != "robin" || !x[0].GetExact() {
		t.Errorf("person %v", x)
	}
	if x := look("person", "", ""); len(x) < 2 {
		t.Errorf("people who can be assigned %v", x)
	}
	if x := look("team", "", "payments"); len(x) != 2 || x[0].GetId() != "PAY" || !x[0].GetExact() {
		t.Errorf("team %v", x)
	}
	high := look("severity", "", "high")
	if len(high) == 0 || !high[0].GetExact() {
		t.Fatalf("priorities %v", high)
	}

	for _, project := range []string{"SEC", "PAY"} {
		t.Run(project, func(t *testing.T) {
			id := "rampart-f-live-" + strings.ToLower(project)
			iss := finding()
			iss.IdempotencyLabel = id
			iss.Description += "\n\nMarks that must stay a text: [~admin] {html} !x.png! a|b \\ *"
			iss.Mapped = map[string]string{"team": project, "severity": high[0].GetId()}
			pre, err := c.Preview(soon(t), &trackerv1.PreviewRequest{Target: target, Issue: iss})
			ok(t, err, pre.GetError())
			if len(pre.GetNotes()) != 0 {
				t.Errorf("notes %v", pre.GetNotes())
			}
			made, err := c.CreateIssue(soon(t), &trackerv1.CreateIssueRequest{Target: target, Issue: iss})
			ok(t, err, made.GetError())
			ref := made.GetTicketId()
			if !strings.HasPrefix(ref, project+"-") || made.GetTicketUrl() != os.Getenv("LIVE_JIRA")+"/browse/"+ref {
				t.Fatalf("%v", made)
			}
			var got struct {
				Fields struct {
					Summary  string                `json:"summary"`
					Labels   []string              `json:"labels"`
					Assignee struct{ Name string } `json:"assignee"`
					Priority struct{ ID string }   `json:"priority"`
				} `json:"fields"`
				Rendered struct {
					Description string `json:"description"`
				} `json:"renderedFields"`
			}
			admin(t, "GET", "/rest/api/2/issue/"+ref+"?expand=renderedFields", nil, &got)
			if f := got.Fields; f.Summary != pre.GetTitle() || f.Assignee.Name != "robin" || f.Priority.ID != high[0].GetId() || !slices.Contains(f.Labels, id) || !slices.Contains(f.Labels, "rampart") {
				t.Errorf("ticket %+v", f)
			}
			drawn := html.UnescapeString(got.Rendered.Description)
			for _, want := range []string{`[~admin] {html} !x.png! a|b \ *`, "select *", "<li>one</li>", `href="https://rampart.example.com/findings?sel=1"`} {
				if !strings.Contains(drawn, want) {
					t.Errorf("the text has no %q as a person sees it:\n%s", want, got.Rendered.Description)
				}
			}
			if strings.Contains(drawn, "user-hover") || strings.Contains(drawn, "<img") {
				t.Errorf("a mark of the scanner was read:\n%s", drawn)
			}

			until(t, "the ticket is found again", time.Minute, func() bool {
				r, err := c.FindIssueByLabel(soon(t), &trackerv1.FindIssueByLabelRequest{Target: target, Label: id})
				ok(t, err, r.GetError())
				return r.GetFound() && r.GetTicketId() == ref && r.GetTicketUrl() == made.GetTicketUrl()
			})
			com, err := c.Comment(soon(t), &trackerv1.CommentRequest{Target: target, TicketRef: ref, Body: "A comment of the live test."})
			ok(t, err, com.GetError())
			state := func() *trackerv1.PolledTicketState {
				t.Helper()
				r, err := c.PollStates(soon(t), &trackerv1.PollStatesRequest{Target: target, TicketRefs: []string{ref, project + "-999"}})
				ok(t, err, r.GetError())
				if !r.GetStates()[1].GetMissing() {
					t.Errorf("a ticket that is not there: %v", r.GetStates()[1])
				}
				return r.GetStates()[0]
			}
			if s := state(); s.GetClosed() || s.GetUpdatedAtRfc3339() == "" || s.GetCategory() != "todo" || s.GetAssigneeName() != "Robin A." || s.GetPlatformId() == "" || s.GetTicketUrl() != made.GetTicketUrl() {
				t.Errorf("open: %v", s)
			}

			for _, text := range []string{ref, strings.ToLower(ref), made.GetTicketUrl()} {
				r, err := c.FindTicket(soon(t), &trackerv1.FindTicketRequest{Target: target, Text: text, Places: []string{project}})
				ok(t, err, r.GetError())
				if !r.GetFound() || r.GetTicketId() != ref || r.GetTicketUrl() != made.GetTicketUrl() || r.GetTitle() != pre.GetTitle() {
					t.Errorf("%s: %v", text, r)
				}
			}
			if r, err := c.FindTicket(soon(t), &trackerv1.FindTicketRequest{Target: target, Text: project + "-999", Places: []string{project}}); err != nil || r.GetError() != nil || r.GetFound() || r.GetReason() != "" {
				t.Errorf("a ticket that is not there: %v %v", r, err)
			}
			for _, to := range []struct{ email, name string }{{"", ""}, {"nobody@example.com", ""}, {"robin@example.com", "Robin A."}} {
				r, err := c.Assign(soon(t), &trackerv1.AssignRequest{Target: target, TicketRef: ref, Email: to.email})
				ok(t, err, r.GetError())
				if known := to.email != "nobody@example.com"; r.GetAssigned() != known || r.GetAssigneeName() != to.name || known == (r.GetReason() != "") {
					t.Errorf("given to %q: %v", to.email, r)
				}
				if s := state(); s.GetAssigneeName() != to.name {
					t.Errorf("given to %q, and %q has it", to.email, s.GetAssigneeName())
				}
			}

			page := func() *trackerv1.PageRow {
				r, err := c.Show(soon(t), &trackerv1.ShowRequest{Target: target, Page: "tickets", Places: []string{"PAY"}})
				ok(t, err, r.GetError())
				for _, row := range r.GetBlocks()[0].GetTable().GetRows() {
					if row.GetId() == ref {
						return row
					}
				}
				return nil
			}
			until(t, "the ticket is on the page Tickets", time.Minute, func() bool { return page() != nil })
			if row := page(); slices.Contains(row.GetActions(), "close") || row.GetCells()[3].GetText() != "Robin A." {
				t.Errorf("row %v", row)
			}
			press := func(action, row string, v map[string]string) *trackerv1.ActResponse {
				t.Helper()
				r, err := c.Act(soon(t), &trackerv1.ActRequest{Target: target, Page: "tickets", Places: []string{"PAY"}, Action: action, Row: row, Values: v})
				ok(t, err, r.GetError())
				return r
			}
			press("follow", ref, map[string]string{"person": "robin"})
			press("assign", ref, nil)
			press("assign", ref, map[string]string{"person": "admin"})
			press("start", ref, nil)
			if s := state(); s.GetClosed() || s.GetCategory() != "doing" {
				t.Errorf("started: %v", s)
			}

			shut, err := c.Close(soon(t), &trackerv1.CloseRequest{Target: target, TicketRef: ref})
			ok(t, err, shut.GetError())
			s := state()
			t.Logf("closed: %v", s)
			if !s.GetClosed() || (s.GetResolution() == "") != (project == "SEC") || notFixed.MatchString(s.GetResolution()) || s.GetCategory() != "done" || s.GetReason() != fixed || s.GetClosedByName() == "" {
				t.Errorf("closed: %v", s)
			}
			m := messages(t, ref, "closed")
			if m.GetActorId() != "admin" || m.GetResolution() != s.GetResolution() || m.GetDeliveryId() == "" {
				t.Errorf("the message about it: %v", m)
			}
			again, err := c.Reopen(soon(t), &trackerv1.ReopenRequest{Target: target, TicketRef: ref})
			ok(t, err, again.GetError())
			if s := state(); s.GetClosed() {
				t.Errorf("reopened: %v", s)
			}
			messages(t, ref, "reopened")
			if m := messages(t, ref, "commented"); !strings.Contains(m.GetComment(), "A comment of the live test.") {
				t.Errorf("comment %v", m)
			}

			hand := press("open", "", map[string]string{"project": project, "title": "By hand", "text": "- one", "person": "robin"})
			key := hand.GetLink()[strings.LastIndex(hand.GetLink(), "/")+1:]
			press("close", key, nil)

			// Neither message says what to do, and both name the ticket, so that Rampart reads it. One for each project: they look the same.
			if project == "SEC" {
				must(admin(t, "PUT", "/rest/api/2/issue/"+ref+"/assignee", map[string]string{"name": "admin"}, nil))
				messages(t, ref, "ignored")
			}
			must(admin(t, "DELETE", "/rest/api/2/issue/"+ref, nil, nil))
			if project == "PAY" {
				messages(t, ref, "ignored")
			}
			if s := state(); !s.GetMissing() {
				t.Errorf("deleted: %v", s)
			}
		})
	}
}

// listen registers a webhook with a secret, and gives a function that waits for a message about a ticket, as the container reads it.
func listen(t *testing.T) func(t *testing.T, ref, action string) *trackerv1.ParseWebhookResponse {
	const secret = "a secret for the live test"
	type message struct {
		headers map[string]string
		body    []byte
	}
	got := make(chan message, 200)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		m := message{headers: map[string]string{}}
		m.body, _ = io.ReadAll(r.Body)
		for k := range r.Header {
			m.headers[strings.ToLower(k)] = r.Header.Get(k)
		}
		got <- m
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	code := admin(t, "POST", "/rest/jira-webhook/1.0/webhooks", map[string]any{"name": "rampart", "url": fmt.Sprintf("http://%s/hook", l.Addr()), "active": "true",
		"events": []string{"jira:issue_created", "jira:issue_updated", "jira:issue_deleted", "comment_created"}, "configuration": map[string]string{"EXCLUDE_BODY": "false", "SECRET": secret}}, nil)
	if code >= 300 {
		t.Fatalf("no webhook: %d", code)
	}
	c := dial(t)
	var read []*trackerv1.ParseWebhookResponse
	return func(t *testing.T, ref, action string) *trackerv1.ParseWebhookResponse {
		t.Helper()
		end := time.After(time.Minute)
		for {
			for _, r := range read {
				if r.GetExternalRef() == ref && r.GetEventAction() == action {
					return r
				}
			}
			select {
			case m := <-got:
				r, err := c.ParseWebhook(soon(t), &trackerv1.ParseWebhookRequest{Target: connection("x", map[string]any{"url": os.Getenv("LIVE_JIRA")}), Headers: m.headers, Body: m.body, WebhookSecret: secret})
				if err != nil {
					t.Fatal(err)
				}
				if !r.GetVerified() {
					t.Errorf("a message of Jira was refused: %s; its headers: %v", r.GetRejectReason(), m.headers)
				}
				read = append(read, r)
			case <-end:
				t.Fatalf("no message that %s was %s. There were %v", ref, action, read)
			}
		}
	}
}
