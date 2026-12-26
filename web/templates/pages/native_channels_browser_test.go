package pages

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestNativeChannelsBrowser(t *testing.T) {
	v := defaultChannelsSettingsView("p")
	v.NativeAvailable = true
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
		for _, width := range []int{375, 768, 1280} {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 800, "deviceScaleFactor": 1, "mobile": width < 500}, nil)
			require.Equal(t, "ok", b.evaluate(`(()=>{const d=document.getElementById('email_senders_modal');document.querySelector('[data-channel-type=email] button[onclick*=email_senders_modal]').click();if(!d.open || d.querySelector('.modal-box').getBoundingClientRect().width>innerWidth)return 'sender controls unavailable';d.close();return 'ok'})()`))
			require.Equal(t, "one,two", b.evaluate(`Array.from(document.querySelector('select[name=mailbox]').options,o=>o.value).filter(Boolean).join(',')`))
			require.Equal(t, "ok", b.evaluate(`(()=>{for(const id of ['one','two']){document.querySelector('[data-search-card][data-modal=account-'+id+']').click();const d=document.querySelector('dialog[open]');if(!d || d.querySelector('input[name=connection]').value!==id)return 'wrong account';if(d.querySelector('.modal-box').getBoundingClientRect().width>innerWidth)return 'clipped';d.close()}const g=document.getElementById('add-github');g.showModal();const sel=g.querySelector('select');sel.selectedIndex=1;sel.dispatchEvent(new Event('change'));if(g.querySelector('[name=installation]').disabled)return 'app unavailable';g.close();return 'ok'})()`))
		}
	})
}
