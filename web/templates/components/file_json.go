package components

import (
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

// Leave room for the viewer markup below browser HTML parser nesting limits.
const maxJSONPreviewDepth = 256

type jsonPreviewNode struct {
	Label, Value, Kind string
	Count              int
	Children           []jsonPreviewNode
	Branch             bool
}

// fileJSONObjectKeyLabel formats an object member name for display. Quoted JSON
// preserves leading, trailing, and repeated spaces that HTML would collapse.
func fileJSONObjectKeyLabel(key string) string {
	quoted, err := json.Marshal(key)
	if err != nil {
		return key
	}
	return string(quoted)
}

// encoding/json replaces unpaired UTF-16 escapes with U+FFFD, making them
// indistinguishable from a real replacement character. Keep the source view
// in that case, including when the escape occurs in an object key.
func hasUnpairedJSONSurrogate(s string) bool {
	for {
		_, escape, found := strings.Cut(s, `\`)
		if !found || len(escape) == 0 {
			return false
		}
		s = escape[1:] // Consume escaped backslashes as a pair.
		if escape[0] != 'u' || len(s) < 4 {
			continue
		}
		first, err := strconv.ParseUint(s[:4], 16, 16)
		s = s[4:]
		if err != nil || !utf16.IsSurrogate(rune(first)) {
			continue
		}
		if len(s) < 6 || !strings.HasPrefix(s, `\u`) {
			return true
		}
		second, err := strconv.ParseUint(s[2:6], 16, 16)
		if err != nil || utf16.DecodeRune(rune(first), rune(second)) == unicode.ReplacementChar {
			return true
		}
		s = s[6:]
	}
}

// Read tokens rather than unmarshalling to maps: preserve source order and
// numeric precision. The decoder validates JSON nesting; presentation limits
// apply per branch, not to the number of tokens in a valid document.
func fileJSONPreview(content string) (jsonPreviewNode, bool) {
	if hasUnpairedJSONSurrogate(content) {
		return jsonPreviewNode{}, false
	}
	d := json.NewDecoder(strings.NewReader(content))
	d.UseNumber()
	var read func(string, int) (jsonPreviewNode, bool)
	read = func(label string, depth int) (jsonPreviewNode, bool) {
		n := jsonPreviewNode{Label: label}
		token, err := d.Token()
		if err != nil {
			return n, false
		}
		delimiter, branch := token.(json.Delim)
		if !branch {
			b, err := json.Marshal(token)
			n.Value = string(b)
			n.Kind = "keyword"
			switch token.(type) {
			case string:
				n.Kind = "string"
			case json.Number:
				n.Kind = "number"
			}
			return n, err == nil
		}
		if delimiter != '{' && delimiter != '[' {
			return n, false
		}
		if depth >= maxJSONPreviewDepth {
			// Browsers flatten deeply nested HTML. Show the whole source instead.
			return n, false
		}
		n.Branch = true
		n.Value = "Array"
		if delimiter == '{' {
			n.Value = "Object"
		}
		for d.More() {
			key := strconv.Itoa(n.Count)
			if delimiter == '{' {
				t, err := d.Token()
				if err != nil {
					return n, false
				}
				var ok bool
				key, ok = t.(string)
				if !ok {
					return n, false
				}
				key = fileJSONObjectKeyLabel(key)
			}
			child, ok := read(key, depth+1)
			if !ok {
				return n, false
			}
			n.Count++
			if len(n.Children) < 200 {
				n.Children = append(n.Children, child)
			}
		}
		end, err := d.Token()
		return n, err == nil && ((delimiter == '{' && end == json.Delim('}')) || (delimiter == '[' && end == json.Delim(']')))
	}
	node, ok := read("", 0)
	if !ok {
		return node, false
	}
	_, err := d.Token()
	return node, err == io.EOF
}
