// Package taskmention handles inline task references in user-authored messages.
package taskmention

import (
	"regexp"
	"strings"
	"unicode"
)

// Keep this grammar aligned with web/assets/task-mentions.js.
var tokens = regexp.MustCompile(`\[([^\[\]\r\n]{1,512})\]\(ov://task/(?:([a-zA-Z0-9_-]{1,128})/)?([a-zA-Z0-9_-]{1,128})\)|\]\(ov://task/`)

type Part struct {
	Text    string
	ID      string
	Project string
}

func Parse(s string) (parts []Part, malformed bool) {
	if !strings.Contains(s, "](ov://task/") {
		return []Part{{Text: s}}, false
	}
	last := 0
	for _, m := range tokens.FindAllStringSubmatchIndex(s, -1) {
		if m[2] < 0 {
			malformed = true
			continue
		}
		if m[0] > last {
			parts = append(parts, Part{Text: s[last:m[0]]})
		}
		part := Part{Text: s[m[2]:m[3]], ID: s[m[6]:m[7]]}
		if m[4] >= 0 {
			part.Project = s[m[4]:m[5]]
		}
		parts = append(parts, part)
		last = m[1]
	}
	if last < len(s) {
		parts = append(parts, Part{Text: s[last:]})
	}
	return parts, malformed
}

// UserSpan indexes the original text including the leading @.
type UserSpan struct{ Start, End int }

// Skip code and task links before matching usernames. Some hosted accounts
// use an email as their username, so never resolve just its local part.
var userTokens = regexp.MustCompile("(?s)```.*?```|`[^`\\n]*`|" + tokens.String() + `|(?:^|[\s(\[{,:;!?])@([\pL\pN_.+-]+(?:@[\pL\pN_.-]+)?)`)

func UserSpans(text string) []UserSpan {
	if !strings.Contains(text, "@") {
		return nil
	}
	var spans []UserSpan
	for _, match := range userTokens.FindAllStringSubmatchIndex(text, -1) {
		start, end := match[len(match)-2], match[len(match)-1]
		if start >= 0 {
			spans = append(spans, UserSpan{start - 1, end})
		}
	}
	return spans
}

func Label(title string) string {
	title = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune("[]\\\u2028\u2029", r) {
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

// Readable keeps internal task IDs out of plain-text titles and previews.
func Readable(s string) string {
	if !strings.Contains(s, "](ov://task/") {
		return s
	}
	parts, _ := Parse(s)
	var b strings.Builder
	for _, p := range parts {
		if p.ID != "" {
			b.WriteByte('@')
		}
		b.WriteString(p.Text)
	}
	return b.String()
}

// A tool message may quote the exact task marker it received from Prompt.
var promptMarker = regexp.MustCompile(`\[Task: ([^\[\]\r\n]{1,256}), task_id=((?:r-[0-9a-f]{16}-)?[0-9a-f]{32})\]`)

func LinksFromPrompt(text string) string {
	if !strings.Contains(text, "[Task: ") {
		return text
	}
	return promptMarker.ReplaceAllString(text, "[$1](ov://task/$2)")
}

// Prompt is only used on the model-facing copy. Keep the link in storage.
func Prompt(s string) string { return PromptWithResolver(s, nil) }

// PendingProject marks a transferred link whose owning computer was unavailable.
// Its raw task ID must never be presented as a local tool target.
const PendingProject = "pending-"

func PromptWithResolver(s string, resolve func(Part) string) string {
	if !strings.Contains(s, "](ov://task/") {
		return s
	}
	parts, _ := Parse(s)
	var b strings.Builder
	for _, p := range parts {
		if p.ID == "" {
			b.WriteString(p.Text)
			continue
		}
		if strings.HasPrefix(p.Project, PendingProject) {
			if resolve == nil {
				p.ID = ""
			} else {
				p.ID = resolve(p)
			}
		}
		if p.ID == "" {
			b.WriteString("@" + p.Text)
		} else {
			b.WriteString("[Task: " + Label(p.Text) + ", task_id=" + p.ID + "]")
		}
	}
	return b.String()
}
