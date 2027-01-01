package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

const (
	// ownLabel is on every ticket that this container opens. The pages touch only tickets that have it.
	ownLabel = "rampart"
	// findingLabel starts the label of a ticket that belongs to a finding. Rampart gives it, and finds the ticket by it.
	findingLabel = "rampart-"
)

var idLabel = regexp.MustCompile(`^rampart-[A-Za-z0-9-]{1,80}$`)

type server struct {
	trackerv1.UnimplementedTrackerServiceServer
	jira *client
}

func newServer() *server { return &server{jira: newClient()} }

const configSchema = `{"type":"object","required":["url"],"properties":{` +
	`"url":{"type":"string","description":"The address of Jira, as https://example.atlassian.net. For a token with scopes: https://api.atlassian.com/ex/jira/CLOUD-ID"},` +
	`"deployment":{"enum":["cloud","datacenter"],"description":"Empty: Cloud for an address of Atlassian, else Data Center"},` +
	`"email":{"type":"string","description":"The e-mail address of the account that the token belongs to. Jira Cloud needs it"},` +
	`"defaultProject":{"type":"string","description":"The key of the project where tickets go when nothing else is chosen"},` +
	`"issueType":{"type":"string","description":"The type of every ticket, by its name. Empty: Task"},` +
	`"labels":{"type":"array","items":{"type":"string"},"description":"More labels for every ticket"},` +
	`"closeStatus":{"type":"string","description":"The status of a ticket that is closed. Empty: one that Jira counts as done"},` +
	`"closeResolution":{"type":"string","description":"The resolution of a ticket that is closed, where Jira asks for one. Empty: Fixed, Done or the like"},` +
	`"closeReasons":{"type":"object","additionalProperties":{"enum":["fixed","wont_do","false_positive","not_affected","duplicate","other"]},"description":"What a resolution or a status of this Jira means, by its name, as Rejected: false_positive"},` +
	`"customFields":{"type":"object","description":"More fields of every ticket, by their id, as customfield_10050"}}}`

const exampleYAML = `apiVersion: rampart.aspm.dev/v1alpha1
kind: TicketTracker
metadata:
  name: jira
spec:
  trackerRef: {scope: cluster, name: jira}
  config:
    url: https://example.atlassian.net
    email: rampart@example.com
    defaultProject: SEC
  credentialsSecretRef: {name: jira, key: token}
`

func (s *server) HealthCheck(context.Context, *trackerv1.HealthCheckRequest) (*trackerv1.HealthCheckResponse, error) {
	return &trackerv1.HealthCheckResponse{Status: trackerv1.HealthCheckResponse_SERVING, Message: "ready"}, nil
}

func (s *server) GetMetadata(context.Context, *trackerv1.GetMetadataRequest) (*trackerv1.GetMetadataResponse, error) {
	return &trackerv1.GetMetadataResponse{
		Provider: "jira", DisplayName: "Jira", Version: version,
		Description:      "Opens and controls tickets in Jira Cloud and Jira Data Center.",
		Capabilities:     []string{"create_issue", "find_by_label", "comment", "close", "reopen", "find_ticket", "assign", "poll", "two_way_webhook", "screen", "pages"},
		ConfigSchemaJson: configSchema,
		DeclaredSecrets: []*trackerv1.SecretDeclaration{
			{Name: "credentials", Holds: "An API token of Jira Cloud, or a personal access token of Data Center", Purpose: "Signs in to the API of Jira", Required: true},
			{Name: "webhook", Holds: "The secret of the webhook in Jira", Purpose: "Proves that a message came from Jira"},
		},
		ExampleYaml: exampleYAML,
	}, nil
}

// Check signs in and looks whether the project of the connection takes tickets. The account it answers is the one whose own changes Rampart
// leaves out when Jira reports them.
func (s *server) Check(ctx context.Context, req *trackerv1.CheckRequest) (*trackerv1.CheckResponse, error) {
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return &trackerv1.CheckResponse{Error: badRequest(err.Error())}, nil
	}
	ofAll := func(msg string) (*trackerv1.CheckResponse, error) {
		e := badRequest(msg)
		e.Scope = "tracker"
		return &trackerv1.CheckResponse{Error: e}, nil
	}
	s.jira.forget(t)
	// Which kind of Jira this is comes first, and without the token: each kind wants it in another form, and the wrong one looks like a bad token.
	var info serverInfo
	stranger := *t
	stranger.auth = ""
	err = s.jira.do(ctx, &stranger, http.MethodGet, "/rest/api/2/serverInfo", nil, &info)
	switch cloud := strings.EqualFold(info.DeploymentType, "Cloud"); {
	case t.gateway, statusOf(err) == http.StatusUnauthorized, statusOf(err) == http.StatusForbidden:
		// it tells a stranger nothing, and the next call says what is wrong
	case statusOf(err) == http.StatusNotFound:
		return ofAll("there is no Jira at spec.config.url")
	case err != nil:
		return &trackerv1.CheckResponse{Error: callError(err, false)}, nil
	case info.DeploymentType == "":
		return ofAll("what answers at spec.config.url is not Jira")
	case cloud && !t.cloud:
		return ofAll("this is Jira Cloud: set spec.config.deployment to cloud")
	case !cloud && t.cloud:
		return ofAll("this is Jira Data Center: set spec.config.deployment to datacenter")
	}
	var me user
	if err := s.jira.do(ctx, t, http.MethodGet, t.api("/myself"), nil, &me); err != nil {
		return &trackerv1.CheckResponse{Error: callError(err, false)}, nil
	}
	if p := t.settings.DefaultProject; p != "" {
		f, err := s.form(ctx, t, p)
		if err != nil {
			return &trackerv1.CheckResponse{Error: callError(err, false)}, nil
		}
		if f.problem != "" {
			return ofAll("project " + p + ": " + f.problem)
		}
	}
	return &trackerv1.CheckResponse{Ok: true, AccountId: me.id(t)}, nil
}

// issue is what is read of a ticket.
type issue struct {
	ID     string `json:"id"`
	Key    string `json:"key"`
	Fields struct {
		Summary    string   `json:"summary"`
		Labels     []string `json:"labels"`
		Created    string   `json:"created"`
		Updated    string   `json:"updated"`
		Assignee   *user    `json:"assignee"`
		Status     status   `json:"status"`
		Resolution *struct {
			Name string `json:"name"`
		} `json:"resolution"`
	} `json:"fields"`
	Changes struct {
		Histories []change `json:"histories"`
	} `json:"changelog"`
}

// change is an entry of the history of a ticket.
type change struct {
	Author  user          `json:"author"`
	Created string        `json:"created"`
	Items   []fieldChange `json:"items"`
}

type fieldChange struct {
	Field string `json:"field"`
	From  string `json:"fromString"`
}

// movedBy is who brought the ticket to the status that it has. Cloud gives the newest change first, Data Center the oldest.
func (i issue) movedBy() (name string) {
	var last time.Time
	for _, h := range i.Changes.Histories {
		at, err := time.Parse(jiraTime, h.Created)
		if err != nil || at.Before(last) {
			continue
		}
		for _, x := range h.Items {
			if x.Field == "status" {
				name, last = h.Author.DisplayName, at
			}
		}
	}
	return name
}

// status belongs to one of three categories, whatever name it has: new, indeterminate or done.
type status struct {
	Name     string `json:"name"`
	Category struct {
		Key string `json:"key"`
	} `json:"statusCategory"`
}

func (i issue) done() bool { return i.Fields.Status.Category.Key == "done" }

func (i issue) resolution() string {
	if i.Fields.Resolution == nil {
		return ""
	}
	return i.Fields.Resolution.Name
}

func (t *target) issuePath(key string) string { return t.api("/issue/" + url.PathEscape(key)) }

func (s *server) CreateIssue(ctx context.Context, req *trackerv1.CreateIssueRequest) (*trackerv1.CreateIssueResponse, error) {
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return &trackerv1.CreateIssueResponse{Error: badRequest(err.Error())}, nil
	}
	d, err := s.plan(ctx, t, req.GetIssue())
	elsewhere := d.project != t.settings.DefaultProject
	if err != nil {
		return &trackerv1.CreateIssueResponse{Error: callError(err, elsewhere)}, nil
	}
	site := s.jira.site(ctx, t)
	var made issue
	err = s.jira.do(ctx, t, http.MethodPost, t.api("/issue"), map[string]any{"fields": d.fields(t)}, &made)
	if d.without(err) {
		err = s.jira.do(ctx, t, http.MethodPost, t.api("/issue"), map[string]any{"fields": d.fields(t)}, &made)
	}
	if err != nil {
		return &trackerv1.CreateIssueResponse{Error: refusedTicket(err, elsewhere)}, nil
	}
	if !ticketKey.MatchString(made.Key) {
		return &trackerv1.CreateIssueResponse{Error: &trackerv1.TrackerCallError{Message: "jira gave the ticket no key"}}, nil
	}
	return &trackerv1.CreateIssueResponse{TicketId: made.Key, TicketUrl: link(site, made.Key)}, nil
}

// refusedTicket says whether the next ticket would be refused in the same way: an unknown project or type stands in the settings.
func refusedTicket(err error, elsewhere bool) *trackerv1.TrackerCallError {
	out := callError(err, elsewhere)
	var e *apiError
	if statusOf(err) == http.StatusBadRequest && asAPI(err, &e) && out.Scope == "" {
		out.Scope = "ticket"
		if e.fields["project"] != "" || e.fields["issuetype"] != "" {
			out.Scope = "tracker"
		}
	}
	return out
}

// FindIssueByLabel looks for a ticket whose answer was lost. The search of Jira Cloud knows a new ticket some seconds later: Rampart tries again
// after a minute at the soonest.
func (s *server) FindIssueByLabel(ctx context.Context, req *trackerv1.FindIssueByLabelRequest) (*trackerv1.FindIssueByLabelResponse, error) {
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return &trackerv1.FindIssueByLabelResponse{Error: badRequest(err.Error())}, nil
	}
	label := strings.TrimSpace(req.GetLabel())
	if !idLabel.MatchString(label) {
		return &trackerv1.FindIssueByLabelResponse{Error: badRequest("the label of a ticket starts with rampart- and has letters, digits and - only")}, nil
	}
	found, err := s.search(ctx, t, fmt.Sprintf(`labels = "%s" ORDER BY created DESC`, label), 1, "labels")
	if err != nil {
		return &trackerv1.FindIssueByLabelResponse{Error: callError(err, false)}, nil
	}
	if len(found) == 0 {
		return &trackerv1.FindIssueByLabelResponse{}, nil
	}
	key := found[0].Key
	if !ticketKey.MatchString(key) {
		return &trackerv1.FindIssueByLabelResponse{Error: &trackerv1.TrackerCallError{Message: "jira found the ticket and gave no key"}}, nil
	}
	return &trackerv1.FindIssueByLabelResponse{Found: true, TicketId: key, TicketUrl: link(s.jira.site(ctx, t), key)}, nil
}

// search reads the first tickets of a query. The fields must be named: Jira Cloud gives nothing but a number otherwise, not even the key.
func (s *server) search(ctx context.Context, t *target, jql string, most int, fields ...string) ([]issue, error) {
	return s.searchWith(ctx, t, nil, jql, most, fields...)
}

func (s *server) searchWith(ctx context.Context, t *target, expand []string, jql string, most int, fields ...string) ([]issue, error) {
	var page struct {
		Issues []issue `json:"issues"`
	}
	body := map[string]any{"jql": jql, "maxResults": most, "fields": fields}
	path := t.api("/search")
	if t.cloud {
		path = t.api("/search/jql")
	} else {
		body["validateQuery"] = false // a key that is gone must not end the whole query
	}
	if len(expand) > 0 {
		body["expand"] = expand
	}
	err := s.jira.do(ctx, t, http.MethodPost, path, body, &page)
	return page.Issues, err
}

func (s *server) Comment(ctx context.Context, req *trackerv1.CommentRequest) (*trackerv1.CommentResponse, error) {
	t, key, e := onTicket(req.GetTarget(), req.GetTicketRef())
	if e == nil {
		if err := s.comment(ctx, t, key, req.GetBody()); err != nil {
			e = callError(err, true)
		}
	}
	return &trackerv1.CommentResponse{Error: e}, nil
}

func (s *server) comment(ctx context.Context, t *target, key, text string) error {
	return s.jira.do(ctx, t, http.MethodPost, t.issuePath(key)+"/comment", map[string]any{"body": t.long(blocksOf(cut(text, maxText)))}, nil)
}

func (s *server) Close(ctx context.Context, req *trackerv1.CloseRequest) (*trackerv1.CloseResponse, error) {
	return &trackerv1.CloseResponse{Error: s.moveTicket(ctx, req.GetTarget(), req.GetTicketRef(), "done")}, nil
}

func (s *server) Reopen(ctx context.Context, req *trackerv1.ReopenRequest) (*trackerv1.ReopenResponse, error) {
	return &trackerv1.ReopenResponse{Error: s.moveTicket(ctx, req.GetTarget(), req.GetTicketRef(), "new", "indeterminate")}, nil
}

func (s *server) moveTicket(ctx context.Context, tc *trackerv1.TargetContext, ref string, categories ...string) *trackerv1.TrackerCallError {
	t, key, e := onTicket(tc, ref)
	if e != nil {
		return e
	}
	if err := s.move(ctx, t, key, categories...); err != nil {
		return callError(err, true)
	}
	return nil
}

func onTicket(tc *trackerv1.TargetContext, ref string) (*target, string, *trackerv1.TrackerCallError) {
	t, err := parseTarget(tc)
	if err != nil {
		return nil, "", badRequest(err.Error())
	}
	key := strings.ToUpper(strings.TrimSpace(ref))
	if !ticketKey.MatchString(key) {
		e := badRequest(fmt.Sprintf("%q is not the key of a ticket, as SEC-104", ref))
		e.Scope = "ticket"
		return nil, "", e
	}
	return t, key, nil
}

// transition is one way out of the status that a ticket is in, with the fields that Jira shows on the way.
type transition struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	To     status `json:"to"`
	Fields map[string]struct {
		Name       string `json:"name"`
		Required   bool   `json:"required"`
		HasDefault bool   `json:"hasDefaultValue"`
		Allowed    []struct {
			Name string `json:"name"`
		} `json:"allowedValues"`
	} `json:"fields"`
}

// asks names what must be filled in on the way, and what this container has no value for.
func (x transition) asks() (names []string) {
	for id, f := range x.Fields {
		if f.Required && !f.HasDefault && id != "resolution" {
			names = append(names, f.Name)
		}
	}
	slices.Sort(names)
	return names
}

var (
	fixedNames = []string{"fixed", "done", "resolved", "closed", "complete", "completed"}
	// notFixed are names of an end that says something else than "it is repaired".
	notFixed = regexp.MustCompile(`(?i)won'?t|will not|not |cancel|reject|declin|duplicat|invalid|abandon|obsolete`)
)

// move brings a ticket to a status of one of the categories, the first of them if it can. Nothing is done when it is there already.
func (s *server) move(ctx context.Context, t *target, key string, categories ...string) error {
	var now issue
	if err := s.jira.do(ctx, t, http.MethodGet, t.issuePath(key)+"?fields=status", nil, &now); err != nil {
		return err
	}
	if slices.Contains(categories, now.Fields.Status.Category.Key) {
		return nil
	}
	var ways struct {
		Transitions []transition `json:"transitions"`
	}
	path := t.issuePath(key) + "/transitions"
	if err := s.jira.do(ctx, t, http.MethodGet, path+"?expand=transitions.fields", nil, &ways); err != nil {
		return err
	}
	way, blocked := choose(ways.Transitions, t.settings.CloseStatus, categories)
	switch {
	case way == nil && blocked != nil:
		return &apiError{status: http.StatusBadRequest, msg: fmt.Sprintf("the way of %s from %q to %q asks for %s, which Rampart cannot fill in", key, now.Fields.Status.Name, blocked.To.Name, strings.Join(blocked.asks(), ", "))}
	case way == nil && categories[0] == "done":
		return &apiError{status: http.StatusBadRequest, msg: fmt.Sprintf("the workflow of %s has no way from %q to a status that is done", key, now.Fields.Status.Name)}
	case way == nil:
		return &apiError{status: http.StatusBadRequest, msg: fmt.Sprintf("the workflow of %s has no way from %q to a status that is open", key, now.Fields.Status.Name)}
	}
	body := map[string]any{"transition": map[string]string{"id": way.ID}}
	if r, asked := way.Fields["resolution"]; asked && categories[0] == "done" {
		var names []string
		for _, a := range r.Allowed {
			names = append(names, a.Name)
		}
		if name := resolution(names, t.settings.CloseResolution); name != "" {
			body["fields"] = map[string]any{"resolution": map[string]string{"name": name}}
		}
	}
	return s.jira.do(ctx, t, http.MethodPost, path, body, nil)
}

// choose picks a way. To close a ticket the named status counts first, then a name that says it is repaired, then any that does not say the
// opposite, then what is left. blocked is a way that would fit and asks for something.
func choose(ways []transition, named string, categories []string) (way, blocked *transition) {
	best := -1
	for n := range ways {
		x := &ways[n]
		rank := slices.Index(categories, x.To.Category.Key) * 10
		if categories[0] == "done" {
			switch {
			case rank < 0: // a status that Jira does not count as done would make the ticket look open again
				continue
			case named != "" && (strings.EqualFold(x.To.Name, named) || strings.EqualFold(x.Name, named)):
				rank = 0
			case slices.Contains(fixedNames, strings.ToLower(x.To.Name)):
				rank = 1
			case !notFixed.MatchString(x.To.Name):
				rank = 2
			default:
				rank = 3
			}
		}
		if rank < 0 {
			continue
		}
		if len(x.asks()) > 0 {
			blocked = x
			continue
		}
		if best < 0 || rank < best {
			way, best = x, rank
		}
	}
	return way, blocked
}

// resolution is the one a closed ticket gets. Without any, Jira would count the ticket as unresolved although it is done.
func resolution(allowed []string, named string) string {
	for _, a := range allowed {
		if named != "" && strings.EqualFold(a, named) {
			return a
		}
	}
	for _, name := range fixedNames {
		for _, a := range allowed {
			if strings.EqualFold(a, name) {
				return a
			}
		}
	}
	for _, a := range allowed {
		if !notFixed.MatchString(a) {
			return a
		}
	}
	return ""
}

const (
	pollAtOnce = 6
	pollPage   = 100 // what Jira gives at once
)

// PollStates reads many tickets with one call. One that is not in the answer is asked for alone: it was moved to another project, and has
// another key now, or it is gone.
func (s *server) PollStates(ctx context.Context, req *trackerv1.PollStatesRequest) (*trackerv1.PollStatesResponse, error) {
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return &trackerv1.PollStatesResponse{Error: badRequest(err.Error())}, nil
	}
	out := &trackerv1.PollStatesResponse{}
	for refs := range slices.Chunk(req.GetTicketRefs(), pollPage) {
		states, err := s.states(ctx, t, refs)
		out.States = append(out.States, states...)
		if err != nil {
			out.Error = callError(err, false)
			break
		}
	}
	return out, nil
}

func (s *server) states(ctx context.Context, t *target, refs []string) ([]*trackerv1.PolledTicketState, error) {
	known, keys := map[string]*issue{}, []string{}
	for _, r := range refs {
		if k := strings.ToUpper(strings.TrimSpace(r)); ticketKey.MatchString(k) {
			keys = append(keys, k)
		}
	}
	if len(keys) > 0 {
		found, err := s.many(ctx, t, nil, keys, stateFields...)
		if err != nil && !unanswered(err) {
			return nil, err
		}
		for n := range found {
			known[found[n].Key] = &found[n]
		}
	}
	site := s.jira.site(ctx, t)
	states := make([]*trackerv1.PolledTicketState, len(refs))
	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
		slots = make(chan struct{}, pollAtOnce)
	)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	for n, r := range refs {
		k := strings.ToUpper(strings.TrimSpace(r))
		if i := known[k]; i != nil {
			states[n] = t.stateOf(site, r, *i)
			continue
		}
		if !ticketKey.MatchString(k) {
			states[n] = missing(r)
			continue
		}
		slots <- struct{}{}
		if ctx.Err() != nil {
			<-slots
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			var i issue
			err := s.jira.do(ctx, t, http.MethodGet, t.issuePath(k)+"?fields="+strings.Join(stateFields, ","), nil, &i)
			switch statusOf(err) {
			case http.StatusNotFound, http.StatusGone:
				states[n] = missing(r)
				return
			}
			if err != nil {
				once.Do(func() { first = err; stop() })
				return
			}
			states[n] = t.stateOf(site, r, i)
		})
	}
	wg.Wait()
	states = slices.DeleteFunc(states, func(p *trackerv1.PolledTicketState) bool { return p == nil })
	if first == nil {
		s.sayWhoClosed(ctx, t, states)
	}
	return states, first
}

// sayWhoClosed asks for the history of the tickets that are done. It is a name for people to read, so without an answer it is left out.
func (s *server) sayWhoClosed(ctx context.Context, t *target, states []*trackerv1.PolledTicketState) {
	var keys []string
	for _, x := range states {
		if x.GetClosed() {
			keys = append(keys, keyNow(x))
		}
	}
	if len(keys) == 0 {
		return
	}
	found, err := s.many(ctx, t, []string{"changelog"}, keys, "status")
	if err != nil {
		return
	}
	for _, x := range states {
		if n := slices.IndexFunc(found, func(i issue) bool { return i.Key == keyNow(x) }); x.GetClosed() && n >= 0 {
			x.ClosedByName = found[n].movedBy()
		}
	}
}

func keyNow(x *trackerv1.PolledTicketState) string {
	if x.GetCurrentRef() != "" {
		return x.GetCurrentRef()
	}
	return strings.ToUpper(strings.TrimSpace(x.GetTicketRef()))
}

var stateFields = []string{"status", "resolution", "updated", "assignee"}

func (s *server) many(ctx context.Context, t *target, expand, keys []string, fields ...string) ([]issue, error) {
	if !t.cloud {
		return s.searchWith(ctx, t, expand, "key in ("+strings.Join(keys, ",")+")", len(keys), fields...)
	}
	body := map[string]any{"issueIdsOrKeys": keys, "fields": fields}
	if len(expand) > 0 {
		body["expand"] = expand
	}
	var page struct {
		Issues []issue `json:"issues"`
	}
	err := s.jira.do(ctx, t, http.MethodPost, t.api("/issue/bulkfetch"), body, &page)
	return page.Issues, err
}

func missing(ref string) *trackerv1.PolledTicketState {
	return &trackerv1.PolledTicketState{TicketRef: ref, Missing: true}
}

func (t *target) stateOf(site, ref string, i issue) *trackerv1.PolledTicketState {
	out := &trackerv1.PolledTicketState{TicketRef: ref, PlatformId: i.ID, TicketUrl: link(site, i.Key), ExternalStatus: i.Fields.Status.Name, Closed: i.done(), Resolution: i.resolution(),
		UpdatedAtRfc3339: rfc3339(i.Fields.Updated)}
	switch i.Fields.Status.Category.Key {
	case "done":
		out.Category, out.Reason = "done", t.reason(i.resolution(), i.Fields.Status.Name)
	case "indeterminate":
		out.Category = "doing"
	default:
		out.Category = "todo"
	}
	if i.Fields.Assignee != nil {
		out.AssigneeName = i.Fields.Assignee.DisplayName
	}
	if i.Key != strings.ToUpper(strings.TrimSpace(ref)) { // it was moved to another project
		out.CurrentRef = i.Key
	}
	return out
}

// jiraTime is how Jira writes a time: its zone has no colon.
const jiraTime = "2006-01-02T15:04:05.999-0700"

// rfc3339 changes a time of Jira.
func rfc3339(s string) string {
	at, err := time.Parse(jiraTime, s)
	if err != nil {
		return ""
	}
	return at.UTC().Format(time.RFC3339)
}

// ParseWebhook reads a message of Jira. Without a secret nothing proves where it comes from, so it is refused.
func (s *server) ParseWebhook(_ context.Context, req *trackerv1.ParseWebhookRequest) (*trackerv1.ParseWebhookResponse, error) {
	secret, h, raw := req.GetWebhookSecret(), req.GetHeaders(), req.GetBody()
	if secret == "" {
		return &trackerv1.ParseWebhookResponse{RejectReason: "the webhook has no secret in Rampart, so nothing proves that Jira sent this"}, nil
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	if !hmac.Equal([]byte(h["x-hub-signature"]), []byte("sha256="+hex.EncodeToString(mac.Sum(nil)))) {
		return &trackerv1.ParseWebhookResponse{RejectReason: "the signature is missing or wrong"}, nil
	}
	t, err := parseTarget(req.GetTarget())
	if err != nil {
		return &trackerv1.ParseWebhookResponse{RejectReason: err.Error()}, nil
	}
	out := &trackerv1.ParseWebhookResponse{Verified: true, DeliveryId: h["x-atlassian-webhook-identifier"], EventAction: "ignored"}
	if out.DeliveryId == "" { // an older Data Center gives none. The same message has the same sum
		sum := sha256.Sum256(raw)
		out.DeliveryId = hex.EncodeToString(sum[:])
	}
	var p struct {
		Event   string `json:"webhookEvent"`
		Type    string `json:"issue_event_type_name"`
		Issue   issue  `json:"issue"`
		User    user   `json:"user"`
		Changes struct {
			Items []fieldChange `json:"items"`
		} `json:"changelog"`
		Comment struct {
			Body   json.RawMessage `json:"body"`
			Author user            `json:"author"`
		} `json:"comment"`
	}
	if json.Unmarshal(raw, &p) != nil || !ticketKey.MatchString(p.Issue.Key) {
		return out, nil
	}
	changed := func(fields ...string) *fieldChange {
		for i, c := range p.Changes.Items {
			if slices.Contains(fields, c.Field) {
				return &p.Changes.Items[i]
			}
		}
		return nil
	}
	who, about := p.User, p.Issue.Key
	if c := changed("Key"); c != nil && ticketKey.MatchString(c.From) {
		about = c.From // it was moved, and Rampart knows it by the key it had
	}
	switch {
	case p.Event == "jira:issue_updated" && changed("status") != nil:
		// Jira does not say which category the ticket was in. One that was open before is "reopened" too, and it stays open.
		out.EventAction = "reopened"
		if p.Issue.done() {
			out.EventAction, out.Resolution = "closed", p.Issue.resolution()
		}
	// Data Center tells a comment twice, and leaves the ticket out of the second message.
	case t.cloud && p.Event == "comment_created", !t.cloud && p.Event == "jira:issue_updated" && p.Type == "issue_commented":
		out.EventAction, out.Comment, who = "commented", cut(plain(p.Comment.Body), 4000), p.Comment.Author
	case p.Event == "jira:issue_deleted", p.Event == "jira:issue_updated" && changed("Key", "assignee", "resolution") != nil:
		// Nothing to do by itself, and Rampart reads the ticket again: who has it, where it is, and why it is done.
	default:
		return out, nil
	}
	out.ExternalRef, out.ActorId = about, who.id(t)
	return out, nil
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
