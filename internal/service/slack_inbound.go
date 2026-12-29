package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/slack-go/slack"
)

// Never persist download links or thumbnails. Resolve native file IDs with
// the receiving installation's credentials on each attempt.
type slackInboundPayload struct {
	BotID, TeamID, ChannelID, ThreadTS, UserID, EventKey, Text string
	FileIDs                                                    []string `json:",omitempty"`
}

var slackFileIDPattern = regexp.MustCompile(`^F[A-Z0-9]+$`)
var slackFilePathPattern = regexp.MustCompile(`^/files-(?:pri|tmb)/(T[A-Z0-9]+)-(F[A-Z0-9]+)[/-]`)

func (msg slackIncomingMessage) inboundPayload() slackInboundPayload {
	p := slackInboundPayload{BotID: msg.BotID, TeamID: msg.TeamID, ChannelID: msg.ChannelID, ThreadTS: msg.ThreadTS, UserID: msg.UserID, EventKey: msg.EventKey, Text: msg.Text}
	for _, file := range msg.Files {
		id := file.ID
		if id == "" {
			// Image blocks can supply a Slack file path without a distinct ID.
			if u, err := url.Parse(file.URLPrivate); err == nil && u.Scheme == "https" && u.Hostname() == "files.slack.com" {
				if m := slackFilePathPattern.FindStringSubmatch(u.Path); m != nil && m[1] == msg.TeamID {
					id = m[2]
				}
			}
		}
		// An invalid reference remains an explicit failure, never a text-only turn.
		if !slackFileIDPattern.MatchString(id) {
			id = ""
		}
		if !slices.Contains(p.FileIDs, id) {
			p.FileIDs = append(p.FileIDs, id)
			if len(p.FileIDs) > slackMaxFilesPerMessage {
				break
			}
		}
	}
	return p
}

func (msg slackIncomingMessage) validSlackRoute() bool {
	fields := strings.Split(msg.EventKey, "|")
	return len(fields) == 4 && fields[0] == msg.TeamID && fields[1] == msg.ChannelID && fields[3] == msg.UserID && slackThreadPattern.MatchString(fields[2]) &&
		slackUserTargetPattern.MatchString(msg.UserID) && msg.UserID != msg.BotID && slackNativeTargetPattern.MatchString(msg.ChannelID) && slackThreadPattern.MatchString(msg.ThreadTS)
}

func (s *SlackService) resumeSlack(ctx context.Context, e channel.Event, payload []byte) bool {
	var p slackInboundPayload
	if json.Unmarshal(payload, &p) != nil || strings.TrimSpace(p.Text) == "" && len(p.FileIDs) == 0 {
		failInbound(ctx, "invalid payload", true)
		return false
	}
	msg := slackIncomingMessage{BotID: p.BotID, TeamID: p.TeamID, ChannelID: p.ChannelID, ThreadTS: p.ThreadTS, UserID: p.UserID, EventKey: p.EventKey, Text: p.Text, Source: "slack"}
	i, o := s.installation, e.Origin
	actor, ok := models.PrincipalFromContext(ctx)
	if i == nil || i.connection == "" || i.connection != o.ConnectionID || i.lease == "" || i.lease != e.Lease || i.team != o.Scope || i.bot != o.Account ||
		!ok || actor.UserID != o.Principal || o.Principal == "" || ctx.Value(botProjectKey{}) != o.Project || ctx.Value(botDeliveryKey{}) != e ||
		o.Project == "" || !msg.matchesSlackEvent(e) {
		failInbound(ctx, "invalid original admission", true)
		return false
	}
	if len(p.FileIDs) > slackMaxFilesPerMessage {
		failInbound(ctx, "invalid payload", true)
		return false
	}
	for _, id := range p.FileIDs {
		if !slackFileIDPattern.MatchString(id) {
			failInbound(ctx, "invalid payload", true)
			return false
		}
		file, err := s.resolveSlackFileInfo(ctx, slackIncomingFile{ID: id})
		if err != nil {
			var apiErr slack.SlackErrorResponse
			if errors.As(err, &apiErr) && apiErr.Err == "file_deleted" {
				failInbound(ctx, "attachment deleted", true)
			} else {
				failInbound(ctx, "attachment download failed", false)
			}
			return false
		}
		if file.ID != id || file.Size > slackMaxFileSize {
			failInbound(ctx, "invalid payload", true)
			return false
		}
		msg.Files = append(msg.Files, file)
	}
	if ctx.Err() != nil {
		return false
	}
	handed := false
	s.processIncomingMessageWithHandoff(ctx, msg, func() { handed = true }, true)
	if !handed {
		failInbound(ctx, "chat handoff failed", false)
	}
	return handed
}

func (msg slackIncomingMessage) matchesSlackEvent(e channel.Event) bool {
	route, o := msg.botMessage(), e.Origin
	return msg.validSlackRoute() && e.Kind == "message" && route.id == e.ID &&
		route.provider == o.Provider && route.scope == o.Scope && route.account == o.Account &&
		route.sender == o.Sender && route.conversation == o.Conversation && route.parent == o.Parent &&
		route.kind == o.TargetKind && route.kind == e.TargetKind && route.target == o.AdmissionTarget && route.target == e.Route
}
