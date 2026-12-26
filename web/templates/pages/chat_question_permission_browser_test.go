package pages

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func runChatQuestionBrowser(t *testing.T, requests []*events.ChatInputRequestEvent, name string, check func(*composerFocusCDP)) {
	t.Helper()
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/chat/input-requests" {
			_ = ChatInputRequestCards(requests).Render(r.Context(), w)
			return
		}
		if r.URL.Path != "/chat" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := Chat([]models.Project{{ID: "project", Name: "Project"}}, "project", nil, nil, nil, nil, requests, false, false, 20).Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/chat", name, check)
}

func TestBrowserFunctional_ChatQuestionKeyboardAdvance(t *testing.T) {
	requests := []*events.ChatInputRequestEvent{{ID: "question", ProjectID: "project", Questions: []events.ChatInputRequestQuestion{
		{ID: "scope", Question: "What should I update?", Options: []events.ChatInputRequestOption{{Label: "Tests"}, {Label: "Docs"}}},
		{ID: "checks", Question: "What should I run?", Options: []events.ChatInputRequestOption{{Label: "All"}, {Label: "Focused"}}},
	}}}
	runChatQuestionBrowser(t, requests, "question-keyboard", func(b *composerFocusCDP) {
		b.waitFor("question ready", `String(!!window._chatInputRequestClickBound && !!document.querySelector('[data-chat-input-option]') && !document.querySelector('#chat-messages[data-transcript-hydrating]'))`, "true")
		// Check synchronously, before Tab or a held key can move to another option.
		if result := b.evaluateAwait(`(async () => {
			const card = document.querySelector('[data-chat-input-request-id]');
			const option = label => card.querySelector('[data-option-label="' + label + '"]');
			function press(button, key, repeat = false) {
				button.focus();
				button.dispatchEvent(new KeyboardEvent('keydown', {key, repeat, bubbles:true, cancelable:true}));
			}
			option('Tests').click();
			if (card.dataset.currentQuestionIndex !== '0') return 'missing pointer feedback';
			option('Tests').click();
			if (card.dataset.currentQuestionIndex !== '0') return 'double click skipped feedback';
			press(option('Docs'), 'Enter');
			if (card.dataset.currentQuestionIndex !== '1' || document.activeElement !== option('All')) return 'missing focus';
			press(document.activeElement, 'Enter', true);
			const submit = card.querySelector('[data-chat-input-nav="submit"]');
			if (!submit.disabled || window.chatInputRequestAnswers(card).length !== 1) return 'held key answered twice';
			press(option('Focused'), ' ');
			if (submit.disabled || card.dataset.submitted || window.chatInputRequestAnswers(card).map(a => a.label).join() !== 'Docs,Focused') return 'wrong answers';
			card.querySelector('[data-chat-input-nav="previous"]').click();
			option('Docs').click();
			if (card.dataset.currentQuestionIndex !== '1' || option('Focused').getAttribute('aria-pressed') !== 'true' || card.dataset.submitted) return 'review did not return to saved answer';
			card.querySelector('[data-chat-input-nav="previous"]').click();
			option('Tests').click();
			if (card.dataset.currentQuestionIndex !== '0') return 'changed answer skipped feedback';
			press(card.querySelector('[data-chat-input-custom-option]'), 'Enter');
			await new Promise(resolve => setTimeout(resolve, 350));
			if (!document.activeElement.matches('[data-chat-input-custom-answer]') || card.dataset.currentQuestionIndex !== '0') return 'custom answer skipped';
			press(option('Tests'), ' ');
			if (document.activeElement !== option('Focused')) return 'prior choice lost';
			return 'ok';
		})()`); result != "ok" {
			t.Fatal(result)
		}
	})
}

func TestBrowserFunctional_ChatQuestionPermissionPreservesAnswer(t *testing.T) {
	requests := []*events.ChatInputRequestEvent{{ID: "question", ProjectID: "project", Questions: []events.ChatInputRequestQuestion{{ID: "choice", Question: "Choose an option", Options: []events.ChatInputRequestOption{{Label: "Keep answer"}, {Label: "Other answer"}}}}}}
	runChatQuestionBrowser(t, requests, "question-permission", func(b *composerFocusCDP) {
		// The layout defines window.showToast after the chat markup, so stubbing it before parsing completes gets overwritten.
		b.waitFor("chat initialized", `String(document.readyState!=='loading' && !!window._chatInputRequestClickBound && !!document.querySelector('[data-chat-input-option]') && !document.querySelector('#chat-messages[data-transcript-hydrating]'))`, "true")
		b.evaluate(`window.permissionToasts=[];window.showToast=(m)=>permissionToasts.push(m);window.realFetch=window.fetch;window.fetch=(url,opts)=>String(url).includes('/answer')?Promise.resolve(new Response(JSON.stringify({message:'Editor access required'}),{status:403,headers:{'X-OpenVibely-Permission-Denied':'true'}})):realFetch(url,opts);'ready'`)
		b.click(`[data-option-label="Keep answer"]`)
		b.evaluate(`window.questionCard=document.querySelector('[data-chat-input-request-id]');window.questionStatus=questionCard.querySelector('[role="status"]');window.oldQuestionStatus=questionStatus.textContent;window.oldQuestionClass=questionStatus.className;'ready'`)
		b.click(`[data-chat-input-nav="submit"]`)
		b.waitFor("permission toast", `String(permissionToasts.length)`, "1")
		b.waitFor("answer restored", `String(!questionCard.hasAttribute('data-submitted') && questionStatus.textContent===oldQuestionStatus && questionStatus.className===oldQuestionClass && !questionCard.querySelector('[data-chat-input-nav="submit"]').disabled)`, "true")
		if result := b.evaluate(`permissionToasts[0]==='Editor access required' && questionCard.querySelector('[data-option-label="Keep answer"]').getAttribute('aria-pressed')==='true'?'ok':'answer lost'`); result != "ok" {
			t.Fatal(result)
		}
	})
}
