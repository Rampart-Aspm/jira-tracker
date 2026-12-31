package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

// fake is a small Jira, of the Cloud or of Data Center. It keeps tickets as Jira does and answers as its documentation says and as the public sites
// of Atlassian answered on 2026-12-31, so a test looks at what is there afterwards and not only at what was sent.
type fake struct {
	*httptest.Server
	t          *testing.T
	cloud      bool
	mu         sync.Mutex
	projects   map[string]*fakeProject
	people     []user
	hideEmails bool
	issues     []*fakeIssue
	ways       []transition                                      // out of every status
	workflow   map[string]fakeWay                                // status → category
	calls      []string                                          // "METHOD path"
	answer     func(w http.ResponseWriter, r *http.Request) bool // true: it has answered
}

type fakeWay struct{ category string }

type fakeProject struct {
	Name       string
	Types      []string
	Fields     []map[string]any
	Assignable []string // ids. nil: everybody
}

type fakeIssue struct {
	ID, Key, OldKey, Status, Resolution string
	Fields                              map[string]any
	Comments                            []any
	Watchers                            []string
	History                             []change // the oldest first
}

func newFake(t *testing.T, cloud bool) *fake {
	field := func(id, name string, required bool) map[string]any {
		return map[string]any{"fieldId": id, "name": name, "required": required, "hasDefaultValue": false}
	}
	std := []map[string]any{field("project", "Project", true), field("issuetype", "Issue Type", true), field("summary", "Summary", true), field("labels", "Labels", false),
		field("description", "Description", false), field("assignee", "Assignee", false), field("priority", "Priority", false), field("reporter", "Reporter", true)}
	f := &fake{t: t, cloud: cloud,
		projects: map[string]*fakeProject{"SEC": {Name: "Security", Types: []string{"Task", "Bug"}, Fields: std}, "PAY": {Name: "Payments", Types: []string{"Task"}, Fields: std}},
		people: []user{{AccountID: "acc-1", AccountType: "atlassian", Name: "robin", Active: true, DisplayName: "Robin A.", Email: "robin@example.com"},
			{AccountID: "acc-2", AccountType: "atlassian", Name: "sam", Active: true, DisplayName: "Sam B.", Email: "sam@example.com"}},
		workflow: map[string]fakeWay{"To Do": {"new"}, "In Progress": {"indeterminate"}, "Done": {"done"}, "Won't Do": {"done"}},
	}
	f.ways = []transition{f.way("9", "Won't Do"), f.way("11", "To Do"), f.way("21", "In Progress"), f.way("31", "Done")}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fake) way(id, to string) transition {
	x := transition{ID: id, Name: to, To: status{Name: to}}
	x.To.Category.Key = f.workflow[to].category
	return x
}

func (f *fake) target(config map[string]any) *trackerv1.TargetContext {
	c := map[string]any{"url": f.URL, "defaultProject": "SEC", "deployment": "datacenter"}
	if f.cloud {
		c["deployment"], c["email"] = "cloud", "rampart@example.com"
	}
	for k, v := range config {
		if c[k] = v; v == nil {
			delete(c, k)
		}
	}
	raw, _ := json.Marshal(c)
	return &trackerv1.TargetContext{ConfigJson: raw, Secrets: map[string]string{"credentials": "t0ken"}}
}

func (f *fake) count(prefix string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fake) add(i fakeIssue) *fakeIssue {
	if i.Status == "" {
		i.Status = "To Do"
	}
	if i.Fields == nil {
		i.Fields = map[string]any{}
	}
	if i.Fields["labels"] == nil {
		i.Fields["labels"] = []any{"rampart", "rampart-f1"}
	}
	f.issues = append(f.issues, &i)
	i.ID = strconv.Itoa(10000 + len(f.issues))
	return &i
}

// find knows a moved ticket by its old key too, as Jira does.
func (f *fake) find(key string) *fakeIssue {
	for _, i := range f.issues {
		if i.Key == key || i.OldKey == key {
			return i
		}
	}
	return nil
}

func (f *fake) json(i *fakeIssue, fields []string, history bool) map[string]any {
	if len(fields) == 0 && f.cloud {
		return map[string]any{"id": "1"} // the new search gives nothing else, not even the key
	}
	all := map[string]any{"updated": "2026-12-30T04:05:09.000+0200", "created": "2026-12-29T04:05:09.000+0000", "resolution": nil,
		"status": map[string]any{"name": i.Status, "statusCategory": map[string]any{"key": f.workflow[i.Status].category}}}
	if i.Resolution != "" {
		all["resolution"] = map[string]any{"name": i.Resolution}
	}
	for k, v := range i.Fields {
		all[k] = v
	}
	if a, ok := all["assignee"].(map[string]any); ok {
		for _, p := range f.people {
			if p.AccountID == a["accountId"] || p.Name == a["name"] {
				all["assignee"] = p
			}
		}
	}
	out := map[string]any{}
	for _, k := range fields {
		out[k] = all[k]
	}
	got := map[string]any{"id": i.ID, "key": i.Key, "fields": out}
	if history {
		h := slices.Clone(i.History)
		if f.cloud {
			slices.Reverse(h)
		}
		got["changelog"] = map[string]any{"histories": h}
	}
	return got
}

var (
	labelQuery   = regexp.MustCompile(`^labels = "([^"]+)" ORDER BY created DESC$`)
	projectQuery = regexp.MustCompile(`^project = "([A-Z]+)" AND labels = rampart AND statusCategory != Done ORDER BY created DESC$`)
	keyQuery     = regexp.MustCompile(`^key in \(([A-Z0-9,-]+)\)$`)
)

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	say := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	no := func(code int, fields map[string]string, msgs ...string) {
		if fields == nil {
			fields = map[string]string{}
		}
		say(code, map[string]any{"errorMessages": msgs, "errors": fields})
	}
	if f.answer != nil && f.answer(w, r) {
		return
	}
	version, want := "2", "Bearer t0ken"
	if f.cloud {
		version, want = "3", basic("rampart@example.com:t0ken")
	}
	signedIn := r.Header.Get("Authorization") == want
	if !signedIn { // Jira goes on, and answers as it answers a stranger
		if f.cloud {
			w.Header().Set("X-Seraph-LoginReason", "AUTHENTICATED_FAILED")
		} else {
			w.Header().Set("X-AUSERNAME", "anonymous")
		}
	}
	q := r.URL.Query()
	if r.URL.Path == "/rest/api/2/serverInfo" {
		kind := "Server"
		if f.cloud {
			kind = "Cloud"
		}
		say(200, map[string]any{"baseUrl": "https://jira.example.com", "deploymentType": kind, "version": "10.3.0"})
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/rest/api/"+version)
	if !ok {
		no(404, nil, "null for uri: "+r.URL.Path)
		return
	}
	names := func(v any) (out []string) {
		list, _ := v.([]any)
		for _, x := range list {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	issues := func(match func(*fakeIssue) bool, most int, fields []string) {
		out := []any{}
		for n := len(f.issues) - 1; n >= 0 && len(out) < most; n-- {
			if match(f.issues[n]) {
				out = append(out, f.json(f.issues[n], fields, slices.Contains(names(in["expand"]), "changelog")))
			}
		}
		say(200, map[string]any{"issues": out, "isLast": true})
	}
	switch {
	case path == "/myself":
		if !signedIn {
			no(401, nil)
			return
		}
		say(200, user{AccountID: "acc-me", Name: "rampart", DisplayName: "Rampart"})
	case path == "/user/search" || path == "/user/assignable/search":
		text := q.Get("query")
		if !f.cloud {
			text = q.Get("username")
		}
		p := f.projects[q.Get("project")]
		if path == "/user/search" && text == "" {
			no(400, nil, "a query is needed")
			return
		}
		if path == "/user/assignable/search" && p == nil {
			no(404, nil, "No project could be found with key '"+q.Get("project")+"'.")
			return
		}
		out := []user{}
		for _, u := range f.people {
			id := u.Name
			if f.cloud {
				id = u.AccountID
				u.Name = ""
			} else {
				u.AccountID, u.AccountType = "", ""
			}
			if p != nil && p.Assignable != nil && !slices.Contains(p.Assignable, id) || q.Get("accountId") != "" && q.Get("accountId") != id {
				continue
			}
			if strings.Contains(strings.ToLower(u.Name+" "+u.DisplayName+" "+u.Email), strings.ToLower(text)) {
				if f.hideEmails {
					u.Email = ""
				}
				out = append(out, u)
			}
		}
		say(200, out)
	case path == "/project/search" && f.cloud || path == "/project" && !f.cloud:
		out := []any{}
		for _, k := range slices.Sorted(keysOf(f.projects)) {
			if s := strings.ToLower(q.Get("query")); strings.Contains(strings.ToLower(k+" "+f.projects[k].Name), s) {
				out = append(out, map[string]any{"key": k, "name": f.projects[k].Name})
			}
		}
		if f.cloud {
			say(200, map[string]any{"values": out, "isLast": true})
			return
		}
		say(200, out)
	case path == "/priority/search" && f.cloud || path == "/priority" && !f.cloud:
		out := []any{map[string]string{"id": "1", "name": "Highest"}, map[string]string{"id": "2", "name": "High"}, map[string]string{"id": "3", "name": "Medium"}, map[string]string{"id": "4", "name": "Low"}}
		if f.cloud {
			say(200, map[string]any{"values": out, "isLast": true})
			return
		}
		say(200, out)
	case strings.HasPrefix(path, "/issue/createmeta/"):
		parts := strings.Split(strings.TrimPrefix(path, "/issue/createmeta/"), "/")
		p := f.projects[parts[0]]
		if p == nil {
			no(404, nil, "You cannot create issues in this project.")
			return
		}
		list, name := []any{}, "values"
		if len(parts) == 2 {
			for n, t := range p.Types {
				list = append(list, map[string]string{"id": strconv.Itoa(10000 + n), "name": t})
			}
			if f.cloud {
				name = "issueTypes"
			}
		} else {
			for _, x := range p.Fields {
				list = append(list, x)
			}
			if f.cloud {
				name = "fields"
			}
		}
		say(200, map[string]any{name: list})
	case path == "/search/jql" && f.cloud || path == "/search" && !f.cloud:
		jql, most, fields := fmt.Sprint(in["jql"]), int(in["maxResults"].(float64)), names(in["fields"])
		if m := labelQuery.FindStringSubmatch(jql); m != nil {
			issues(func(i *fakeIssue) bool { return slices.Contains(names(i.Fields["labels"]), m[1]) }, most, fields)
		} else if m := projectQuery.FindStringSubmatch(jql); m != nil {
			if f.projects[m[1]] == nil {
				no(400, nil, "The value '"+m[1]+"' does not exist for the field 'project'.")
				return
			}
			issues(func(i *fakeIssue) bool {
				return strings.HasPrefix(i.Key, m[1]+"-") && slices.Contains(names(i.Fields["labels"]), "rampart") && f.workflow[i.Status].category != "done"
			}, most, fields)
		} else if m := keyQuery.FindStringSubmatch(jql); m != nil && in["validateQuery"] == false {
			keys := strings.Split(m[1], ",")
			issues(func(i *fakeIssue) bool { return slices.Contains(keys, i.Key) || slices.Contains(keys, i.OldKey) }, most, fields)
		} else {
			no(400, nil, "Error in the JQL Query: "+jql)
		}
	case path == "/issue/bulkfetch" && f.cloud:
		keys := names(in["issueIdsOrKeys"])
		if len(keys) > 100 {
			no(400, nil, "too many")
			return
		}
		issues(func(i *fakeIssue) bool { return slices.Contains(keys, i.Key) || slices.Contains(keys, i.OldKey) }, 100, names(in["fields"]))
	case path == "/issue" && r.Method == http.MethodPost:
		f.create(in["fields"].(map[string]any), say, no)
	case strings.HasPrefix(path, "/issue/"):
		parts := strings.SplitN(strings.TrimPrefix(path, "/issue/"), "/", 2)
		i := f.find(parts[0])
		if i == nil {
			no(404, nil, "Issue does not exist or you do not have permission to see it.")
			return
		}
		sub := ""
		if len(parts) == 2 {
			sub = parts[1]
		}
		switch r.Method + " " + sub {
		case "GET ":
			say(200, f.json(i, strings.Split(q.Get("fields"), ","), false))
		case "GET transitions":
			say(200, map[string]any{"transitions": f.ways})
		case "POST transitions":
			id := in["transition"].(map[string]any)["id"]
			for _, x := range f.ways {
				if x.ID == id {
					i.Status, i.Resolution = x.To.Name, ""
					if fields, ok := in["fields"].(map[string]any); ok {
						i.Resolution = fmt.Sprint(fields["resolution"].(map[string]any)["name"])
					}
					say(204, nil)
					return
				}
			}
			no(400, nil, "It seems that you have tried to perform a workflow operation that is not valid.")
		case "POST comment":
			i.Comments = append(i.Comments, in["body"])
			say(201, map[string]string{"id": "7"})
		case "PUT assignee":
			i.Fields["assignee"] = any(in)
			say(204, nil)
		case "POST watchers":
			var who string
			_ = json.Unmarshal(raw, &who)
			i.Watchers = append(i.Watchers, who)
			say(204, nil)
		default:
			no(405, nil)
		}
	default:
		no(404, nil, "null for uri: "+r.URL.Path)
	}
}

func keysOf[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func (f *fake) create(in map[string]any, say func(int, any), no func(int, map[string]string, ...string)) {
	key := fmt.Sprint(in["project"].(map[string]any)["key"])
	p := f.projects[key]
	if p == nil {
		no(400, map[string]string{"project": "valid project is required"})
		return
	}
	bad := map[string]string{}
	if !slices.Contains(p.Types, fmt.Sprint(in["issuetype"].(map[string]any)["name"])) {
		bad["issuetype"] = "Specify a valid issue type"
	}
	if s := fmt.Sprint(in["summary"]); s == "" || strings.Contains(s, "\n") || len([]rune(s)) > 255 {
		bad["summary"] = "Summary can't exceed 255 characters."
	}
	if _, isText := in["description"].(string); isText == f.cloud {
		bad["description"] = "Operation value must be an Atlassian Document (see the Atlassian Document Format)"
	}
	if a, ok := in["assignee"].(map[string]any); ok {
		id := a["name"]
		if f.cloud {
			id = a["accountId"]
		}
		if id == nil || p.Assignable != nil && !slices.Contains(p.Assignable, fmt.Sprint(id)) {
			bad["assignee"] = "User cannot be assigned issues."
		}
	}
	allowed := func(id string) bool {
		return slices.ContainsFunc(p.Fields, func(x map[string]any) bool { return x["fieldId"] == id })
	}
	for id := range in {
		if !allowed(id) {
			bad[id] = "Field '" + id + "' cannot be set. It is not on the appropriate screen, or unknown."
		}
	}
	if len(bad) > 0 {
		no(400, bad)
		return
	}
	i := f.add(fakeIssue{Key: key + "-" + strconv.Itoa(len(f.issues)+1), Fields: in})
	say(201, map[string]string{"id": "1", "key": i.Key})
}
