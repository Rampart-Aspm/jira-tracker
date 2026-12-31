package main

import "strings"

// Why a ticket is done, in the words of Rampart. "wont_do" makes Rampart ask for an acceptance of the risk, "false_positive" and "not_affected" make
// it ask a person to look, and after the others a scan decides.
const (
	fixed         = "fixed"
	wontDo        = "wont_do"
	falsePositive = "false_positive"
	notAffected   = "not_affected"
	duplicate     = "duplicate"
	other         = "other"
)

var reasons = []string{fixed, wontDo, falsePositive, notAffected, duplicate, other}

// known are names that leave no doubt. Everything else is "other": Rampart must not ask for an acceptance that nobody meant.
var known = map[string]string{
	"won't do": wontDo, "won't fix": wontDo, "wont do": wontDo, "wont fix": wontDo, "wontfix": wontDo, "will not do": wontDo, "will not fix": wontDo,
	"risk accepted": wontDo, "accepted risk": wontDo,
	"false positive": falsePositive, "not affected": notAffected, "not vulnerable": notAffected,
	"duplicate": duplicate, "duplicated": duplicate,
}

func init() {
	for _, n := range fixedNames {
		known[n] = fixed
	}
}

// plainName makes names alike that only look different.
func plainName(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.ReplaceAll(s, "’", "'"))), " ")
}

// reason reads the resolution and the status of a ticket that is done. Many workflows give every closed ticket the resolution Done, so a status
// that says something else counts before it.
func (t *target) reason(resolution, status string) string {
	resolution, status = plainName(resolution), plainName(status)
	for _, name := range []string{resolution, status} {
		if r := t.settings.CloseReasons[name]; r != "" {
			return r
		}
	}
	for _, name := range []string{resolution, status} {
		if r := known[name]; r != "" && r != fixed {
			return r
		}
	}
	if known[resolution] == fixed || resolution == "" && known[status] == fixed {
		return fixed
	}
	return other
}
