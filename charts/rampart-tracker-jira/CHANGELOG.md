# Changelog

## [0.1.0]

First release. A Rampart ticket tracker for Jira Cloud and Jira Data Center (gRPC): tickets are opened, found again, commented, closed and reopened, also one that a person links to a finding or gives to somebody; people, teams, applications and severities are mapped on the tracker's screen in Rampart; two pages of its own show the projects and the open tickets. The chart installs it and creates the `ClusterExternalTracker` (`tracker.scope: cluster`, the default) or the `ExternalTracker` (`tracker.scope: namespace`) that tells Rampart about it.
