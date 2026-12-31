package main

import (
	"encoding/json"
	"fmt"
	"strings"

	trackerv1 "github.com/rampart-aspm/jira-tracker/api/tracker/v1"
)

// A long text has two forms in Jira. Cloud takes a document of blocks, Data Center takes a text with marks. Both are made from the same blocks, and
// a person reads the same blocks in the preview.

const (
	maxTitle = 255   // of Jira
	maxText  = 20000 // Jira takes 32767 characters, and counts its own marks among them
)

// block is a part of a long text.
type block struct {
	kind string // "text", "code", "list" or "link"
	text []string
	link string
}

// blocksOf reads the little that Rampart writes: paragraphs, lists with "- ", and code between lines of ```.
func blocksOf(s string) []block {
	var out []block
	open := false // the last block takes more lines
	add := func(kind, line string) {
		if !open || out[len(out)-1].kind != kind {
			out = append(out, block{kind: kind})
			open = true
		}
		last := &out[len(out)-1]
		last.text = append(last.text, line)
	}
	code := false
	for line := range strings.Lines(strings.ReplaceAll(s, "\r\n", "\n")) {
		line = strings.TrimRight(line, "\n")
		item, isItem := strings.CutPrefix(strings.TrimSpace(line), "- ")
		switch {
		case strings.HasPrefix(strings.TrimSpace(line), "```"):
			code, open = !code, false
		case code:
			add("code", line)
		case strings.TrimSpace(line) == "":
			open = false
		case isItem:
			add("list", item)
		default:
			add("text", line)
		}
	}
	return out
}

// long is a text in the form that this Jira takes.
func (t *target) long(blocks []block) any {
	if t.cloud {
		return document(blocks)
	}
	return wiki(blocks)
}

func document(blocks []block) map[string]any {
	leaf := func(s string) map[string]any { return map[string]any{"type": "text", "text": s} }
	para := func(lines ...string) map[string]any {
		content := []any{}
		for n, l := range lines {
			if n > 0 {
				content = append(content, map[string]any{"type": "hardBreak"})
			}
			content = append(content, leaf(l)) // never empty, which Jira refuses: blocksOf leaves empty lines out
		}
		return map[string]any{"type": "paragraph", "content": content}
	}
	content := []any{}
	for _, b := range blocks {
		switch b.kind {
		case "code":
			c := map[string]any{"type": "codeBlock"}
			if s := strings.Join(b.text, "\n"); s != "" {
				c["content"] = []any{leaf(s)}
			}
			content = append(content, c)
		case "list":
			items := []any{}
			for _, l := range b.text {
				items = append(items, map[string]any{"type": "listItem", "content": []any{para(l)}})
			}
			content = append(content, map[string]any{"type": "bulletList", "content": items})
		case "link":
			l := leaf(b.text[0])
			l["marks"] = []any{map[string]any{"type": "link", "attrs": map[string]string{"href": b.link}}}
			content = append(content, map[string]any{"type": "paragraph", "content": []any{l}})
		default:
			content = append(content, para(b.text...))
		}
	}
	return map[string]any{"type": "doc", "version": 1, "content": content}
}

// A text of a scanner can hold marks of Jira: [~name] calls a person, !address! loads a picture, {name} runs a macro.
// Two backslashes are a new line to Jira, so a backslash is written as its number, which Jira shows as the letter.
var quiet = strings.NewReplacer(`\`, "&#92;", "{", `\{`, "}", `\}`, "[", `\[`, "]", `\]`, "!", `\!`, "|", `\|`)

func wiki(blocks []block) string {
	var parts []string
	for _, b := range blocks {
		switch b.kind {
		case "code":
			// nothing inside is read as a mark, except the end itself
			parts = append(parts, "{noformat}\n"+strings.ReplaceAll(strings.Join(b.text, "\n"), "{noformat}", "{ noformat }")+"\n{noformat}")
		case "list":
			var l []string
			for _, x := range b.text {
				l = append(l, "* "+quiet.Replace(x))
			}
			parts = append(parts, strings.Join(l, "\n"))
		case "link":
			parts = append(parts, "["+quiet.Replace(b.text[0])+"|"+b.link+"]")
		default:
			parts = append(parts, quiet.Replace(strings.Join(b.text, "\n")))
		}
	}
	return strings.Join(parts, "\n\n")
}

// shown is the text as a person reads it in the preview.
func shown(blocks []block) string {
	var parts []string
	for _, b := range blocks {
		switch b.kind {
		case "list":
			parts = append(parts, "- "+strings.Join(b.text, "\n- "))
		case "link":
			parts = append(parts, b.text[0]+": "+b.link)
		default:
			parts = append(parts, strings.Join(b.text, "\n"))
		}
	}
	return strings.Join(parts, "\n\n")
}

// text is what stands in the ticket of a finding.
func text(iss *trackerv1.IssuePayload, owner string) []block {
	facts := block{kind: "list"}
	fact := func(name, value string) {
		if value = strings.Join(strings.Fields(value), " "); value != "" {
			facts.text = append(facts.text, name+": "+cut(value, 500))
		}
	}
	fact("Severity", iss.GetSeverity())
	if iss.GetRiskBand() != "" {
		fact("Risk", fmt.Sprintf("%.0f (%s)", iss.GetRiskScore(), iss.GetRiskBand()))
	}
	fact("Vulnerability", iss.GetVulnerabilityId())
	fact("Package", iss.GetPurl())
	fact("Place", iss.GetLocationPath())
	fact("Application", iss.GetAppName())
	fact("Team", iss.GetTeam())
	fact("Owner in Rampart", owner)
	out := blocksOf(cut(strings.TrimSpace(iss.GetDescription()), maxText))
	if len(facts.text) > 0 {
		out = append(out, facts)
	}
	if u := iss.GetFindingUrl(); strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
		out = append(out, block{kind: "link", text: []string{"Open it in Rampart"}, link: u})
	}
	return out
}

// plain is a comment of Jira as a text. A message holds it as a text, and version 3 of the API as a document.
func plain(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	type node struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Content []node `json:"content"`
	}
	var doc node
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	var b strings.Builder
	var walk func(node)
	walk = func(n node) {
		b.WriteString(n.Text)
		if n.Type == "hardBreak" {
			b.WriteByte('\n')
		}
		for _, c := range n.Content {
			walk(c)
		}
		if n.Type == "paragraph" || n.Type == "codeBlock" || n.Type == "heading" {
			b.WriteByte('\n')
		}
	}
	walk(doc)
	return strings.TrimSpace(b.String())
}
