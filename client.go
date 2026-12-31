package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

const (
	maxAnswer   = 8 << 20
	keepAnswers = time.Minute // what a person is about to choose from
	maxKept     = 2000
)

// client talks to Jira. It keeps lists in memory for a minute, and nothing else.
type client struct {
	http *http.Client
	now  func() time.Time
	mu   sync.Mutex
	kept map[string]keptAnswer
}

type keptAnswer struct {
	body  []byte
	until time.Time
}

func newClient() *client {
	return &client{
		// A redirect is not followed. It leads to a page to sign in, or to another host, and Go would turn the POST of a ticket into a GET.
		http: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		now:  time.Now, kept: map[string]keptAnswer{},
	}
}

// apiError is an answer of Jira that is not a success.
type apiError struct {
	status int
	msg    string
	wait   int               // seconds, when Jira asks to come back later
	fields map[string]string // what is wrong with which field
	whole  bool              // it also says something about the whole request
}

func (e *apiError) Error() string { return e.msg }

func statusOf(err error) int {
	var e *apiError
	if errors.As(err, &e) {
		return e.status
	}
	return 0
}

// callError says to Rampart what went wrong, and whether it is about the whole connection or about this ticket only.
func callError(err error, ofTicket bool) *trackerv1.TrackerCallError {
	var e *apiError
	if !errors.As(err, &e) {
		return &trackerv1.TrackerCallError{Message: err.Error()} // no answer: tried again
	}
	out := &trackerv1.TrackerCallError{HttpStatus: int32(e.status), Message: e.msg, RetryAfterSeconds: int32(e.wait)}
	if e.wait > 0 {
		out.HttpStatus, out.Scope = http.StatusTooManyRequests, "tracker"
		return out
	}
	out.Fatal = e.status >= 400 && e.status < 500 && e.status != http.StatusRequestTimeout && e.status != http.StatusTooManyRequests
	switch {
	case e.status == http.StatusUnauthorized:
		out.Scope = "tracker"
	case ofTicket && out.Fatal:
		out.Scope = "ticket"
	}
	return out
}

func badRequest(msg string) *trackerv1.TrackerCallError {
	return &trackerv1.TrackerCallError{HttpStatus: http.StatusBadRequest, Fatal: true, Message: msg}
}

// do sends one request and reads the answer into out.
func (c *client) do(ctx context.Context, t *target, method, path string, body, out any) error {
	raw, err := c.send(ctx, t, method, path, body)
	if err != nil || out == nil || len(raw) == 0 {
		return err
	}
	return read(raw, method, path, out)
}

// list is a GET whose answer is kept for a minute, for this sign-in only.
func (c *client) list(ctx context.Context, t *target, path string, out any) error {
	key := t.signIn() + path
	c.mu.Lock()
	k, ok := c.kept[key]
	c.mu.Unlock()
	if !ok || !c.now().Before(k.until) {
		raw, err := c.send(ctx, t, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		k = keptAnswer{body: raw, until: c.now().Add(keepAnswers)}
		c.mu.Lock()
		if len(c.kept) >= maxKept {
			clear(c.kept)
		}
		c.kept[key] = k
		c.mu.Unlock()
	}
	return read(k.body, http.MethodGet, path, out)
}

// signIn names a tenant's Jira and account, without holding the token.
func (t *target) signIn() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(t.base+"\x00"+t.auth)))
}

// forget drops what was kept for this sign-in: somebody who corrected something in Jira and checks again wants to see it.
func (c *client) forget(t *target) {
	mine := t.signIn()
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.kept, func(k string, _ keptAnswer) bool { return strings.HasPrefix(k, mine) })
}

func read(raw []byte, method, path string, out any) error {
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("jira %s %s gave an answer that cannot be read", method, bare(path))
	}
	return nil
}

func bare(path string) string { return strings.SplitN(path, "?", 2)[0] }

func (c *client) send(ctx context.Context, t *target, method, path string, body any) ([]byte, error) {
	var sent []byte
	if body != nil {
		var err error
		if sent, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, t.base+path, bytes.NewReader(sent))
	if err != nil {
		return nil, err
	}
	if t.auth != "" {
		req.Header.Set("Authorization", t.auth)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "rampart-jira-tracker")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return nil, err
	}
	if why := notSignedIn(resp.Header); why != "" && t.auth != "" {
		return nil, &apiError{status: http.StatusUnauthorized, msg: why}
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return raw, nil
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		to := "another address"
		if u, err := resp.Location(); err == nil {
			to = u.Scheme + "://" + u.Host
		}
		return nil, &apiError{status: http.StatusBadRequest, msg: "jira sends the request on to " + to + ". Write the address that Jira itself has in spec.config.url"}
	}
	e := &apiError{status: resp.StatusCode, wait: waitSeconds(resp.StatusCode, resp.Header)}
	var why string
	why, e.fields, e.whole = reason(raw)
	e.msg = fmt.Sprintf("jira %s %s returned %d: %s", method, bare(path), resp.StatusCode, why)
	return nil, e
}

// notSignedIn says that Jira answered as it answers a stranger. A token that ended is not always refused: Jira then shows what everybody may see,
// with a success, or says that a ticket is not there. Without this check every ticket would look deleted on the day a token ends.
func notSignedIn(h http.Header) string {
	login := strings.Join(h.Values("X-Seraph-LoginReason"), ",")
	switch {
	case strings.Contains(login, "AUTHENTICATION_DENIED"):
		return "jira refuses the account until somebody signs in with it in a browser: too many attempts failed"
	case strings.Contains(login, "AUTHENTICATED_FAILED"), strings.EqualFold(h.Get("X-AUSERNAME"), "anonymous"):
		return "jira does not accept the token. It ended, or it is not of this account"
	}
	return ""
}

// reason is what Jira says against a request: about the whole of it, and about single fields.
func reason(raw []byte) (msg string, fields map[string]string, whole bool) {
	var e struct {
		Messages []string          `json:"errorMessages"`
		Errors   map[string]string `json:"errors"`
		Message  string            `json:"message"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return "no reason was given", nil, true
	}
	parts := e.Messages
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	whole = len(parts) > 0
	for _, f := range slices.Sorted(maps.Keys(e.Errors)) {
		parts = append(parts, f+": "+e.Errors[f])
	}
	if len(parts) == 0 {
		return "no reason was given", nil, true
	}
	return cut(strings.Join(parts, "; "), 300), e.Errors, whole
}

// waitSeconds says how long Jira wants to be left alone.
func waitSeconds(status int, h http.Header) int {
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil && n > 0 {
		return n
	}
	if status == http.StatusTooManyRequests {
		return 60
	}
	return 0
}

// unanswered is a question that Jira does not answer for this token: something it may not read, or that is not there. It is not a reason to open
// no ticket.
func unanswered(err error) bool {
	return slices.Contains([]int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound}, statusOf(err))
}

// serverInfo is what Jira says about itself. Both kinds answer it in version 2.
type serverInfo struct {
	BaseURL        string `json:"baseUrl"`
	DeploymentType string `json:"deploymentType"`
	Version        string `json:"version"`
}

// site is the address that a person opens. The calls of a token with scopes go to another one.
func (c *client) site(ctx context.Context, t *target) string {
	if !t.gateway {
		return t.base
	}
	var info serverInfo
	if err := c.list(ctx, t, "/rest/api/2/serverInfo", &info); err != nil {
		return ""
	}
	if u, err := url.Parse(info.BaseURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return strings.TrimRight(info.BaseURL, "/")
}

// link is the page of a ticket or a project. Empty when the address is not known.
func link(site, key string) string {
	if site == "" {
		return ""
	}
	return site + "/browse/" + url.PathEscape(key)
}
