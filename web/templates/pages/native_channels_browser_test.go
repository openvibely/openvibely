package pages

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestNativeChannelsBrowser(t *testing.T) {
	v := defaultChannelsSettingsView("p")
	v.NativeAvailable = true
	var empty bytes.Buffer
	require.NoError(t, OutboundTargetsSection("p", nil, nil, false, "", service.NativeAccount{Connection: channel.Connection{Provider: "email", Enabled: true}}, service.NativeAccount{Connection: channel.Connection{Provider: "email"}, Assignment: channel.Assignment{Active: true}}).Render(context.Background(), &empty))
	require.Contains(t, empty.String(), `<option value="email" disabled>Email</option>`)
	for i, id := range []string{"one", "two"} {
		v.NativeAccounts = append(v.NativeAccounts, service.NativeAccount{Status: []string{"Authentication failed", "Reconnecting"}[i], Connection: channel.Connection{ID: id, DisplayName: id + "@example.org", Provider: "email", Enabled: true}, Assignment: channel.Assignment{Active: true}})
	}
	var buf bytes.Buffer
	require.NoError(t, SettingsContent(v).Render(context.Background(), &buf))
	require.NotContains(t, buf.String(), "email_config_modal")
	require.Contains(t, buf.String(), ">Authentication failed</span>")
	require.Contains(t, buf.String(), ">Reconnecting</span>")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.FileServer(http.Dir("../../static/dist")).ServeHTTP(w, r)
			return
		}
		w.Write([]byte(`<!doctype html><meta name="viewport" content="width=device-width"><link rel="stylesheet" href="/app.css"><link rel="stylesheet" href="/app-utilities.css"><body>` + buf.String()))
	}))
	defer s.Close()
	runComposerFocusCDP(t, chatNavigationChromePath(t), s.URL, "channels", func(b *composerFocusCDP) {
		b.waitFor("render", `document.readyState`, "complete")
		require.Equal(t, "ok", b.evaluate(`(()=>{const f=document.getElementById('outbound-target-add-form'),p=f.elements.platform,m=f.elements.mailbox;if(p.querySelector('option[value=email]').disabled)return 'email disabled';p.value='email';p.dispatchEvent(new Event('change'));if(!m.required||m.disabled||m.checkValidity())return 'empty mailbox accepted';m.value='two';if(!m.checkValidity())return 'mailbox rejected';return 'ok'})()`))
		require.Equal(t, service.ErrMailboxSettingsUnreadable.Error(), b.evaluate(`(()=>{
			const form = document.querySelector('#account-one form');
			const xhr = {status:422, responseText:`+strconv.Quote(service.ErrMailboxSettingsUnreadable.Error())+`};
			new Function('event', form.getAttribute('hx-on::response-error')).call(form, {detail:{xhr}});
			return form.querySelector('output').textContent;
		})()`))
		for _, width := range []int{375, 768, 1280} {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 800, "deviceScaleFactor": 1, "mobile": width < 500}, nil)
			require.Equal(t, "ok", b.evaluate(`(()=>{const d=document.getElementById('email_senders_modal');document.querySelector('[data-channel-type=email] button[onclick*=email_senders_modal]').click();if(!d.open || d.querySelector('.modal-box').getBoundingClientRect().width>innerWidth)return 'sender controls unavailable';d.close();return 'ok'})()`))
			require.Equal(t, "one,two", b.evaluate(`Array.from(document.querySelector('select[name=mailbox]').options,o=>o.value).filter(Boolean).join(',')`))
			require.Equal(t, "ok", b.evaluate(`(()=>{for(const id of ['one','two']){document.querySelector('[data-search-card][data-modal=account-'+id+']').click();const d=document.querySelector('dialog[open]');if(!d || d.querySelector('input[name=connection]').value!==id)return 'wrong account';if(d.querySelector('.modal-box').getBoundingClientRect().width>innerWidth)return 'clipped';d.close()}const g=document.getElementById('add-github');g.showModal();const sel=g.querySelector('select');sel.selectedIndex=1;sel.dispatchEvent(new Event('change'));if(g.querySelector('[name=installation]').disabled)return 'app unavailable';g.close();return 'ok'})()`))
		}
	})
}
