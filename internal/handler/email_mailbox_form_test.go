package handler

import (
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestEmailMailboxForm(t *testing.T) {
	fields := url.Values{"responses_present": {"1"}, "preset": {"custom"}, "imap": {"imap.example.org"}, "smtp": {"smtp.example.org"}, "imap_port": {"999"}, "smtp_port": {"587"}}
	parse := func() (service.NativeChange, error) {
		op := service.NativeChange{ID: "mail"}
		c := echo.New().NewContext(serversRequest("POST", "/channels/account", fields), httptest.NewRecorder())
		err := mailboxForm(c, &op)
		return op, err
	}
	for _, v := range []string{"", "0", "4", "5.1", "999999999999"} {
		fields.Set("poll_seconds", v)
		_, err := parse()
		require.ErrorIs(t, err, service.ErrMailboxInterval)
	}
	fields.Set("poll_seconds", "5")
	op, err := parse()
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, op.Email.PollInterval)
	require.Equal(t, 999, op.Email.IMAPPort)
	require.False(t, *op.EmailSendResponses)
	require.False(t, op.EmailIntakePresent)
	fields.Set("intake_present", "1")
	op, err = parse()
	require.NoError(t, err)
	require.True(t, op.EmailIntakePresent)
	require.False(t, op.Email.SkipAttachments)
	require.False(t, op.Email.MarkExistingSeenOnStart)
	fields.Set("skip_attachments", "on")
	fields.Set("mark_existing_seen_on_start", "on")
	op, err = parse()
	require.NoError(t, err)
	require.True(t, op.Email.SkipAttachments)
	require.True(t, op.Email.MarkExistingSeenOnStart)
	fields.Set("smtp_port", "65536")
	_, err = parse()
	require.Error(t, err)
	fields.Set("preset", "gmail")
	fields.Set("send_responses", "on")
	op, err = parse()
	require.NoError(t, err)
	require.True(t, *op.EmailSendResponses)
	require.Equal(t, "smtp.gmail.com", op.Email.SMTPHost)
	fields = url.Values{}
	op, err = parse()
	require.NoError(t, err)
	require.Nil(t, op.EmailSendResponses)
	require.Zero(t, op.Email.PollInterval)
}
