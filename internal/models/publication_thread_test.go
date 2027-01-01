package models

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublicationThreadID(t *testing.T) {
	slack := ChannelTarget{Platform: "slack", TargetKind: "channel", TargetID: "C123"}
	discord := ChannelTarget{Platform: "discord", TargetKind: "channel", TargetID: "111"}
	const post = "https://team.slack.com/archives/C123/p1734567890123456"
	const reply = "https://discord.com/channels/555/222/333"
	for _, test := range []struct {
		target      ChannelTarget
		input, want string
	}{
		{slack, " 1734567890.123456 ", "1734567890.123456"},
		{slack, post, "1734567890.123456"},
		{slack, post + "?thread_ts=1734500000.000001&cid=C123", "1734500000.000001"},
		{slack, post + "?thread_ts=", ""},
		{slack, post + "?thread_ts=123.456&thread_ts=123.457", ""},
		{slack, post + "?cid=C456", ""},
		{slack, "https://team.slack.com/archives/C456/p1734567890123456", ""},
		{slack, "https://example.org/archives/C123/p1734567890123456", ""},
		{slack, "https://team.slack.com/archives/C123/p123", ""},
		{slack, reply, ""},
		{slack, "not a timestamp", ""},
		{discord, "222", "222"},
		{discord, "https://discord.com/channels/555/222", "222"},
		{discord, reply, "222"},
		{discord, "https://discord.com/channels/555/111/222", "222"},
		{discord, "https://discord.com/channels/555/111", ""},
		{discord, "https://discord.com/channels/@me/222/333", ""},
		{discord, "https://example.org/channels/555/222/333", ""},
		{discord, post, ""},
		{discord, "111", ""},
		{discord, "0", ""},
		{discord, "-1", ""},
		{discord, "18446744073709551616", ""},
		{ChannelTarget{Platform: "slack", TargetKind: "user", TargetID: "U123"}, post, ""},
		{ChannelTarget{Platform: "slack", TargetKind: "channel", TargetID: "D123"}, "123.456", ""},
		{ChannelTarget{Platform: "telegram", TargetKind: "chat", TargetID: "-100"}, "222", ""},
		{ChannelTarget{Platform: "discord", TargetKind: "channel", TargetID: "111", ThreadID: "333"}, "222", ""},
	} {
		id, err := test.target.PublicationThreadID(test.input)
		if test.want == "" {
			require.Error(t, err, test.input)
		} else {
			require.NoError(t, err, test.input)
		}
		require.Equal(t, test.want, id, test.input)
	}
}
