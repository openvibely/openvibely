package remote

import (
	"encoding/json"
	"testing"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/stretchr/testify/require"
)

func TestLiveEventActorSurvivesRemoteForwarding(t *testing.T) {
	const user = "1234567890abcdef1234567890abcdef"
	var task events.TaskEvent
	var chat events.ChatEvent
	c := Conn{serverID: "0123456789abcdef", userID: "local-viewer", hub: &Hub{OnTask: func(e events.TaskEvent) { task = e }, OnChat: func(e events.ChatEvent) { chat = e }}}
	for _, actor := range []string{user, ""} {
		for name, ev := range map[string]any{"task_status_changed": events.TaskEvent{Type: events.TaskStatusChanged, ActorUserID: actor}, "chat_new_message": events.ChatEvent{Type: events.ChatNewMessage, ActorUserID: actor}} {
			data, err := json.Marshal(ev)
			require.NoError(t, err)
			if actor == "" {
				require.NotContains(t, string(data), "actor_user_id")
			} else {
				require.Contains(t, string(data), `"actor_user_id":"`+actor+`"`)
			}
			c.publish(Frame{Event: name, Data: data})
		}
		require.Equal(t, actor, task.ActorUserID)
		require.Equal(t, actor, chat.ActorUserID)
		require.Equal(t, c.userID, task.RemoteUserID)
		require.Equal(t, c.userID, chat.RemoteUserID)
	}
}
