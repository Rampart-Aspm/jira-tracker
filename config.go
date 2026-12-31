package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

// config is what the container itself is told. Everything about Jira comes with each call, from the TicketTracker of the tenant.
type config struct {
	Listen      string // TRACKER_LISTEN, the gRPC address
	TLSCertFile string // TLS_CERT_FILE and TLS_KEY_FILE serve gRPC over TLS
	TLSKeyFile  string
}

func loadConfig(getenv func(string) string) (config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	c := config{Listen: strings.TrimSpace(getenv("TRACKER_LISTEN")), TLSCertFile: strings.TrimSpace(getenv("TLS_CERT_FILE")), TLSKeyFile: strings.TrimSpace(getenv("TLS_KEY_FILE"))}
	if c.Listen == "" {
		c.Listen = ":50051"
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		return c, errors.New("TLS_CERT_FILE and TLS_KEY_FILE go together")
	}
	return c, nil
}

// settings are spec.config of the TicketTracker.
type settings struct {
	URL             string   `json:"url"`
	Deployment      string   `json:"deployment"` // cloud or datacenter. Empty: by the address
	Email           string   `json:"email"`      // of the account the token belongs to
	DefaultProject  string   `json:"defaultProject"`
	IssueType       string   `json:"issueType"`
	Labels          []string `json:"labels"`
	CloseStatus     string   `json:"closeStatus"`
	CloseResolution string   `json:"closeResolution"`
	// CloseReasons says what a name of this Jira means, for a resolution or a status that is done: "Rejected": "false_positive".
	CloseReasons map[string]string `json:"closeReasons"`
	CustomFields map[string]any    `json:"customFields"` // Rampart fills them in; here only their names count
}

// target is one tenant's Jira: where its tickets go and how it signs in.
type target struct {
	base     string // the address the calls go to
	gateway  bool   // api.atlassian.com, whose address is not the one a person opens
	cloud    bool
	auth     string // the Authorization header
	settings settings
}

const gatewayHost = "api.atlassian.com"

var (
	projectKey  = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,254}$`)
	ticketKey   = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)-[1-9][0-9]*$`)
	gatewayPath = regexp.MustCompile(`^/ex/jira/[A-Za-z0-9-]+$`)
	labelName   = regexp.MustCompile(`^[^\s"\\]{1,255}$`)
)

// parseTarget reads what Rampart sends with every call, and says what is wrong with it in words for the person who wrote it.
func parseTarget(t *trackerv1.TargetContext) (*target, error) {
	var s settings
	if raw := t.GetConfigJson(); len(raw) > 0 {
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("spec.config cannot be read: %w", err)
		}
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(s.URL), "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "127.0.0.1") {
		return nil, errors.New("spec.config.url must be the https address of Jira, as https://example.atlassian.net")
	}
	host := strings.ToLower(u.Hostname())
	site := strings.HasSuffix(host, ".atlassian.net")
	out := &target{gateway: host == gatewayHost, settings: s}
	switch {
	case out.gateway && !gatewayPath.MatchString(u.Path):
		return nil, errors.New("spec.config.url of a token with scopes is https://api.atlassian.com/ex/jira/ and the Cloud ID")
	case site:
		u.Path = "" // people copy the address of a board
	}
	out.base = u.String()
	switch strings.ToLower(strings.TrimSpace(s.Deployment)) {
	case "":
		out.cloud = site || out.gateway
	case "cloud":
		out.cloud = true
	case "datacenter":
		if site || out.gateway {
			return nil, errors.New("spec.config.deployment says datacenter, and the address is one of Jira Cloud")
		}
	default:
		return nil, errors.New("spec.config.deployment is cloud or datacenter")
	}

	set := &out.settings
	set.DefaultProject = strings.ToUpper(strings.TrimSpace(s.DefaultProject))
	if set.DefaultProject != "" && !projectKey.MatchString(set.DefaultProject) {
		return nil, fmt.Errorf("spec.config.defaultProject is the key of a project, as SEC, and not %q", s.DefaultProject)
	}
	if set.IssueType = strings.TrimSpace(s.IssueType); set.IssueType == "" {
		set.IssueType = "Task" // what every project of Jira comes with. A Bug is not in all of them
	}
	set.CloseStatus, set.CloseResolution = strings.TrimSpace(s.CloseStatus), strings.TrimSpace(s.CloseResolution)
	set.CloseReasons = map[string]string{}
	for name, reason := range s.CloseReasons {
		if !slices.Contains(reasons, reason) {
			return nil, fmt.Errorf("spec.config.closeReasons: %q is %q, and it can be %s", name, reason, strings.Join(reasons, ", "))
		}
		set.CloseReasons[plainName(name)] = reason
	}
	set.Labels = nil
	for _, l := range s.Labels {
		if !labelName.MatchString(l) {
			return nil, fmt.Errorf("spec.config.labels: %q is not a label of Jira, which has no spaces", l)
		}
		set.Labels = append(set.Labels, l)
	}

	token := ""
	for _, name := range []string{"token", "credentials"} {
		if token == "" {
			token = strings.TrimSpace(t.GetSecrets()[name])
		}
	}
	email := strings.TrimSpace(s.Email)
	switch {
	case token == "":
		return nil, errors.New("a token is required (credentialsSecretRef)")
	case strings.ContainsAny(token+email, "\r\n"):
		return nil, errors.New("the token has more than one line")
	case email != "" && out.cloud: // a token of Data Center goes alone
		out.auth = basic(email + ":" + token)
	case strings.Contains(token, ":"):
		out.auth = basic(token)
	case out.cloud && !out.gateway:
		return nil, errors.New("a token of Jira Cloud goes with the e-mail address of its account: set spec.config.email")
	default:
		out.auth = "Bearer " + token
	}
	return out, nil
}

func basic(s string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte(s)) }

// api is the path of a call. Data Center has version 2 only. Cloud has both, and in version 3 long texts have a form of their own.
func (t *target) api(path string) string {
	if t.cloud {
		return "/rest/api/3" + path
	}
	return "/rest/api/2" + path
}

// used are the projects of this connection: its own first, then what was chosen for teams and applications.
func (t *target) used(places []string) []string {
	out, seen := []string{}, map[string]bool{}
	for _, p := range append([]string{t.settings.DefaultProject}, places...) {
		if p = strings.ToUpper(strings.TrimSpace(p)); projectKey.MatchString(p) && !seen[p] {
			out, seen[p] = append(out, p), true
		}
	}
	return out
}
