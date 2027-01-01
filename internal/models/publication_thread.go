package models

import (
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// A destination that already identifies a thread cannot be retargeted.
func (t ChannelTarget) SupportsPublicationThread() bool {
	return t.TargetKind == "channel" && t.ThreadID == "" && (t.Platform == "discord" ||
		t.Platform == "slack" && (strings.HasPrefix(t.TargetID, "C") || strings.HasPrefix(t.TargetID, "G")))
}

var slackPublicationTimestamp = regexp.MustCompile(`^[1-9][0-9]{0,15}\.[0-9]{1,6}$`)
var slackPermalinkTimestamp = regexp.MustCompile(`^p[1-9][0-9]{6,21}$`)

func discordPublicationID(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == s
}

// PublicationThreadID resolves a fixed thread locally. Matching metadata must
// already contain the canonical ID. No links are fetched.
func (t ChannelTarget) PublicationThreadID(input string) (string, error) {
	if !t.SupportsPublicationThread() {
		return "", errors.New("Choose a Slack or Discord channel before setting a thread.")
	}
	id := strings.TrimSpace(input)
	if strings.HasPrefix(id, "https://") {
		u, err := url.Parse(id)
		if err != nil || u.User != nil || u.Port() != "" || u.Fragment != "" {
			return "", errors.New("Enter a valid thread link.")
		}
		host := strings.ToLower(u.Hostname())
		path := strings.Split(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/"), "/")
		switch t.Platform {
		case "slack":
			if !strings.HasSuffix(host, ".slack.com") || len(path) != 3 || path[0] != "archives" || !slackPermalinkTimestamp.MatchString(path[2]) {
				return "", errors.New("Paste a Slack message link or enter the thread timestamp.")
			}
			q, err := url.ParseQuery(u.RawQuery)
			if err != nil || len(q["thread_ts"]) > 1 || len(q["cid"]) > 1 {
				return "", errors.New("Enter a valid Slack thread link.")
			}
			if path[1] != t.TargetID || q.Has("cid") && q.Get("cid") != t.TargetID {
				return "", errors.New("The Slack link must belong to the selected channel.")
			}
			// A copied reply links to the reply timestamp, with its root in thread_ts.
			if q.Has("thread_ts") {
				id = q.Get("thread_ts")
			} else {
				stamp := path[2][1:]
				id = stamp[:len(stamp)-6] + "." + stamp[len(stamp)-6:]
			}
		case "discord":
			// Discord uses the thread as the channel in a link to a reply.
			// The sender checks its parent against the selected channel at dispatch.
			discordHost := host == "discord.com" || host == "canary.discord.com" || host == "ptb.discord.com"
			if !discordHost || (len(path) != 3 && len(path) != 4) || path[0] != "channels" ||
				!discordPublicationID(path[1]) || !discordPublicationID(path[2]) ||
				len(path) == 4 && !discordPublicationID(path[3]) {
				return "", errors.New("Paste a Discord thread link or enter a numeric thread ID.")
			}
			id = path[2]
			if id == t.TargetID && len(path) == 4 {
				// A thread started from a channel message shares its starter's ID.
				id = path[3]
			}
		}
	}
	if t.Platform == "slack" && !slackPublicationTimestamp.MatchString(id) {
		return "", errors.New("Enter a Slack thread timestamp such as 1734567890.123456 or a Slack message link.")
	}
	if t.Platform == "discord" && (!discordPublicationID(id) || id == t.TargetID) {
		return "", errors.New("Enter a Discord thread ID or link within the selected channel.")
	}
	return id, nil
}
