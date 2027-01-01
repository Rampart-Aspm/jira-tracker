# Jira tracker for Rampart

A [Rampart](https://github.com/taha2samy-3/Rampart) **ticket tracker** for Jira Cloud and Jira Data Center: a small gRPC service that Rampart calls, and that calls Jira. It

- opens a ticket for a finding, finds it again, comments on it, closes it when the finding is closed, and opens it again when the finding comes back;
- tells Rampart what people do to a ticket in Jira: that it was closed and why, opened again, moved or deleted, and who has it;
- finds a ticket that somebody opened, so that a person links it to a finding, and gives a ticket to a person, both from the page of the finding;
- brings its **own screen into Rampart**: who gets a ticket, in which project, with which priority, and how a ticket would look before one is opened;
- shows the open tickets on that screen, with *Comment*, *Assign*, *Add a follower* and *Start the work*, and says whether each project takes tickets.

It stores nothing. The mapping made on the screen is kept by Rampart, and the token comes with each call. This repository holds the service, its image, and the Helm chart that
installs it and tells Rampart about it.

> The screen needs a Rampart with the contract in [`api/tracker/v1/tracker.proto`](api/tracker/v1/tracker.proto) (`Describe`, `Lookup`, `Preview`, `Show`, `Act`), and linking
> and assigning need `FindTicket` and `Assign`. An older Rampart opens, comments and closes tickets, and does not show the rest.

## Install

```sh
helm install rampart-tracker-jira oci://ghcr.io/rampart-aspm/charts/rampart-tracker-jira --version 0.1.0 -n tools --create-namespace --set tracker.name=jira
```

This creates a `ClusterExternalTracker`, for every tenant. For one tenant, install it in that tenant's namespace with `--set tracker.scope=namespace`, and write `scope: tenant` below. The
[chart's README](charts/rampart-tracker-jira/README.md) has the other values.

## Connect Jira

**Jira Cloud**: the address of the site, the e-mail address of the account, and an [API token](https://id.atlassian.com/manage-profile/security/api-tokens) of it.

```yaml
apiVersion: rampart.aspm.dev/v1alpha1
kind: TicketTracker
metadata:
  name: jira
  namespace: acme
spec:
  trackerRef: {scope: cluster, name: jira}
  config:
    url: https://acme.atlassian.net
    email: rampart@acme.example
    defaultProject: SEC              # where tickets go when nothing else is chosen
  credentialsSecretRef: {name: jira, key: token}
  ticketing:
    onCritical: true                 # open tickets by itself
    minBand: critical
```

A token **with scopes**, or one of a **service account**, works at another address: `url: https://api.atlassian.com/ex/jira/CLOUD-ID`. It needs the scopes `read:jira-work`, `write:jira-work` and
`read:jira-user`. A service account has no e-mail address: leave `email` out.

**Jira Data Center**: the address and a personal access token. Nothing else says who signs in.

```yaml
apiVersion: rampart.aspm.dev/v1alpha1
kind: TicketTracker
metadata:
  name: jira
  namespace: acme
spec:
  trackerRef: {scope: cluster, name: jira}
  config:
    url: https://jira.acme.example
    defaultProject: SEC
  credentialsSecretRef: {name: jira, key: token}
```

In Rampart, **Ticketing** lists it, and **Set up** opens its screen.

### What comes back, and the webhook

Rampart reads its open tickets every 15 minutes. Nothing has to be set up for that. With a webhook it reads a ticket within a minute after its status, its resolution, its assignee or its project changed, or it was deleted:

1. Add to the `TicketTracker`: `twoWaySync: {enabled: true}` and `webhookSecretRef: {name: jira, key: webhook}`, a secret of your own choice.
2. **Ticketing**, *Connections*, shows the address, which ends with `/hooks/tracker/` and an id.
3. In Jira: *Settings*, *System*, *Webhooks*. Give it the address and the secret, and the events *Issue: updated* and *Issue: deleted*. Jira must reach the address over https.

*Connections* says when the last message came, and why one was refused.

| Closed in Jira as | Rampart |
|---|---|
| Done, Fixed, Resolved, Closed, Complete, Duplicate, or a name that is not here | waits for the next scan. When it still finds the fault, the ticket is opened again |
| Won't Do, Won't Fix, Risk Accepted | asks for an acceptance of the risk |
| False Positive, Not Affected, Not Vulnerable | asks a person to look |

The resolution counts, and the status where it says more: many workflows give every closed ticket the resolution *Done*. Names of your own workflow go into `closeReasons`.

Give the token an account of its own. Its tickets then carry its name, and people can tell what Rampart did from what a person did.

Each project needs the field **Labels** on the screen of a new ticket, because Rampart finds its tickets by a label. A project that was made without a template does not have it. The check and the
page *Projects* say so.

| Permission of the account | For |
|---|---|
| Browse projects, Create issues, Transition issues, Add comments | The tickets. Without them nothing works. |
| Assign issues | An assignee. |
| Browse users and groups (global) | Finding the account behind an e-mail address. |
| Manage watchers | *Add a follower*. |

## Settings (`spec.config`)

| Key | |
|---|---|
| `url` | The https address of Jira. Required. |
| `email` | Of the account that the token belongs to. Jira Cloud needs it. (A secret written as `email:token` works too.) |
| `defaultProject` | The **key** of a project, as `SEC`. Without it, a ticket is opened only for teams and applications that have a project. |
| `issueType` | The type of every ticket, by its name. `Task` when it is left out. |
| `labels` | More labels for every ticket. `rampart` is always there. |
| `closeStatus` | The status of a closed ticket. Left out: one that Jira counts as done, first of all one named Done, Fixed, Resolved or Closed. |
| `closeResolution` | The resolution of a closed ticket, where the workflow asks for one. Left out: Fixed, Done or the like. |
| `closeReasons` | What a resolution or a status of your Jira means, by its name: `{Rejected: false_positive, Declined: wont_do}`. The values are `fixed`, `wont_do`, `false_positive`, `not_affected`, `duplicate` and `other`. |
| `customFields` | More fields, by their id, as `customfield_10050: "{{ finding.risk_score }}"`. Rampart fills them in. |
| `deployment` | `cloud` or `datacenter`. Needed only when the address does not say it: a Jira Cloud that does not end with `.atlassian.net`. |

## From the page of a finding

- **Link a ticket**: its key, its address (also of a board where it is open), or its number in `defaultProject`. Rampart then comments on it, closes it and opens it again as if it had opened it. So it must
  be in a project that the connection uses. A ticket that was moved is followed to its new key.
- **Assign**: the account is found as below, from the e-mail address of the member. Nobody works too, where Jira allows tickets without an assignee.
- **Comment**: it ends with the name of the member, not with the address.

## The screen

| What | How it is found |
|---|---|
| **Assignee**, from an owner's e-mail | By itself, when it is certain: exactly one account shows this address. Jira Cloud hides most addresses, and then the account counts when the search for the whole address finds it alone. Otherwise somebody chooses. |
| **Project**, for a team or an application | Chosen. The application counts before the team, the team before `defaultProject`. A project with the same name is suggested. |
| **Priority**, for a severity | Chosen. `Highest`, `High`, `Medium` and `Low` are suggested. |

An assignee who may not be assigned in the project is left out, and the ticket names the owner in its text.

Its own pages:

| Page | Shows | Does |
|---|---|---|
| Projects | Whether each one that is used takes tickets, and if not, why: an unknown type, a field that has to be filled in | |
| Tickets | The open tickets that came from Rampart | Open one by hand, comment, assign, add a follower, start the work, close one that was opened by hand |

**The ticket of a finding cannot be closed on the page.** Rampart closes it when the finding is closed; closed by hand, it would say that something is fixed which a scan still finds.

What a button can touch is limited here and not in the browser: only the projects of the connection, and only tickets that came from Rampart. Who may press them is Rampart's decision
(`integrations.manage`), and Rampart writes each press to its audit log.

## How it behaves

- **A token that ended deletes nothing.** Jira does not always refuse such a token. It answers as it answers a stranger: with a success, or with "there is no such ticket". This is
  noticed, and Rampart is told that the token is refused, not that its tickets are gone.
- **Closed is what Jira counts as done.** The names of statuses are chosen by whoever made the workflow, and every status has a category. A ticket goes to `closeStatus` when it is set, and
  never to *Won't do* or *Duplicate* while there is another way. A ticket that is done already is left as it is.
- **One ticket, once.** Each ticket has a label with its Rampart id. When an answer was lost, Jira is asked for that label before another ticket is opened.
- **Nobody is called by accident.** The text of a scanner is shown as a text: `[~name]`, `{html}` and `!picture!` do nothing.
- **What Jira refuses is left out.** When only the assignee or the priority is what a project does not take, the ticket is opened without it.
- **Limits are respected.** When Jira asks to wait, Rampart is told for how long, and stops the connection for that time. No ticket loses a try.
- **An error says whose it is.** A refused token or an unknown default project stops the connection. A project that was chosen for one team and is gone fails that team's tickets, and no others.
- **Webhooks** must carry the signature of a secret (Jira Cloud, and Data Center since version 10). A message without one, or with no secret set in Rampart, is refused.

## Develop

```sh
go test -race ./...          # against a small stand-in for both kinds of Jira (fake_test.go)
scripts/check-chart.sh       # the chart, and the examples above, against Rampart's CRDs
```

CI also installs the chart on a kind cluster, and runs the image against a **real Jira Data Center** that it starts itself (`scripts/jira.sh`, with the licence for tests that Atlassian
publishes): a ticket is opened, found, commented, assigned, started, closed and reopened there in two kinds of workflow, and Jira calls back. The public sites of Atlassian are asked what a
token that is none gets, from Cloud and from Data Center.

A job of its own runs **Rampart with a real Jira** (`scripts/rampart.sh`, `rampart_test.go`): the newest published image of Rampart, this container and a Jira Data Center. New findings get tickets, a fault that is gone closes its ticket and one that comes back opens it again, a person who closes a ticket is answered, a ticket that was there is linked, commented and given to somebody, and a wrong token loses nothing.

CI also runs the test that every tracker container has to pass, `hack/tracker-check` of Rampart.

`api/tracker/v1/tracker.proto` is a copy of Rampart's; CI compares the two. The repository variable `RAMPART_REF` names the branch or tag of Rampart it is compared with (`main` when
it is empty).

**Release**: the image first (tag `v0.1.0`), then the chart (tag `chart-v0.1.0`). `appVersion` in `Chart.yaml` is the image the chart installs.

### Not done yet

- **Opening a ticket in Jira Cloud was never tried on a real site**, which needs an account there. The calls follow Atlassian's description of version 3 of the API, and what could be asked of
  a public site without an account was asked.
