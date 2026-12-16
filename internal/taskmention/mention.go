// Package taskmention handles inline task references in user-authored messages.
package taskmention

import (
	"regexp"
	"strings"
	"unicode"
)

// Keep this grammar aligned with web/assets/task-mentions.js. Fences and inline
// code are literal, including a fence still being typed in the composer.
var tokens = regexp.MustCompile("(?m)^ {0,3}(`{3,}|~{3,})[^\\n]*|`+|" + `\[([^\[\]\r\n]{1,512})\]\(ov://task/([a-zA-Z0-9_-]{1,128})\)|\]\(ov://task/`)

type Part struct {
	Text string
	ID   string
}

func Parse(s string) (parts []Part, malformed bool) {
	if !strings.Contains(s, "](ov://task/") {
		return []Part{{Text: s}}, false
	}
	var fence string
	inline, last := 0, 0
	for _, m := range tokens.FindAllStringSubmatchIndex(s, -1) {
		if m[2] >= 0 {
			ticks := s[m[2]:m[3]]
			if fence == "" {
				fence = ticks
				inline = 0
			} else if strings.HasPrefix(ticks, fence) && strings.TrimSpace(s[m[3]:m[1]]) == "" {
				fence = ""
			}
			continue
		}
		if fence != "" {
			continue
		}
		if s[m[0]] == '`' {
			n := m[1] - m[0]
			if inline == 0 {
				inline = n
			} else if inline == n {
				inline = 0
			}
			continue
		}
		if inline != 0 {
			continue
		}
		if m[4] < 0 {
			malformed = true
			continue
		}
		if m[0] > last {
			parts = append(parts, Part{Text: s[last:m[0]]})
		}
		parts = append(parts, Part{Text: s[m[4]:m[5]], ID: s[m[6]:m[7]]})
		last = m[1]
	}
	if last < len(s) {
		parts = append(parts, Part{Text: s[last:]})
	}
	return parts, malformed
}

func Label(title string) string {
	title = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune("[]`\\\u2028\u2029", r) {
			return ' '
		}
		return r
	}, title)
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		return "Untitled task"
	}
	if r := []rune(title); len(r) > 256 {
		return string(r[:255]) + "…"
	}
	return title
}

func Link(title, id string) string { return "[" + Label(title) + "](ov://task/" + id + ")" }

// Prompt is only used on the model-facing copy. Keep the link in storage.
func Prompt(s string) string {
	if !strings.Contains(s, "](ov://task/") {
		return s
	}
	parts, _ := Parse(s)
	var b strings.Builder
	for _, p := range parts {
		if p.ID == "" {
			b.WriteString(p.Text)
		} else {
			b.WriteString("[Task: " + Label(p.Text) + ", task_id=" + p.ID + "]")
		}
	}
	return b.String()
}
