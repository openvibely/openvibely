package service

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// ChannelContext describes the original conversation separately from the
// actual reply route. The model never supplies routing keys or a principal.
func (r *ChannelMessageRouter) ChannelContext(ctx context.Context, project string) string {
	if r == nil || r.connections == nil || r.task == "" || project == "" {
		return ""
	}
	ctx = r.projectContext(ctx)
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || p.UserID == "" {
		return ""
	}
	original, err := r.connections.Origin(ctx, "task", r.task)
	if err != nil || original.Project != project || original.Assignment == 0 || original.Sender == "" || original.Conversation == "" || !(channel.IsBot(original.Provider) || original.Provider == "email" || original.Provider == "x") {
		return ""
	}
	if r.requireProject(ctx, project, authz.Edit) != nil {
		return ""
	}
	info := map[string]any{"origin": original.Provider, "execution_source": models.TaskOriginWeb, "automatic_reply": false, "original_conversation_available": false}
	if live, err := r.connections.Resolve(ctx, project, original.Provider, original.ConnectionID); err == nil {
		if o, current := original.WithCurrentRevision(live); current {
			o.Principal = p.UserID
			if name, dest, err := r.connections.ConversationInfo(ctx, o); err == nil {
				_, info["original_conversation_available"] = r.replyTargetForOrigin(original)
				name, dest = strings.TrimSpace(name), strings.TrimSpace(dest)
				if name != "" && name != o.Account && name != o.ConnectionID && name != o.Scope {
					info["connection"] = name
				}
				if dest != "" && dest != o.AdmissionTarget && dest != o.Conversation && dest != o.Sender {
					info["channel"] = dest
				}
				if o.Provider == "email" && (o.EmailVerified || r.authOff) {
					info["sender"] = o.Sender
					info["subject"] = o.EmailSubject
				}
			}
		}
	}
	if o, err := r.workOrigin(ctx); err == nil && o.Project == project && o.Principal == p.UserID && o.ConnectionID != "" {
		info["execution_source"] = o.Provider
		if live, err := r.connections.Resolve(ctx, project, o.Provider, o.ConnectionID); err == nil {
			if current, ok := o.WithCurrentRevision(live); ok {
				enabled, known := r.manager.AutomaticReplies(current)
				info["automatic_reply"] = known && enabled && r.connections.CanAutoReply(ctx, current)
			}
		}
	}
	data, _ := json.Marshal(info)
	return string(data)
}
