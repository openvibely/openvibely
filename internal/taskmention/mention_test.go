package taskmention

import "testing"

func TestMentionPrompt(t *testing.T) {
	const ref = "[Tab expansion](ov://task/task_123)"
	const marker = "[Task: Tab expansion, task_id=task_123]"
	for _, test := range []struct {
		in, want string
		bad      bool
	}{
		{"`Review " + ref, "`Review " + marker, false},
		{"🙂 " + ref + " / " + ref, "🙂 " + marker + " / " + marker, false},
		{"a@b.org @Tab [x](/tasks/1)", "a@b.org @Tab [x](/tasks/1)", false},
		{"`" + ref + "` " + ref, "`" + marker + "` " + marker, false},
		{"```js\n" + ref + "\n```\n" + ref, "```js\n" + marker + "\n```\n" + marker, false},
		{"~~~\n" + ref, "~~~\n" + marker, false},
		{"[x](ov://task/../a)", "[x](ov://task/../a)", true},
		{Link("[fix] \n`foo`", "abc"), "[Task: fix `foo`, task_id=abc]", false},
	} {
		_, bad := Parse(test.in)
		if got := Prompt(test.in); got != test.want || bad != test.bad {
			t.Errorf("%q => %q malformed=%v", test.in, got, bad)
		}
	}
}
