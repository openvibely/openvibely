package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/mail"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-msgauth/dkim"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
)

// Verify the original bytes, never sender-controlled Authentication-Results.
// Require the From domain itself to sign the body and task-defining headers.
func (s *EmailService) verifyEmail(ctx context.Context, raw []byte, header mail.Header, sender string) (map[string]bool, error) {
	poll, ok := ctx.Value(mailboxKey{}).(mailboxPoll)
	if !ok || !channel.ValidAddress(sender) || len(header["From"]) != 1 || len(header["Message-Id"]) != 1 || normalizeEmailMessageID(header.Get("Message-ID")) == "" {
		return nil, nil
	}
	domain := strings.SplitN(sender, "@", 2)[1]
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lookup := s.emailLookupTXT
	if lookup == nil {
		lookup = net.DefaultResolver.LookupTXT
	}
	results, err := dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{MaxVerifications: 5, LookupTXT: func(name string) ([]string, error) {
		if !strings.HasSuffix(strings.ToLower(strings.TrimSuffix(name, ".")), "._domainkey."+domain) {
			return nil, nil
		}
		return lookup(ctx, name)
	}})
	if err != nil && !errors.Is(err, dkim.ErrTooManySignatures) {
		return nil, err
	}
	var transient error
	for _, v := range results {
		if !strings.EqualFold(v.Domain, domain) {
			continue
		}
		if dkim.IsTempFail(v.Err) {
			transient = v.Err
		}
		if v.Err != nil {
			continue
		}
		signed := map[string]bool{}
		for _, key := range v.HeaderKeys {
			signed[strings.ToLower(key)] = true
		}
		valid := signed["from"] && signed["message-id"]
		for _, key := range []string{"Subject", "Content-Type", "Content-Transfer-Encoding"} {
			if n := len(header[key]); n > 1 || n == 1 && !signed[strings.ToLower(key)] {
				valid = false
			}
		}
		if !valid {
			continue
		}
		// A genuine signature on mail sent elsewhere must not authorize replay here.
		for _, key := range []string{"To", "Cc"} {
			if !signed[strings.ToLower(key)] || len(header[key]) != 1 {
				continue
			}
			recipients, err := header.AddressList(key)
			if err != nil {
				continue
			}
			for _, to := range recipients {
				if strings.EqualFold(to.Address, poll.c.Account) {
					return signed, nil
				}
			}
		}
	}
	return nil, transient
}

func (s *EmailService) parseSignedEmail(ctx context.Context, msg *imap.Message, section *imap.BodySectionName, skip bool) (EmailInboundMessage, error) {
	body := msg.GetBody(section)
	if body == nil {
		return EmailInboundMessage{}, io.ErrUnexpectedEOF
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		return EmailInboundMessage{}, err
	}
	// Use the signed message alone, without IMAP envelope fallbacks.
	original := &imap.Message{Uid: msg.Uid, Body: map[*imap.BodySectionName]imap.Literal{{}: bytes.NewReader(raw)}}
	header, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return EmailInboundMessage{}, err
	}
	from, err := header.Header.AddressList("From")
	if err != nil || len(from) != 1 {
		return EmailInboundMessage{}, channel.ErrEmailSenderDenied
	}
	sender := strings.ToLower(from[0].Address)
	signed, err := s.verifyEmail(ctx, raw, header.Header, sender)
	if err != nil {
		return EmailInboundMessage{}, err
	}
	if signed == nil {
		return EmailInboundMessage{FromAddress: sender}, nil
	}
	in, err := parseIMAPMessage(original, section, skip)
	if !signed["references"] || len(header.Header["References"]) != 1 {
		in.References = ""
	}
	if !signed["in-reply-to"] || len(header.Header["In-Reply-To"]) != 1 {
		in.InReplyTo = ""
	}
	in.verified = err == nil && in.FromAddress == sender
	return in, err
}

func (s *EmailService) emailActor(ctx context.Context, o channel.Origin, sender string) (context.Context, error) {
	r := s.channelMessageRouter
	if r == nil || r.native == nil || r.authOff {
		return ctx, channel.ErrUnavailable
	}
	actor, err := r.native.db.EmailActor(ctx, o, sender)
	if err != nil {
		return ctx, err
	}
	if o.Principal != "" && o.Principal != actor.UserID {
		return ctx, channel.ErrEmailSenderDenied
	}
	return models.WithUserAction(models.WithPrincipal(ctx, actor)), nil
}
