//go:build live

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// Rampart, this container and a real Jira work together here, as at a customer. scripts/jira.sh and scripts/rampart.sh started them.
// Rampart reads an open ticket every 15 minutes, so what a person does in Jira and is seen within three came by the webhook.

const (
	rampartAt  = "http://127.0.0.1:26080"
	hookSecret = "a secret for the hooks"
	soonEnough = 4 * time.Minute // a pass of the operator and two of the tickets, each every minute
)

type rampart struct {
	t    *testing.T
	http *http.Client
	csrf string
}

func (r *rampart) do(method, path, kind string, body io.Reader, out any) {
	r.t.Helper()
	req, err := http.NewRequestWithContext(soon(r.t), method, rampartAt+path, body)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Content-Type", kind)
	req.Header.Set("X-CSRF-Token", r.csrf)
	resp, err := r.http.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		r.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, cut(string(got), 600))
	}
	if out != nil {
		if err := json.Unmarshal(got, out); err != nil {
			r.t.Fatalf("%s %s: %v: %s", method, path, err, cut(string(got), 600))
		}
	}
}

func (r *rampart) get(path string, out any) {
	r.t.Helper()
	r.do("GET", path, "application/json", nil, out)
}

func signIn(t *testing.T) *rampart {
	t.Helper()
	password, err := os.ReadFile(os.Getenv("RAMPART_PASSWORD_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	r := &rampart{t: t, http: &http.Client{Jar: jar}}
	in, _ := json.Marshal(map[string]string{"username": "admin", "password": string(password)})
	r.do("POST", "/auth/local/login", "application/json", bytes.NewReader(in), nil)
	var s struct {
		CSRF string `json:"csrfToken"`
	}
	r.get("/auth/session", &s)
	r.csrf = s.CSRF
	return r
}

// scan uploads a report of the shop that has these faults and no others.
func (r *rampart) scan(faults ...string) {
	r.t.Helper()
	rules, results := []any{}, []any{}
	for _, f := range faults {
		rules = append(rules, map[string]any{"id": f, "shortDescription": map[string]string{"text": f}, "properties": map[string]string{"security-severity": "9.8"}})
		results = append(results, map[string]any{"ruleId": f, "level": "error", "message": map[string]string{"text": f},
			"locations": []any{map[string]any{"physicalLocation": map[string]any{"artifactLocation": map[string]string{"uri": "src/" + f + ".go"}, "region": map[string]any{"startLine": 7, "snippet": map[string]string{"text": f}}}}}})
	}
	report, _ := json.Marshal(map[string]any{"version": "2.1.0", "$schema": "https://json.schemastore.org/sarif-2.1.0.json",
		"runs": []any{map[string]any{"tool": map[string]any{"driver": map[string]any{"name": "semgrep", "rules": rules}}, "results": results}}})
	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	part, _ := w.CreateFormFile("file", "scan.sarif")
	_, _ = part.Write(report)
	for k, v := range map[string]string{"application": "shop", "repository": "https://git.example.com/acme/shop", "branch": "main", "format": "sarif"} {
		_ = w.WriteField(k, v)
	}
	_ = w.Close()
	r.do("POST", "/ingest/v1/reports", w.FormDataContentType(), &form, nil)
}

type itsFinding struct {
	ID, Title, State string
}

func (r *rampart) findings() map[string]itsFinding {
	r.t.Helper()
	var page struct {
		Items []struct{ Finding itsFinding }
	}
	r.get("/api/v1/findings?limit=50", &page)
	out := map[string]itsFinding{}
	for _, i := range page.Items {
		out[i.Finding.Title] = i.Finding
	}
	return out
}

type itsTicket struct {
	Ref        string `json:"external_ref"`
	URL        string `json:"url"`
	State      string `json:"state"`
	Seen       string `json:"seen"`
	SeenReason string `json:"seen_reason"`
	SeenBy     string `json:"seen_by"`
	Assignee   string `json:"assignee"`
	Answer     string `json:"answer"`
}

// ticket gives the ticket of a finding, and an empty one while it has none. Two are one too many.
func (r *rampart) ticket(title string) itsTicket {
	r.t.Helper()
	f, there := r.findings()[title]
	if !there {
		return itsTicket{}
	}
	var got struct{ Tickets []itsTicket }
	r.get("/api/v1/findings/"+f.ID+"/tickets", &got)
	if len(got.Tickets) > 1 {
		r.t.Fatalf("%s has %d tickets: %+v", title, len(got.Tickets), got.Tickets)
	}
	if len(got.Tickets) == 0 {
		return itsTicket{}
	}
	return got.Tickets[0]
}

type itsState struct {
	Active bool
	Before int
	Health struct{ State string }
	Hook   string `json:"last_hook_at"`
}

// tracker gives how the connection does, and the path of its webhook.
func (r *rampart) tracker() (itsState, string) {
	r.t.Helper()
	var got struct {
		Items []struct {
			Name   string
			Status struct{ WebhookURL string }
		}
		States []struct {
			Connector string
			itsState
		}
	}
	r.get("/api/v1/ticket-trackers", &got)
	var s itsState
	for _, x := range got.States {
		if x.Connector == "jira" {
			s = x.itsState
		}
	}
	for _, x := range got.Items {
		if x.Name == "jira" {
			return s, x.Status.WebhookURL
		}
	}
	return s, ""
}

// apply gives the kind cluster of scripts/rampart.sh a resource, and no other cluster.
func apply(t *testing.T, resource map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(resource)
	c := exec.CommandContext(soon(t), "kubectl", "--context", "kind-rampart", "-n", "acme", "apply", "-f", "-")
	c.Stdin = bytes.NewReader(raw)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func secret(t *testing.T, token string) {
	t.Helper()
	apply(t, map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]string{"name": "jira"}, "stringData": map[string]string{"token": token, "webhook": hookSecret}})
}

type jiraIssue struct {
	Fields struct {
		Summary, Description string
		Labels               []string
		Status               struct {
			Category struct{ Key string } `json:"statusCategory"`
		}
		Resolution *struct{ Name string }
		Comment    struct{ Comments []struct{ Body string } }
	}
}

func inJira(t *testing.T, ref string) jiraIssue {
	t.Helper()
	var i jiraIssue
	if code := admin(t, "GET", "/rest/api/2/issue/"+ref, nil, &i); code != 200 {
		t.Fatalf("%s: %d", ref, code)
	}
	return i
}

func (i jiraIssue) done() bool { return i.Fields.Status.Category.Key == "done" }

// closeByHand does what a person does: says why, when there is a reason to say, and moves the ticket to a status that is done.
func closeByHand(t *testing.T, ref, resolution string) {
	t.Helper()
	if resolution != "" {
		if code := admin(t, "PUT", "/rest/api/2/issue/"+ref, map[string]any{"fields": map[string]any{"resolution": map[string]string{"name": resolution}}}, nil); code >= 300 {
			t.Fatalf("no resolution for %s: %d", ref, code)
		}
	}
	at := "/rest/api/2/issue/" + ref + "/transitions"
	var can struct {
		Transitions []struct {
			ID string
			To struct {
				Category struct{ Key string } `json:"statusCategory"`
			}
		}
	}
	admin(t, "GET", at, nil, &can)
	for _, x := range can.Transitions {
		if x.To.Category.Key == "done" {
			if code := admin(t, "POST", at, map[string]any{"transition": map[string]string{"id": x.ID}}, nil); code >= 300 {
				t.Fatalf("%s was not closed: %d", ref, code)
			}
			return
		}
	}
	t.Fatalf("%s cannot be closed: %+v", ref, can)
}

func countInJira(t *testing.T) int {
	t.Helper()
	var got struct{ Total int }
	admin(t, "GET", "/rest/api/2/search?maxResults=0&jql=project%3DSEC", nil, &got)
	return got.Total
}

func TestRampartWithJira(t *testing.T) {
	if code := admin(t, "POST", "/rest/api/2/project", map[string]any{"key": "SEC", "name": "Security", "projectTypeKey": "software", "lead": "admin"}, nil); code >= 300 {
		t.Fatalf("no project: %d", code)
	}
	addToScreens(t, "labels", "assignee", "resolution")
	var resolutions []struct{ Name string }
	admin(t, "GET", "/rest/api/2/resolution", nil, &resolutions)
	wont := slices.IndexFunc(resolutions, func(x struct{ Name string }) bool { return notFixed.MatchString(x.Name) })
	if wont < 0 {
		t.Fatalf("no resolution says that it was not fixed: %v", resolutions)
	}

	r := signIn(t)
	r.scan("old-fault")
	until(t, "the first report is read", 2*time.Minute, func() bool { return r.findings()["old-fault"].State == "open" })

	secret(t, adminToken(t))
	apply(t, map[string]any{"apiVersion": "rampart.aspm.dev/v1alpha1", "kind": "TicketTracker", "metadata": map[string]string{"name": "jira"}, "spec": map[string]any{
		"enabled": true, "trackerRef": map[string]string{"scope": "cluster", "name": "container"},
		"config":               map[string]string{"url": os.Getenv("LIVE_JIRA"), "defaultProject": "SEC", "deployment": "datacenter"},
		"credentialsSecretRef": map[string]string{"name": "jira", "key": "token"}, "webhookSecretRef": map[string]string{"name": "jira", "key": "webhook"},
		"ticketing": map[string]any{"onCritical": true, "minBand": "high"}, "twoWaySync": map[string]bool{"enabled": true}}})
	var hook string
	until(t, "Rampart uses the tracker", soonEnough, func() bool {
		var s itsState
		s, hook = r.tracker()
		return s.Active && s.Health.State == "working" && hook != ""
	})
	if s, _ := r.tracker(); s.Before != 1 {
		t.Errorf("%d findings are older than the tracker, not 1", s.Before)
	}
	if !strings.HasPrefix(hook, "http") {
		hook = rampartAt + hook
	}
	if code := admin(t, "POST", "/rest/jira-webhook/1.0/webhooks", map[string]any{"name": "rampart", "url": hook, "active": "true",
		"events": []string{"jira:issue_updated", "jira:issue_deleted"}, "configuration": map[string]string{"EXCLUDE_BODY": "false", "SECRET": hookSecret}}, nil); code >= 300 {
		t.Fatalf("no webhook: %d", code)
	}

	r.scan("old-fault", "fixed-later", "accepted", "said-done")
	refs := map[string]string{}
	for _, f := range []string{"fixed-later", "accepted", "said-done"} {
		until(t, f+" has a ticket", soonEnough, func() bool { refs[f] = r.ticket(f).Ref; return refs[f] != "" })
		i := inJira(t, refs[f])
		if i.done() || !strings.Contains(i.Fields.Summary, f) || !strings.Contains(i.Fields.Description, rampartAt) || !slices.Contains(i.Fields.Labels, "rampart") {
			t.Errorf("the ticket of %s in Jira: %+v", f, i)
		}
		if tk := r.ticket(f); tk.URL != os.Getenv("LIVE_JIRA")+"/browse/"+refs[f] {
			t.Errorf("the page of the finding links to %q", tk.URL)
		}
	}
	t.Logf("tickets %v", refs)
	if tk := r.ticket("old-fault"); tk.Ref != "" || countInJira(t) != 3 {
		t.Errorf("the old finding has %+v, and Jira has %d tickets", tk, countInJira(t))
	}

	// Jira gives every new ticket to the lead of the project, so it goes to somebody else here.
	if code := admin(t, "POST", "/rest/api/2/user", map[string]any{"name": "robin", "password": "robin", "emailAddress": "robin@example.com", "displayName": "Robin A.", "applicationKeys": []string{"jira-software"}}, nil); code >= 300 {
		t.Fatalf("no second person: %d", code)
	}
	if code := admin(t, "PUT", "/rest/api/2/issue/"+refs["said-done"]+"/assignee", map[string]string{"name": "robin"}, nil); code >= 300 {
		t.Fatalf("not assigned: %d", code)
	}
	until(t, "Rampart shows who has the ticket", soonEnough, func() bool { return r.ticket("said-done").Assignee == "Robin A." })
	if s, _ := r.tracker(); s.Hook == "" {
		t.Error("no message of Jira arrived")
	}

	closeByHand(t, refs["accepted"], resolutions[wont].Name)
	until(t, "the risk is accepted", soonEnough, func() bool { return r.findings()["accepted"].State == "risk_accepted" })
	if tk := r.ticket("accepted"); tk.Answer != "requested" || tk.Seen != "done" || tk.SeenBy == "" {
		t.Errorf("the ticket that was closed without a fix: %+v", tk)
	}

	closeByHand(t, refs["said-done"], "")
	until(t, "Rampart waits for a scan", soonEnough, func() bool { return r.ticket("said-done").Answer == "waiting" })
	r.scan("old-fault", "accepted", "said-done") // fixed-later is gone, said-done is not
	until(t, "the ticket of the fault that is gone is closed in Jira", soonEnough, func() bool { return inJira(t, refs["fixed-later"]).done() })
	until(t, "the ticket that was called done is open again in Jira", soonEnough, func() bool { return !inJira(t, refs["said-done"]).done() })
	if i := inJira(t, refs["said-done"]); !slices.ContainsFunc(i.Fields.Comment.Comments, func(c struct{ Body string }) bool { return strings.Contains(c.Body, "still reports") }) {
		t.Errorf("Jira does not say why it is open again: %+v", i.Fields.Comment)
	}
	if !inJira(t, refs["accepted"]).done() {
		t.Error("the ticket of the accepted risk was opened again")
	}

	r.scan("old-fault", "accepted", "said-done", "fixed-later")
	until(t, "the ticket of the fault that came back is open again", soonEnough, func() bool { return !inJira(t, refs["fixed-later"]).done() })

	// The operator reads a Secret every minute, so the first tickets after the change may still be opened with the old token.
	secret(t, "not-a-token")
	faults, waits := []string{"old-fault", "accepted", "said-done", "fixed-later"}, ""
	works := func() bool { s, _ := r.tracker(); return s.Health.State == "working" }
	for n := 1; works(); n++ {
		if n > 5 {
			t.Fatal("Rampart does not notice the wrong token")
		}
		waits = fmt.Sprintf("paused-%d", n)
		faults = append(faults, waits)
		r.scan(faults...)
		until(t, waits+" has a ticket, or the token is refused", soonEnough, func() bool { return r.ticket(waits).Ref != "" || !works() })
	}
	if tk := r.ticket(waits); tk.Ref != "" {
		t.Fatalf("%s got %+v with a wrong token", waits, tk)
	}
	secret(t, adminToken(t))
	until(t, "the ticket that waited is opened with the new token", 2*soonEnough, func() bool { return r.ticket(waits).Ref != "" })
	if !works() {
		t.Error("the tracker does not work after the new token")
	}
	if n := countInJira(t); n != len(faults)-1 { // all but the old one, each once
		t.Errorf("Jira has %d tickets for %v", n, faults)
	}
	for f, x := range r.findings() {
		t.Logf("%s: %s, ticket %+v", f, x.State, r.ticket(f))
	}
}
