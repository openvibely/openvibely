package channel

import "slices"

// XOptions records consent independently of project permissions. Both must
// allow an action before an approval can be requested or used.
type XOptions struct {
	Intake, Responses, WrittenApproval, AutomationConsent bool
	DMOptIn, ReplyOptIn                                   []string
	Scopes                                                []string
}

func (v XOptions) Allows(a Action) bool {
	has := func(s string) bool { return slices.Contains(v.Scopes, s) }
	switch a.Operation {
	case "timeline", "search":
		return has("tweet.read")
	case "bookmarks":
		return has("bookmark.read")
	}
	if !v.AutomationConsent {
		return false
	}
	switch a.Operation {
	case "ingest":
		return v.Intake && has("tweet.read")
	case "reply":
		return v.Intake && (v.Responses || a.IsOriginalReply()) && v.WrittenApproval && has("tweet.write") && slices.Contains(v.ReplyOptIn, a.Origin.Sender)
	case "send":
		if a.Kind == "user" {
			return has("dm.read") && has("dm.write") && slices.Contains(v.DMOptIn, a.Target)
		}
		return has("tweet.write")
	case "media":
		return has("tweet.write") && has("media")
	case "thread", "quote", "repost":
		return has("tweet.write")
	case "bookmark", "unbookmark":
		return has("bookmark.write")
	case "follow", "unfollow":
		return has("follows.write")
	}
	return false
}
