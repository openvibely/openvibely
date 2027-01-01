package pages

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/pkg/filecontent"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func fileViewerPDF(pageCounts ...int) string {
	pageCount := 1
	if len(pageCounts) > 0 && pageCounts[0] > 0 {
		pageCount = pageCounts[0]
	}
	pageHeights := make([]int, pageCount)
	for index := range pageHeights {
		pageHeights[index] = 600
	}
	return fileViewerPDFWithPageHeights(pageHeights)
}

func fileViewerPDFWithPageHeights(pageHeights []int) string {
	pageCount := len(pageHeights)
	if pageCount == 0 {
		pageHeights = []int{600}
		pageCount = 1
	}
	stream := "BT /F1 18 Tf 72 120 Td (Offline PDF) Tj ET"
	contentObject := pageCount + 3
	fontObject := pageCount + 4
	kids := make([]string, pageCount)
	objects := make([]string, 0, pageCount+4)
	objects = append(objects, "<< /Type /Catalog /Pages 2 0 R >>", "")
	for index, height := range pageHeights {
		pageObject := index + 3
		kids[index] = fmt.Sprintf("%d 0 R", pageObject)
		objects = append(objects, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 %d] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>", height, fontObject, contentObject))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pageCount)
	objects = append(objects, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream), "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	pdf := "%PDF-1.4\n"
	offsets := make([]int, 0, len(objects))
	for index, object := range objects {
		offsets = append(offsets, len(pdf))
		pdf += fmt.Sprintf("%d 0 obj\n%s\nendobj\n", index+1, object)
	}
	xref := len(pdf)
	pdf += fmt.Sprintf("xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		pdf += fmt.Sprintf("%010d 00000 n \n", offset)
	}
	pdf += fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return pdf
}

func TestBrowserFunctional_FileViewers(t *testing.T) {
	const splitEmoji = `{"label":"A\ud83d","other":"A�"}`
	deepJSON := map[string]string{
		"objects.json": strings.Repeat(`{"child":`, 599) + `{"limit":54}` + strings.Repeat("}", 599),
		"arrays.json":  strings.Repeat("[", 600) + "54" + strings.Repeat("]", 600),
		"mixed.json":   strings.Repeat(`{"child":[`, 300) + `{"limit":54,"peer":"<a>&"}` + strings.Repeat(`,55],"other":56}`, 300),
	}
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/fixture-list" {
			_ = components.FilesPanel([]models.FileListItem{{Name: "robot.svg", URL: "/fixture/robot.svg"}, {Name: "document.docx", URL: "/fixture/document.docx"}}).Render(r.Context(), w)
			return
		}
		if r.URL.Path == "/files/abcdef" {
			if r.URL.Query().Get("metadata") == "1" {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"file_name":"generated.html","media_type":"text/html"}`)
			} else if r.URL.Query().Get("view") == "1" {
				_ = components.FilePreview("generated.html", "html", "<button>Generated</button>", r.URL.String()).Render(r.Context(), w)
			} else {
				w.Header().Set("Content-Type", "text/html")
				io.WriteString(w, "<button>Generated</button>")
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/fixture/") {
			name := strings.TrimPrefix(r.URL.Path, "/fixture/")
			kind := components.FilePreviewKind(name)
			text := map[string]string{"example.txt": "const sample = 42;", "labels.json": splitEmoji, "data.json": `{"amount":12345678901234567890,"nested":{"ok":true}}`, "table.csv": "Name,Value\nAlpha,42\n,\nBeta,84", "wide.csv": strings.Repeat("value,", 100) + "outside preview", "unicode.csv": "Name,City\nJosé,Zürich\n李雷,東京\n", "demo.html": "<button id='demo' onclick='this.textContent=\"Clicked\"'>Click</button>", "math.md": "# Report\n\nMath: $x^2$\n\nA readable paragraph."}[name]
			if src, ok := deepJSON[name]; ok {
				text = src
			}
			if r.URL.Query().Get("view") == "1" {
				w.Header().Set("Content-Type", "text/html")
				if name == "document.docx" {
					_ = components.FileDocumentPreview(name, filecontent.DocumentPreview{}, "/fixture/document.docx?download=1").Render(r.Context(), w)
				} else {
					_ = components.FilePreview(name, kind, text, r.URL.String()).Render(r.Context(), w)
				}
				return
			}
			if name == "sample.pdf" || name == "mixed.pdf" {
				w.Header().Set("Content-Type", "application/pdf")
				if name == "mixed.pdf" {
					io.WriteString(w, fileViewerPDF(2))
				} else {
					io.WriteString(w, fileViewerPDF())
				}
				return
			}
			if name == "robot.svg" {
				w.Header().Set("Content-Type", "image/svg+xml")
				io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg" width="200" height="200"><rect width="200" height="200" fill="blue"/></svg>`)
				return
			}
			if name == "demo.html" {
				w.Header().Set("Content-Type", "text/html")
			}
			io.WriteString(w, text)
			return
		}
		if r.URL.Path != "/viewers" {
			w.WriteHeader(204)
			return
		}
		child := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
			_, err := io.WriteString(w, `<div id="mixed-files" data-image-gallery-group><a id="mixed-image" href="/fixture/robot.svg" data-image-gallery-item data-image-name="robot.svg">Robot</a><a id="mixed-pdf" href="/fixture/mixed.pdf" data-file-preview>mixed.pdf</a><a id="mixed-docx" href="/fixture/document.docx" data-file-preview>document.docx</a></div><a id="generated" href="/files/abcdef">Generated artifact</a> <a id="json" data-file-preview href="/fixture/data.json">JSON</a> <a id="labels" data-file-preview href="/fixture/labels.json">Labels</a> <a id="sheet" data-file-preview href="/fixture/table.csv">Sheet</a> <a id="wide-sheet" data-file-preview href="/fixture/wide.csv">Wide sheet</a> <a id="unicode-sheet" data-file-preview href="/fixture/unicode.csv">Unicode sheet</a><a id="pdf" data-file-preview href="/fixture/sample.pdf">PDF</a> <a id="html" data-file-preview href="/fixture/demo.html">HTML</a> <a id="math" data-file-preview href="/fixture/math.md">Math</a>`)
			return err
		})
		_ = layout.Base("Viewers", []models.Project{{ID: "p", Name: "P"}}, "p").Render(templ.WithChildren(r.Context(), child), w)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/viewers", "file-viewers", func(b *composerFocusCDP) {
		b.waitFor("viewer ready", `String(!!window.OVFileViewer)`, "true")

		b.evaluate(`var root=document.createElement("div"); root.id="task-detail-content"; root.dataset.taskId="viewer-task"; var files=document.getElementById("mixed-files"); files.before(root); root.append(files); "ok"`)
		b.click("#mixed-image")
		b.waitFor("single shared file window", `String(document.querySelectorAll('dialog[open]').length===1 && document.querySelector('[data-gallery-count]').textContent==='1 / 3' && !!document.querySelector('[data-gallery-image]').naturalWidth)`, "true")
		b.click("[data-gallery-plus]")
		b.waitFor("image-specific zoom", `document.querySelector('[data-gallery-fit]').getAttribute('aria-label')`, "Fit image (150%)")
		b.click("[data-gallery-next]")
		b.waitFor("PDF replaces image in same window", `String(document.getElementById('image-gallery').open && document.querySelector('[data-gallery-stage]').hidden && !document.querySelector('[data-image-controls]').hidden && document.querySelector('[data-gallery-plus]').hidden && !!document.querySelector('[data-pdf-viewer] canvas') && document.querySelector('[data-gallery-count]').textContent==='2 / 3')`, "true")
		b.click("[data-pdf-page=next]")
		b.waitFor("PDF page navigation does not change file", `document.querySelector('[data-pdf-page-number]').textContent+':'+document.querySelector('[data-gallery-count]').textContent`, "2 / 2:2 / 3")
		b.click("[data-pdf-zoom=in]")
		b.waitFor("PDF has its own download", `String(document.querySelector('[data-gallery-download]').href.includes('mixed.pdf') && document.querySelector('[data-gallery-download]').href.includes('download=1'))`, "true")
		b.evaluate(`window.retainedPDF=document.querySelector('[data-pdf-viewer]'); var files=document.getElementById('mixed-files'); document.dispatchEvent(new CustomEvent('htmx:beforeSwap',{detail:{shouldSwap:true,target:files}})); files.replaceWith(files.cloneNode(true)); 'ok'`)
		b.waitFor("background attachment replacement preserves PDF", `String(document.getElementById('image-gallery').open && document.querySelector('[data-pdf-viewer]')===window.retainedPDF && document.querySelector('[data-pdf-page-number]').textContent==='2 / 2')`, "true")
		b.evaluate(`var root=document.getElementById('task-detail-content'); document.dispatchEvent(new CustomEvent('htmx:beforeSwap',{detail:{shouldSwap:true,target:root}})); root.replaceWith(root.cloneNode(true)); 'ok'`)
		b.waitFor("same task refresh preserves PDF", `String(document.getElementById('image-gallery').open && document.querySelector('[data-pdf-viewer]')===window.retainedPDF && document.querySelector('[data-pdf-page-number]').textContent==='2 / 2')`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowRight"}, nil)
		b.waitFor("right arrow selects DOCX not PDF page", `String(!!document.querySelector('.result-document') && !document.querySelector('[data-pdf-controls]') && !document.querySelector('[data-image-controls]').hidden && document.querySelector('[data-gallery-plus]').hidden && document.querySelector('[data-gallery-count]').textContent==='3 / 3' && document.querySelector('[data-gallery-next]').disabled)`, "true")
		b.waitFor("DOCX download changes", `String(document.querySelector('[data-gallery-download]').href.includes('document.docx'))`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowLeft"}, nil)
		b.waitFor("PDF renderer resets on return", `document.querySelector('[data-pdf-page-number]')?.textContent||''`, "1 / 2")
		b.click("[data-gallery-prev]")
		b.waitFor("image renderer resets on return", `String(!document.querySelector('[data-image-controls]').hidden && !document.querySelector('[data-pdf-viewer]') && document.querySelector('[data-gallery-fit]').getAttribute('aria-label')==='Fit image (100%)')`, "true")
		b.click("[data-gallery-close]")
		b.waitFor("pointer-opened mixed gallery leaves no active opener", `String(!document.getElementById('image-gallery').open && !document.querySelector('[data-gallery-download]').hasAttribute('href') && document.activeElement.id!=='mixed-image')`, "true")
		b.click("#mixed-pdf")
		b.waitFor("PDF reopened before navigation", `String(document.getElementById('image-gallery').open)`, "true")
		b.evaluate(`document.getElementById('task-detail-content').remove(); 'ok'`)
		b.waitFor("page navigation closes viewer", `String(document.getElementById('image-gallery').open)`, "false")
		b.evaluate(`window.OVFileViewer.open('/fixture-list'); 'ok'`)
		b.waitFor("Files list in shared window", `String(!!document.querySelector('[data-files-list]'))`, "true")
		b.click("[data-files-list] [data-file-preview]")
		b.waitFor("Files list image uses image controls", `String(!document.querySelector('[data-image-controls]').hidden && !!document.querySelector('[data-gallery-image]').naturalWidth && document.querySelector('[data-gallery-count]').textContent==='1 / 2')`, "true")
		b.click("[data-gallery-next]")
		b.waitFor("Files list navigation survives replacing list", `String(!!document.querySelector('.result-document') && document.querySelector('[data-gallery-count]').textContent==='2 / 2')`, "true")
		b.click("[data-gallery-close]")
		b.evaluate(`window.OVFileViewer.open('/fixture/document.docx'); 'ok'`)
		b.waitFor("document body loaded", `String(!!document.querySelector('.result-document'))`, "true")
		b.waitFor("single document toolbar", `String(document.querySelector('[data-result-title]').textContent==='document.docx' && !!document.querySelector('.image-gallery-tools a[href*="download=1"]') && !document.querySelector('[data-document-header]'))`, "true")
		b.waitFor("document fills modal", `(()=>{const dialog=document.getElementById('image-gallery'),shell=dialog.querySelector('.file-viewer-shell'),body=dialog.querySelector('[data-result-content]'),article=body.querySelector('.result-document');if(!article)return 'false';const d=dialog.getBoundingClientRect(),s=shell.getBoundingClientRect(),a=article.getBoundingClientRect();return String(Math.abs(d.left-s.left)<1 && Math.abs(d.width-s.width)<1 && Math.abs(d.bottom-s.bottom)<1 && Math.abs((a.left+a.right)/2-d.width/2)<1 && a.width<=1200 && a.left>=68 && getComputedStyle(body).padding==='0px' && getComputedStyle(shell).boxShadow==='none')})()`, "true")
		b.click("[data-file-close]")
		b.waitFor("toolbar cleared on close", `String(document.querySelector('[data-gallery-download]').hidden && !document.querySelector('[data-gallery-download]').hasAttribute('href'))`, "true")

		b.evaluateAwait(`window.ensureConversationRenderer().then(() => "ready")`)
		if got := b.evaluate(`String(typeof window.hljs)`); got != "undefined" {
			t.Fatal("Markdown loaded the file highlighter")
		}
		b.evaluate(`window.OVFileViewer.open('/fixture/example.txt'); 'open'`)
		b.waitFor("text file highlighted on demand", `document.querySelector('#image-gallery [data-file-code][data-highlighted]')?.textContent||''`, "const sample = 42;")
		b.click("[data-file-close]")
		b.evaluate(`window.robotSVG = '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 240 260" width="240" height="260" role="img" aria-label="Friendly robot"><g stroke="#243449" stroke-width="6" stroke-linecap="round" stroke-linejoin="round"><path d="M120 45V25"/><circle cx="120" cy="18" r="9" fill="#ffcc66"/><rect x="45" y="48" width="150" height="105" rx="24" fill="#8bd3ff"/><circle cx="88" cy="90" r="12" fill="#243449"/><circle cx="152" cy="90" r="12" fill="#243449"/><path d="M92 120Q120 144 148 120" fill="none"/><rect x="65" y="165" width="110" height="60" rx="15" fill="#8bd3ff"/><circle cx="120" cy="194" r="10" fill="#ffcc66"/><path d="M65 182L35 200M175 182L210 155" fill="none"/><path d="M90 225V245H75M150 225V245H165" fill="none"/></g></svg>'; window.svgChat = document.createElement('div'); svgChat.className='chat-markdown'; document.body.append(svgChat); svgChat.innerHTML=window.renderChatMarkdown(robotSVG); 'ok'`)
		b.waitFor("robot SVG decoded", `String(!!svgChat.querySelector('img')?.naturalWidth)`, "true")
		b.waitFor("SVG is isolated with source and download", `String(!svgChat.querySelector('svg') && svgChat.querySelector('details code').textContent.trim()===robotSVG && !!svgChat.querySelector('a[download]'))`, "true")
		b.evaluate(`var sibling=document.createElement('a');sibling.href='/fixture/data.json';sibling.dataset.filePreview='';sibling.textContent='JSON';svgChat.querySelector('.chat-svg-preview').append(sibling);window.oldSVGLink=svgChat.querySelector('[data-image-gallery-item]');window.oldSVGURL=oldSVGLink.href;'ok'`)
		b.click(".chat-svg-preview [data-image-gallery-item]")
		b.waitFor("SVG gallery", `String(document.getElementById('image-gallery').open && !!document.querySelector('[data-gallery-image]').naturalWidth)`, "true")
		b.click("[data-gallery-next]")
		b.waitFor("neighbor opens before background remount", `String(!!document.querySelector('[data-json-tree]'))`, "true")
		b.evaluate(`svgChat.remove();'ok'`)
		b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('detached'))))`)
		if got := b.evaluateAwait(`fetch(oldSVGURL).then(()=> 'still live',()=> 'revoked')`); got != "revoked" {
			t.Fatal("detached thumbnail URL was not revoked: " + got)
		}
		b.evaluate(`document.body.append(svgChat);'ok'`)
		b.waitFor("background remount replaces SVG figure", `String(!!svgChat.querySelector('img')?.naturalWidth && svgChat.querySelector('[data-image-gallery-item]')!==oldSVGLink && !oldSVGLink.closest('.chat-svg-preview').querySelector('code'))`, "true")
		b.click("[data-gallery-prev]")
		b.waitFor("gallery snapshot survives moved SVG source", `String(!!document.querySelector('[data-gallery-image]')?.naturalWidth && document.querySelector('[data-gallery-image]').src!==oldSVGURL && document.querySelector('[data-gallery-count]').textContent==='1 / 2')`, "true")
		b.evaluate(`window.snapshotSVGURL=document.querySelector('[data-gallery-image]').src;window.snapshotSVGDownload=document.querySelector('[data-gallery-download]').href;'ok'`)
		if got := b.evaluateAwait(`fetch(snapshotSVGDownload).then(r=>r.text()).then(text=>String(text.trim()===robotSVG))`); got != "true" {
			t.Fatal("original SVG download did not survive remount: " + got)
		}
		b.click("[data-gallery-close]")
		b.waitFor("remounted SVG gallery closes", `String(!document.getElementById('image-gallery').open && !document.querySelector('[data-gallery-download]').hasAttribute('href'))`, "true")
		if got := b.evaluateAwait(`Promise.all([snapshotSVGURL,snapshotSVGDownload].map(url=>fetch(url).then(()=>false,()=>true))).then(results=>String(results.every(Boolean)))`); got != "true" {
			t.Fatal("gallery SVG resources were not released: " + got)
		}
		b.evaluate("svgChat.innerHTML=window.renderChatMarkdown('```svg\\n'+robotSVG+'\\n```'); 'ok'")
		b.waitFor("fenced SVG decoded", `String(!!svgChat.querySelector('img')?.naturalWidth)`, "true")
		b.evaluate(`svgChat.innerHTML=window.renderChatMarkdown(robotSVG.slice(0,-6)); 'ok'`)
		b.waitFor("incomplete SVG remains source", `String(!svgChat.querySelector('img') && svgChat.textContent.includes('<svg'))`, "true")
		b.evaluate(`svgChat.innerHTML=window.renderChatMarkdown(robotSVG); 'ok'`)
		b.waitFor("completed streamed SVG decoded", `String(!!svgChat.querySelector('img')?.naturalWidth)`, "true")
		b.evaluate("svgChat.innerHTML=window.renderChatMarkdown('```html\\n'+robotSVG+'\\n```'); 'ok'")
		b.waitFor("HTML code example stays source", `String(!svgChat.querySelector('img') && !!svgChat.querySelector('code.language-html'))`, "true")
		b.evaluateAwait(`window.renderChatMarkdownAsync('text\n\n'.repeat(12000)+robotSVG,{}).then(fragment=>{svgChat.replaceChildren(fragment);return 'ok'})`)
		b.waitFor("worker-rendered SVG decoded", `String(!!svgChat.querySelector('img')?.naturalWidth)`, "true")
		b.evaluate(`svgChat.innerHTML=window.renderChatMarkdown('<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10" onload="window.svgExecuted=true"><script>window.svgExecuted=true</script><foreignObject><div xmlns="http://www.w3.org/1999/xhtml">unsafe</div></foreignObject><use href="https://example.invalid/external.svg#x"/><rect width="10" height="10" fill="red"/></svg>'); 'ok'`)
		b.waitFor("untrusted SVG decoded safely", `String(!!svgChat.querySelector('img')?.naturalWidth && !window.svgExecuted && !svgChat.querySelector('script,svg,foreignObject'))`, "true")
		if got := b.evaluateAwait(`fetch(svgChat.querySelector('img').src).then(r=>r.text()).then(text=>String(!/onload|<script|foreignObject|https:\/\/example/.test(text)))`); got != "true" {
			t.Fatalf("unsafe SVG image document: %s", got)
		}
		b.evaluate(`svgChat.innerHTML=svgChat.innerHTML; 'restored'`)
		b.waitFor("restored SVG decodes once", `String(svgChat.querySelectorAll('.chat-svg-preview').length===1 && !!svgChat.querySelector('img')?.naturalWidth)`, "true")
		b.evaluateAwait(`new Promise(resolve=>setTimeout(()=>resolve('settled'),100))`)
		if got := b.evaluate(`String(svgChat.querySelectorAll('.chat-svg-preview').length)`); got != "1" {
			t.Fatal("duplicate restored SVG: " + got)
		}
		b.evaluate(`svgChat.remove(); 'ok'`)

		b.waitFor("HTML preview without display metadata", `document.querySelector('.file-html-canvas iframe')?.getAttribute('sandbox')||''`, "allow-scripts")
		b.evaluate(`const canvas=document.querySelector('.file-html-canvas');canvas.outerHTML=canvas.outerHTML;'restored'`)
		b.click(".file-html-canvas button")
		b.waitFor("expanded generated artifact", `String(document.querySelector('[data-file-name]')?.dataset.fileName==='generated.html')`, "true")
		b.click("[data-file-close]")
		for _, scope := range []string{"task-detail-content", "chat-page-root"} {
			b.evaluate(fmt.Sprintf(`var scope=document.createElement('div');scope.id=%q;document.body.append(scope);var before=document.createElement('div');before.innerHTML='<a data-file-preview href="/fixture/data.json">JSON</a>';scope.append(before);var message=document.createElement('div');message.className='chat-markdown';message.append(document.getElementById('generated'),document.querySelector('.file-html-canvas'));scope.append(message);var after=document.createElement('div');after.innerHTML='<a data-file-preview href="/fixture/math.md">Math</a><a data-file-preview href="/files/abcdef?download=1">Duplicate HTML</a>';scope.append(after);'ok'`, scope))
			for _, entry := range []string{".file-html-canvas button", "#generated"} {
				b.click(entry)
				b.waitFor("HTML opens within conversation attachments", `String(document.querySelector('[data-file-name]')?.dataset.fileName==='generated.html' && document.querySelector('[data-gallery-count]').textContent==='2 / 3')`, "true")
				b.click("[data-gallery-prev]")
				b.waitFor("previous attachment from HTML", `String(!!document.querySelector('[data-json-tree]') && document.querySelector('[data-gallery-count]').textContent==='1 / 3')`, "true")
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowRight"}, nil)
				b.waitFor("keyboard returns to HTML", `String(document.querySelector('[data-file-name]')?.dataset.fileName==='generated.html')`, "true")
				b.click("[data-gallery-next]")
				b.waitFor("next attachment from HTML", `String(!!document.querySelector('[data-file-markdown]') && document.querySelector('[data-gallery-count]').textContent==='3 / 3' && document.querySelector('[data-gallery-next]').disabled)`, "true")
				b.click("[data-gallery-close]")
			}
			b.evaluate(`document.body.append(document.getElementById('generated'),document.querySelector('.file-html-canvas'));scope.remove();'ok'`)
		}
		b.evaluateAwait(`window.queryChatVirtualElements ? Promise.resolve('ready') : new Promise(resolve=>{var script=document.createElement('script');script.src='/static/chat-virtual-list.js';script.onload=()=>resolve('ready');document.head.append(script)})`)
		for _, scope := range []string{"task-detail-content", "chat-page-root"} {
			b.evaluate(fmt.Sprintf(`
var virtualScope=document.createElement('div');virtualScope.id=%q;
virtualScope.style.cssText='position:fixed;inset:100px;z-index:10';document.body.append(virtualScope);
var messages=document.createElement('div');messages.id=virtualScope.id==='chat-page-root'?'chat-messages':'task-thread-messages';
messages.style.cssText='height:300px;overflow:auto';messages.dataset.transcriptHydrating='true';messages.setAttribute('data-chat-transcript','');virtualScope.append(messages);
messages.innerHTML='<div data-execution-pair data-exec-status="completed"><div class="chat-markdown" id="offscreen-file"><a data-file-preview href="/fixture/math.md">Math</a></div></div><div style="height:5000px"></div><div id="cold-files"></div><div style="height:5000px"></div><a id="visible-file" data-file-preview href="/fixture/data.json">JSON</a>';
messages.querySelector('[data-execution-pair]').insertAdjacentHTML('beforeend','<div class="stream-tool">Row</div>'.repeat(45));
document.getElementById('offscreen-file').insertAdjacentHTML('beforeend',window.renderChatMarkdown(robotSVG));
window.coldFileRenders=0;
window.installChatVirtualRows(document.getElementById('cold-files'),{models:[{kind:'text',segments:[{type:'text',content:'Paragraph text.\n\n'.repeat(6000)+'[Generated](/files/abcdef) and `+"`[Code](/files/deadbeef)`"+`'}]}]},()=>{window.coldFileRenders++});
window.savedAsyncMarkdown=window.renderChatMarkdownAsync;window.savedSyncMarkdown=window.renderChatMarkdown;
window.largeExtractionCalls=0;
window.renderChatMarkdown=function(text){if(text.length>=64*1024)throw Error('Large extraction must not run synchronously');return savedSyncMarkdown(text)};
window.renderChatMarkdownAsync=function(text){
 if(text.length<64*1024)return savedAsyncMarkdown(text);
 largeExtractionCalls++;
 return savedAsyncMarkdown(text).then(rendered=>new Promise(resolve=>{window.releaseFileExtraction=()=>resolve(rendered)}));
};'ok'`, scope))
			b.waitFor("SVG thumbnail decoded before virtualization", `String(!!document.querySelector('#offscreen-file img')?.naturalWidth)`, "true")
			b.evaluate(`window.detachedSVGURL=document.querySelector('#offscreen-file img').src;messages.removeAttribute('data-transcript-hydrating');messages.scrollTop=messages.scrollHeight;window.refreshVirtualChatRows(messages);'ok'`)
			b.waitFor("offscreen attachment detached", `String(!document.getElementById('offscreen-file') && !!document.querySelector('#cold-files [data-virtual-chat-row]') && coldFileRenders===0)`, "true")
			b.evaluate(`window.fileScrollBefore=messages.scrollTop;'ok'`)
			b.click("#visible-file")
			b.waitFor("requested file opens before large extraction finishes", `String(!!document.querySelector('[data-json-tree]') && document.getElementById('image-gallery').open && largeExtractionCalls===1 && typeof releaseFileExtraction==='function')`, "true")
			b.click("[data-gallery-close]")
			b.evaluate(`releaseFileExtraction();'ok'`)
			b.evaluateAwait(`new Promise(resolve=>setTimeout(()=>resolve('settled'),0))`)
			b.waitFor("late extraction cannot reopen gallery", `String(!document.getElementById('image-gallery').open)`, "true")
			b.click("#visible-file")
			b.waitFor("virtual attachments included in order and extraction cached", `String(!!document.querySelector('[data-json-tree]') && document.querySelector('[data-gallery-count]').textContent==='4 / 4' && largeExtractionCalls===1)`, "true")
			b.click("[data-gallery-prev]")
			b.waitFor("unrendered HTML attachment opens", `String(document.querySelector('[data-file-name]')?.dataset.fileName==='generated.html' && document.querySelector('[data-gallery-count]').textContent==='3 / 4')`, "true")
			b.click("[data-gallery-prev]")
			b.waitFor("detached SVG attachment opens with fresh resource", `String(!!document.querySelector('[data-gallery-image]')?.naturalWidth && document.querySelector('[data-gallery-image]').src!==detachedSVGURL && document.querySelector('[data-gallery-count]').textContent==='2 / 4')`, "true")
			b.evaluate(`window.gallerySVGURL=document.querySelector('[data-gallery-image]').src;window.gallerySVGDownload=document.querySelector('[data-gallery-download]').href;'ok'`)
			if got := b.evaluateAwait(`fetch(gallerySVGDownload).then(r=>r.text()).then(text=>String(text.trim()===robotSVG))`); got != "true" {
				t.Fatal("SVG original download was not preserved: " + got)
			}
			b.click("[data-gallery-prev]")
			b.waitFor("detached attachment opens", `String(!!document.querySelector('[data-file-markdown]') && document.querySelector('[data-gallery-count]').textContent==='1 / 4')`, "true")
			if got := b.evaluateAwait(`Promise.all([gallerySVGURL,gallerySVGDownload].map(url=>fetch(url).then(()=>false,()=>true))).then(results=>String(results.every(Boolean)))`); got != "true" {
				t.Fatal("gallery SVG URLs were not released: " + got)
			}
			b.waitFor("gallery leaves virtualization and scroll intact", `String(!document.getElementById('offscreen-file') && !!document.querySelector('#cold-files [data-virtual-chat-row]') && coldFileRenders===0 && messages.scrollTop===fileScrollBefore)`, "true")
			b.click("[data-gallery-close]")
			b.evaluate(`messages.scrollTop=0;window.refreshVirtualChatRows(messages);'ok'`)
			b.waitFor("remounted SVG thumbnail has fresh URL", `String(!!document.querySelector('#offscreen-file img')?.naturalWidth && document.querySelector('#offscreen-file img').src!==detachedSVGURL)`, "true")
			b.evaluate(`window.renderChatMarkdownAsync=savedAsyncMarkdown;window.renderChatMarkdown=savedSyncMarkdown;delete window.releaseFileExtraction;virtualScope.remove();'ok'`)
		}

		b.click("#json")
		b.waitFor("exact JSON number", `String(document.querySelector('[data-json-tree]')?.textContent.includes('12345678901234567890'))`, "true")
		b.click("[data-file-close]")
		b.click("#labels")
		b.waitFor("split emoji escape preserved in JSON source", `document.querySelector('[data-file-viewer="json"] pre code')?.textContent ?? ""`, splitEmoji)
		download := `fetch(document.querySelector('[data-gallery-download]').href)
			.then(r => r.arrayBuffer()).then(bytes => new Uint8Array(bytes).toString())`
		if got, want := b.evaluateAwait(download), b.evaluate(fmt.Sprintf(`new TextEncoder().encode(%q).toString()`, splitEmoji)); got != want {
			t.Fatalf("JSON download bytes changed: got %s, want %s", got, want)
		}
		b.click("[data-file-close]")
		for name, src := range deepJSON {
			b.evaluate(fmt.Sprintf(`window.OVFileViewer.open('/fixture/%s'); 'ok'`, name))
			b.waitFor(name+" falls back to source", `document.querySelector('[data-file-viewer="json"] pre code')?.textContent ?? ""`, src)
			if got, want := b.evaluateAwait(download), b.evaluate(fmt.Sprintf(`new TextEncoder().encode(%q).toString()`, src)); got != want {
				t.Fatalf("%s download bytes changed", name)
			}
			b.click("[data-file-close]")
		}
		b.click("#sheet")
		b.waitFor("spreadsheet cells", `String(document.querySelector('[data-sheet-grid]')?.textContent.includes('Alpha'))`, "true")
		b.click("[data-sheet-grid] [data-row='1'][data-col='1']")
		b.waitFor("cell selection", `String(!!document.querySelector('[data-sheet-grid] [aria-selected=true]'))`, "true")
		b.click("[data-sheet-grid] [data-row='3'][data-col='1']")
		b.waitFor("original sparse cell address", `document.querySelector('[data-sheet-address]')?.textContent||''`, "B4")
		b.waitFor("original sparse cell value", `document.querySelector('[data-sheet-value]')?.textContent||''`, "84")
		b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('ready'))))`)
		var drag [2]struct{ X, Y float64 }
		points := b.evaluate(`JSON.stringify(['A2','B2'].map(label=>{
			const r=document.querySelector('[data-sheet-grid] [aria-label="'+label+'"]').getBoundingClientRect();
			return {X:r.left+r.width/2,Y:r.top+r.height/2};
		}))`)
		if err := json.Unmarshal([]byte(points), &drag); err != nil {
			t.Fatalf("decode drag points: %v", err)
		}
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": drag[0].X, "y": drag[0].Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
		b.waitFor("drag starts at A2", `document.querySelector('[data-sheet-address]').textContent`, "A2")
		b.evaluate(`(()=>{
			const grid=document.querySelector('[data-sheet-grid]'), query=grid.querySelectorAll;
			window.sheetPaints=0;
			grid.querySelectorAll=function(selector){if(selector==='[data-row][data-col]')window.sheetPaints++;return query.call(this,selector)};
			return 'counting';
		})()`)
		for dx := 1; dx <= 6; dx++ {
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": drag[0].X + float64(dx), "y": drag[0].Y, "buttons": 1}, nil)
		}
		b.waitFor("unchanged drag endpoint avoids repaint", `String(window.sheetPaints)`, "0")
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": drag[1].X, "y": drag[1].Y, "buttons": 1}, nil)
		b.waitFor("changed drag endpoint grows the range", `JSON.stringify([...document.querySelectorAll('[data-sheet-grid] [aria-selected=true]')].map(c=>c.getAttribute('aria-label')))`, `["A2","B2"]`)
		b.waitFor("changed drag endpoint updates the value bar", `document.querySelector('[data-sheet-address]').textContent`, "B2")
		b.evaluateAwait(`(()=>{
			const grid=document.querySelector('[data-sheet-grid]');
			grid.style.maxHeight='90px';
			grid.scrollTop=40;
			return new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('ready'))));
		})()`)
		b.waitFor("drag endpoint is partially scrolled out", `String(document.querySelector('[data-sheet-grid]').scrollTop>28)`, "true")
		var clipped struct{ X, Y float64 }
		clippedPoint := b.evaluate(`(()=>{
			const r=document.querySelector('[data-sheet-grid] [aria-label=B2]').getBoundingClientRect();
			return JSON.stringify({X:r.left+r.width/2,Y:r.bottom-3});
		})()`)
		if err := json.Unmarshal([]byte(clippedPoint), &clipped); err != nil {
			t.Fatalf("decode clipped drag point: %v", err)
		}
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": clipped.X, "y": clipped.Y, "buttons": 1}, nil)
		b.waitFor("unchanged but clipped endpoint is brought into view", `String(document.querySelector('[data-sheet-grid]').scrollTop)`, "28")
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": drag[1].X, "y": drag[1].Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
		b.evaluate(`const grid=document.querySelector('[data-sheet-grid]');delete grid.querySelectorAll;grid.style.maxHeight='';grid.scrollTop=0;delete window.sheetPaints;'clean'`)
		b.click("[data-file-close]")
		b.click("#unicode-sheet")
		b.waitFor("BOM-less UTF-8 spreadsheet cells", `String(document.querySelector('[data-sheet-grid]')?.textContent.includes('Zürich') && document.querySelector('[data-sheet-grid]').textContent.includes('李雷'))`, "true")
		b.evaluate(`window.__copiedText=''; navigator.clipboard.writeText=t=>{window.__copiedText=t;return Promise.resolve()}; 'ok'`)
		b.click("[data-sheet-grid] [data-row='1'][data-col='1']")
		b.waitFor("UTF-8 cell address", `document.querySelector('[data-sheet-address]')?.textContent||''`, "B2")
		b.waitFor("UTF-8 displayed cell value", `document.querySelector('[data-sheet-value]')?.textContent||''`, "Zürich")
		b.click("[data-sheet-copy]")
		b.waitFor("UTF-8 copied cell value", `window.__copiedText`, "Zürich")
		b.click("[data-sheet-grid] [data-row='2'][data-col='0']")
		b.waitFor("CJK displayed cell value", `document.querySelector('[data-sheet-value]')?.textContent||''`, "李雷")
		b.click("[data-sheet-copy]")
		b.waitFor("CJK copied cell value", `window.__copiedText`, "李雷")
		b.click("[data-file-close]")
		b.click("#wide-sheet")
		b.waitFor("visible spreadsheet truncation notice", `String(Array.from(document.querySelectorAll('[data-sheet-status]')).some(node=>!node.hidden && node.textContent.includes('Preview limited:') && node.textContent.includes('100 of 101 columns') && node.textContent.includes('Download the original')))`, "true")
		b.waitFor("bounded spreadsheet columns", `String(document.querySelectorAll('[data-sheet-grid] [role=columnheader]').length)`, "100")
		b.click("[data-file-close]")
		b.click("#pdf")
		b.waitFor("previous sheet controls removed", `String(!document.querySelector('[data-result-title] [data-sheet-count]') && !document.querySelector('#image-gallery header [data-sheet-tabs]'))`, "true")
		b.waitFor("offline PDF painted", `String(!!document.querySelector('[data-pdf-viewer] canvas'))`, "true")
		b.waitFor("PDF page count", `document.querySelector('[data-pdf-page-number]')?.textContent||''`, "1 / 1")
		b.click("[data-pdf-zoom=in]")
		b.click("[data-file-close]")
		b.click("#html")
		b.waitFor("HTML sandbox", `document.querySelector('[data-file-viewer=html] iframe')?.getAttribute('sandbox')||''`, "allow-scripts")
		b.click("[data-file-html-mode=source]")
		b.waitFor("HTML source", `String(!document.querySelector('[data-file-source]').hidden && document.querySelector('[data-file-source]').textContent.includes('<button'))`, "true")
		b.click("[data-file-close]")
		b.click("#math")
		b.waitFor("fullscreen Markdown with readable typography", `(()=>{const d=document.getElementById('image-gallery'),m=d.querySelector('[data-file-markdown]'),h=m?.querySelector('h1'),p=m?.querySelector('p');if(!h||!p)return 'false';const r=d.getBoundingClientRect(),b=m.getBoundingClientRect();return String(Math.abs(r.left)<1&&Math.abs(r.top)<1&&Math.abs(r.width-innerWidth)<1&&Math.abs(r.height-innerHeight)<1&&Math.abs((b.left+b.right)/2-innerWidth/2)<1&&parseFloat(getComputedStyle(m).paddingLeft)>=16&&parseFloat(getComputedStyle(h).fontSize)>parseFloat(getComputedStyle(p).fontSize))})()`, "true")

		for _, width := range []int{390, 1728} {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
			b.waitFor("shared gallery controls and centered Markdown at each viewport", `(()=>{const d=document.getElementById('image-gallery'),m=d.querySelector('[data-file-markdown]'),r=d.getBoundingClientRect(),b=m.getBoundingClientRect();return String(Math.abs(r.width-innerWidth)<1&&Math.abs((b.left+b.right)/2-innerWidth/2)<1&&!!d.querySelector('footer [data-gallery-download]')&&!d.querySelector('footer').hidden&&!!d.querySelector('.image-gallery-viewer>[data-gallery-prev]')&&getComputedStyle(d.querySelector('[data-gallery-prev]')).position==='absolute'&&d.querySelector('[data-gallery-plus]').hidden)})()`, "true")
		}
		b.waitFor("document controls do not overlap", `(()=>{const d=document.getElementById('image-gallery'),count=d.querySelector('[data-gallery-count]').getBoundingClientRect(),close=d.querySelector('[data-gallery-close]').getBoundingClientRect(),surface=d.querySelector('[data-result-content]').getBoundingClientRect(),text=d.querySelector('[data-file-markdown]').getBoundingClientRect();return String(count.right+8<=close.left&&surface.width===text.width&&surface.width<innerWidth*.75&&surface.height<innerHeight*.75&&document.activeElement===d)})()`, "true")
		b.evaluate(`window.applyOpenVibelyTheme('openvibely-light', false);'light'`)
		b.waitFor("document foreground follows light theme", `(()=>{const d=document.getElementById('image-gallery'),p=d.querySelector('[data-file-markdown] p'),surface=d.querySelector('[data-result-content]');const probe=document.createElement('span');probe.style.color='var(--fallback-bc,oklch(var(--bc)))';document.body.append(probe);const ok=getComputedStyle(p).color===getComputedStyle(probe).color&&getComputedStyle(p).color!==getComputedStyle(d).color;probe.remove();return String(ok)})()`, "true")
		b.click("[data-file-markdown] h1")
		b.waitFor("document click keeps preview open", `String(document.getElementById('image-gallery').open)`, "true")
		b.waitFor("KaTeX math", `String(!!document.querySelector('[data-file-markdown] .katex'))`, "true")
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": 90, "y": 450, "button": "left", "clickCount": 1}, nil)
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": 90, "y": 450, "button": "left", "clickCount": 1}, nil)
		b.waitFor("empty gallery space closes document without pointer focus", `String(!document.getElementById('image-gallery').open && !document.querySelector('[data-gallery-download]').hasAttribute('href') && document.activeElement.id!=='math')`, "true")
	})
}

// Every supported format uses worksheet coordinates, even when row 1 is data.
func TestBrowserFunctional_SpreadsheetFirstRow(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required to create spreadsheet fixtures")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, node, "-e", `
const XLSX=require('../../assets/file-vendor/xlsx.full.min.js');
const book=XLSX.utils.book_new();
XLSX.utils.book_append_sheet(book,XLSX.utils.aoa_to_sheet([['Alice',42],['Bob',55]]),'Data');
const fixtures={};
for(const format of ['xlsx','xls','xlsb','ods','csv','tsv']) {
 const bytes=format==='tsv'?Buffer.from('Alice\t42\nBob\t55'):XLSX.write(book,{type:'buffer',bookType:format});
 fixtures[format]=Buffer.from(bytes).toString('base64');
}
const errors=XLSX.utils.book_new();
XLSX.utils.book_append_sheet(errors,{
 '!ref':'A1:B3', A1:{t:'s',v:'Ratio'}, A2:{t:'e',v:7,f:'1/0'}, A3:{t:'e',v:42}, B3:{t:'n',v:5}
},'Errors');
fixtures['errors.xlsx']=XLSX.write(errors,{type:'base64',bookType:'xlsx'});
console.log(JSON.stringify(fixtures));`).Output()
	if err != nil {
		t.Fatalf("create workbook fixtures: %v", err)
	}
	var fixtures map[string][]byte
	if err := json.Unmarshal(output, &fixtures); err != nil {
		t.Fatal(err)
	}
	fixtures["counts.csv"] = []byte("TABLE_NAME,ROW_COUNT\norders,42\ncustomers,17\n")
	fixtures["counts.tsv"] = []byte("TABLE_NAME\tROW_COUNT\norders\t42\ncustomers\t17\n")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/fixture/tags.csv" {
			if r.URL.Query().Get("view") == "1" {
				_ = components.FilePreview("tags.csv", components.FilePreviewKind("tags.csv"), "", r.URL.String()).Render(r.Context(), w)
			} else {
				w.Write([]byte("Name,Tags\nAda,red;blue;green;gold;pink\nBo,orange\n"))
			}
			return
		}
		if r.URL.Path == "/fixture/notes.tsv" {
			if r.URL.Query().Get("view") == "1" {
				_ = components.FilePreview("notes.tsv", components.FilePreviewKind("notes.tsv"), "", r.URL.String()).Render(r.Context(), w)
			} else {
				w.Write([]byte("Name\tNote\nAda\ta,b,c,d\n"))
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/fixture/data.") {
			format := strings.TrimPrefix(r.URL.Path, "/fixture/data.")
			if r.URL.Query().Get("view") == "1" {
				_ = components.FilePreview("data."+format, components.FilePreviewKind("data."+format), "", r.URL.String()).Render(r.Context(), w)
			} else {
				w.Write(fixtures[format])
			}
			return
		}
		if r.URL.Path != "/sheets" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = layout.Base("Sheets", []models.Project{{ID: "p", Name: "P"}}, "p").Render(r.Context(), w)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/sheets", "spreadsheet-first-row", func(b *composerFocusCDP) {
		b.waitFor("viewer ready", `String(!!window.OVFileViewer)`, "true")
		for _, format := range []string{"xlsx", "xls", "xlsb", "ods", "csv", "tsv"} {
			t.Logf("checking %s worksheet coordinates and copy", format)
			b.evaluate(fmt.Sprintf(`window.OVFileViewer.open('/fixture/data.%s'); 'ok'`, format))
			b.waitFor(format+" neutral headers", `JSON.stringify(Array.from(document.querySelectorAll('[data-sheet-grid] [role=columnheader]'),c=>c.textContent))`, `["A","B"]`)
			b.waitFor(format+" original cell coordinates", `JSON.stringify(Array.from(document.querySelectorAll('[data-sheet-grid] tbody [role=gridcell]'),c=>[c.getAttribute('aria-label'),c.textContent]))`, `[["A1","Alice"],["B1","42"],["A2","Bob"],["B2","55"]]`)
			b.waitFor(format+" row numbers", `JSON.stringify(Array.from(document.querySelectorAll('[data-sheet-grid] [role=rowheader]'),c=>c.textContent))`, `["1","2"]`)
			b.evaluate(`window.__copiedText=''; navigator.clipboard.writeText=text=>{window.__copiedText=text;return Promise.resolve()}; 'ok'`)
			b.click("[data-sheet-grid] [aria-label=A1]")
			b.waitFor(format+" selected address", `document.querySelector('[data-sheet-address]').textContent`, "A1")
			b.waitFor(format+" selected first cell", `document.querySelector('[data-sheet-grid] [aria-label=A1]').getAttribute('aria-selected')`, "true")
			b.click("[data-sheet-copy]")
			b.waitFor(format+" copy A1", `window.__copiedText`, "Alice")
			b.evaluate(`document.querySelector('[data-sheet-grid]').dispatchEvent(new KeyboardEvent('keydown',{key:'a',ctrlKey:true,bubbles:true})); 'ok'`)
			b.click("[data-sheet-copy]")
			b.waitFor(format+" copy all includes first row", `window.__copiedText`, "Alice\t42\nBob\t55")
			if format == "csv" {
				var points [2]struct{ X, Y float64 }
				if err := json.Unmarshal([]byte(b.evaluate(`JSON.stringify(['A1','B2'].map(label=>{const r=document.querySelector('[data-sheet-grid] [aria-label="'+label+'"]').getBoundingClientRect();return {X:r.left+r.width/2,Y:r.top+r.height/2}}))`)), &points); err != nil {
					t.Fatal(err)
				}
				press := func() {
					b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": points[0].X, "y": points[0].Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
				}
				move := func() {
					b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": points[1].X, "y": points[1].Y, "buttons": 1}, nil)
				}
				release := func() {
					b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": points[1].X, "y": points[1].Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
				}
				cleared := `String(!document.querySelector('[data-sheet-grid] [aria-selected=true]') && document.querySelector('[data-sheet-address]').hidden && document.querySelector('[data-sheet-copy]').hidden)`
				for _, extend := range []bool{false, true} {
					b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('ready'))))`)
					press()
					if extend {
						move()
						b.waitFor("active range", `String(document.querySelectorAll('[data-sheet-grid] [aria-selected=true]').length)`, "4")
					}
					b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
					b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
					b.waitFor("Escape clears selection", cleared, "true")
					move()
					b.waitFor("moving after Escape stays cleared", cleared, "true")
					release()
					b.waitFor("releasing after Escape stays cleared", cleared, "true")
					b.click("[data-sheet-grid] [aria-label=B2]")
					b.waitFor("fresh click selects B2", `document.querySelector('[data-sheet-address]').textContent`, "B2")
					b.click("[data-sheet-copy]")
					b.waitFor("fresh click copies B2", `window.__copiedText`, "55")
				}
				press()
				move()
				release()
				b.click("[data-sheet-copy]")
				b.waitFor("fresh drag copies whole range", `window.__copiedText`, "Alice\t42\nBob\t55")
			}
			b.click("[data-file-close]")
		}
		for _, format := range []string{"csv", "tsv"} {
			b.evaluate(fmt.Sprintf(`window.__copiedText=''; window.OVFileViewer.open('/fixture/data.counts.%s'); 'ok'`, format))
			b.waitFor(format+" export dimensions", `document.querySelector('[data-sheet-status]')?.textContent || ""`, "3 of 3 rows, 2 of 2 columns")
			b.waitFor(format+" export A1", `document.querySelector('[data-sheet-grid] [aria-label=A1]')?.textContent || ""`, "TABLE_NAME")
			b.click("[data-sheet-grid] [aria-label=B3]")
			b.waitFor(format+" selected export cell", `document.querySelector('[data-sheet-address]').textContent`, "B3")
			b.click("[data-sheet-copy]")
			b.waitFor(format+" export copy B3", `window.__copiedText`, "17")
			b.click("[data-file-close]")
		}
		b.evaluate(`window.OVFileViewer.open('/fixture/data.errors.xlsx'); 'ok'`)
		b.waitFor("formula error", `document.querySelector('[data-sheet-grid] [aria-label=A2]')?.textContent || ""`, "#DIV/0!")
		b.waitFor("standalone error", `document.querySelector('[data-sheet-grid] [aria-label=A3]').textContent`, "#N/A")
		b.click("[data-sheet-grid] [aria-label=B2]")
		b.waitFor("blank value", `document.querySelector('[data-sheet-value]').textContent`, "Empty cell")
		b.click("[data-sheet-value-expand]")
		for _, cell := range []struct{ address, label string }{{"A3", "#N/A"}, {"A2", "#DIV/0!"}} {
			b.click("[data-sheet-grid] [aria-label=" + cell.address + "]")
			b.waitFor("selected "+cell.address, `document.querySelector('[data-sheet-value]').textContent`, cell.label)
			b.waitFor("expanded "+cell.address, `document.querySelector('[data-sheet-value-expanded]:not([hidden])')?.textContent || ""`, cell.label)
			b.click("[data-sheet-copy]")
			b.waitFor("copy "+cell.address, `window.__copiedText`, cell.label)
		}
		b.evaluate(`for (const key of ['ArrowDown','ArrowRight']) document.querySelector('[data-sheet-grid]').dispatchEvent(new KeyboardEvent('keydown',{key,shiftKey:true,bubbles:true})); 'ok'`)
		b.click("[data-sheet-copy]")
		b.waitFor("copy A2:B3", `window.__copiedText`, "#DIV/0!\t\n#N/A\t5")
		b.click("[data-file-close]")

		b.evaluate(`window.OVFileViewer.open('/fixture/tags.csv'); 'ok'`)
		b.waitFor("csv A1", `document.querySelector('[data-sheet-grid] [aria-label=A1]')?.textContent || ""`, "Name")
		b.waitFor("csv B3", `document.querySelector('[data-sheet-grid] [aria-label=B3]')?.textContent || ""`, "orange")
		b.evaluate(`window.__copiedText=''; navigator.clipboard.writeText=text=>{window.__copiedText=text;return Promise.resolve()}; 'ok'`)
		b.click("[data-sheet-grid] [aria-label=B2]")
		b.click("[data-sheet-copy]")
		b.waitFor("csv copy B2", `window.__copiedText`, "red;blue;green;gold;pink")
		b.click("[data-file-close]")

		t.Log("checking comma-rich TSV display and copy")
		b.evaluate(`window.OVFileViewer.open('/fixture/notes.tsv'); 'ok'`)
		b.waitFor("tsv neutral headers", `JSON.stringify(Array.from(document.querySelectorAll('[data-sheet-grid] [role=columnheader]'),c=>c.textContent))`, `["A","B"]`)
		b.waitFor("tsv comma-rich row cells", `JSON.stringify(Array.from(document.querySelectorAll('[data-sheet-grid] tbody [role=gridcell]'),c=>[c.getAttribute('aria-label'),c.textContent]))`, `[["A1","Name"],["B1","Note"],["A2","Ada"],["B2","a,b,c,d"]]`)
		b.evaluate(`window.__copiedText=''; navigator.clipboard.writeText=text=>{window.__copiedText=text;return Promise.resolve()}; 'ok'`)
		b.click("[data-sheet-grid] [aria-label=B2]")
		b.click("[data-sheet-copy]")
		b.waitFor("tsv copy B2", `window.__copiedText`, "a,b,c,d")
	})
}

// A grid that grows after its first render must draw the rows it now shows.
func TestBrowserFunctional_SpreadsheetGridGrowsWithHeight(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var csv strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&csv, "row%d\n", i)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/fixture/long.csv" {
			if r.URL.Query().Get("view") == "1" {
				_ = components.FilePreview("long.csv", components.FilePreviewKind("long.csv"), "", r.URL.String()).Render(r.Context(), w)
			} else {
				_, _ = io.WriteString(w, csv.String())
			}
			return
		}
		if r.URL.Path != "/sheets" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = layout.Base("Sheets", []models.Project{{ID: "p", Name: "P"}}, "p").Render(r.Context(), w)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/sheets", "spreadsheet-grid-growth", func(b *composerFocusCDP) {
		b.waitFor("viewer ready", `String(!!window.OVFileViewer)`, "true")
		b.evaluate(`const style=document.createElement('style');style.id='sheet-height-fixture';style.textContent='[data-sheet-grid]{max-height:140px!important}#image-gallery,#image-gallery .image-gallery-shell{max-height:none!important;height:auto!important}[data-sheet-grid]{flex:none!important;box-sizing:content-box!important}';document.head.append(style);window.OVFileViewer.open('/fixture/long.csv');'ok'`)
		b.waitFor("short grid rendered", `String(!!document.querySelector('[data-sheet-grid] [aria-label=A1]'))`, "true")
		b.evaluate(`document.getElementById('sheet-height-fixture').textContent='[data-sheet-grid]{max-height:840px!important;box-sizing:content-box!important}#image-gallery,#image-gallery .image-gallery-shell{max-height:none!important;height:auto!important}[data-sheet-grid]{flex:none!important;box-sizing:content-box!important}';'ok'`)
		b.waitFor("row 25 rendered after growth without scrolling", `document.querySelector('[data-sheet-grid] [aria-label=A25]')?.textContent||''`, "row25")
		b.click("[data-sheet-grid] [aria-label=A25]")
		b.waitFor("row 25 selected after growth", `document.querySelector('[data-sheet-address]').textContent`, "A25")
		b.evaluate(`document.querySelector('[data-sheet-grid]').dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true})); 'ok'`)
		b.evaluate(`document.querySelector('[data-sheet-grid]').dispatchEvent(new KeyboardEvent('keydown',{key:'PageDown',bubbles:true})); 'ok'`)
		b.waitFor("page down selects A30", `document.querySelector('[data-sheet-address]').textContent`, "A30")
		b.waitFor("page down shows selected row30", `document.querySelector('[data-sheet-grid] [aria-label=A30][aria-selected=true]')?.textContent||''`, "row30")
	})
}

// pdfZoomRepaintServer serves a two-page landscape PDF on a page with a file preview.
func pdfZoomRepaintServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A new PDF worker is started for each document. Require both lazy
		// imports to use this build's versioned URLs, including after upgrades.
		switch r.URL.Path {
		case "/static/vendor/pdf.min.mjs", "/static/vendor/pdf.worker.min.mjs":
			if r.URL.RequestURI() != static.URL(strings.TrimPrefix(r.URL.Path, static.Prefix)) {
				http.Error(w, "Expected a versioned PDF asset", http.StatusBadRequest)
				return
			}
		}
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/fixture/landscape.pdf" {
			if r.URL.Query().Get("view") == "1" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_ = components.FilePreview("landscape.pdf", "pdf", "", r.URL.String()).Render(r.Context(), w)
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = io.WriteString(w, fileViewerPDFWithPageHeights([]int{225, 225}))
			return
		}
		if r.URL.Path != "/pdf-zoom" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		child := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
			_, err := io.WriteString(w, `<main><a href="/fixture/landscape.pdf" data-file-preview>landscape</a></main>`)
			return err
		})
		_ = layout.Base("PDF zoom", []models.Project{{ID: "p", Name: "P"}}, "p").Render(templ.WithChildren(r.Context(), child), w)
	}))
}

// pdfSlotVisibleJS reports whether the page slot intersects the viewer and has a painted canvas.
func pdfSlotVisibleJS(slot int) string {
	return fmt.Sprintf(`(()=>{const v=document.querySelector('[data-pdf-viewer]').getBoundingClientRect(),s=document.querySelector('[data-pdf-slot="%d"]');if(!s)return 'false';const r=s.getBoundingClientRect();return String(r.bottom>v.top+1&&r.top<v.bottom-1&&!!s.querySelector('canvas'))})()`, slot)
}

func TestBrowserFunctional_PDFZoomRepaintsVisibleNeighbor(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := pdfZoomRepaintServer()
	defer server.Close()

	runComposerFocusCDP(t, chrome, server.URL+"/pdf-zoom", "pdf-zoom-visible-neighbor", func(b *composerFocusCDP) {
		b.waitFor("PDF viewer API ready", `String(!!window.OVFileViewer&&!!window.OVFilesPDF)`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 900, "height": 700, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`window.OVFileViewer.open('/fixture/landscape.pdf');'opened'`)
		b.waitFor("two-page landscape PDF opens", `document.querySelector('[data-pdf-page-number]')?.textContent||''`, "1 / 2")
		b.waitFor("both landscape pages paint before zoom", `String(!!document.querySelector('[data-pdf-slot="1"] canvas')&&!!document.querySelector('[data-pdf-slot="2"] canvas'))`, "true")
		const secondVisible = `(()=>{const v=document.querySelector('[data-pdf-viewer]').getBoundingClientRect(),s=document.querySelector('[data-pdf-slot="2"]').getBoundingClientRect();return String(s.bottom>v.top+1&&s.top<v.bottom-1)})()`
		b.waitFor("second page is visible before zoom", secondVisible, "true")
		b.click("[data-pdf-zoom=out]")
		b.waitFor("visible second page repaints after zoom out", `(()=>{const v=document.querySelector('[data-pdf-viewer]').getBoundingClientRect(),s=document.querySelector('[data-pdf-slot="2"]');const r=s.getBoundingClientRect();return String(r.bottom>v.top+1&&r.top<v.bottom-1&&!!s.querySelector('canvas'))})()`, "true")
	})
}

func TestBrowserFunctional_PDFWidthChangeRepaintsVisibleNeighbor(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := pdfZoomRepaintServer()
	defer server.Close()

	runComposerFocusCDP(t, chrome, server.URL+"/pdf-zoom", "pdf-width-visible-neighbor", func(b *composerFocusCDP) {
		b.waitFor("PDF viewer API ready", `String(!!window.OVFileViewer&&!!window.OVFilesPDF)`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 900, "height": 700, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`window.OVFileViewer.open('/fixture/landscape.pdf');'opened'`)
		b.waitFor("two-page landscape PDF opens", `document.querySelector('[data-pdf-page-number]')?.textContent||''`, "1 / 2")
		b.waitFor("both landscape pages paint before width change", `String(!!document.querySelector('[data-pdf-slot="1"] canvas')&&!!document.querySelector('[data-pdf-slot="2"] canvas'))`, "true")
		b.waitFor("second page is visible before width change", pdfSlotVisibleJS(2), "true")
		b.evaluate(`window.pdfWidthBefore=document.querySelector('[data-pdf-viewer]').clientWidth;'recorded'`)
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 640, "height": 700, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("PDF viewer width changes", `String(document.querySelector('[data-pdf-viewer]').clientWidth!==window.pdfWidthBefore)`, "true")
		b.waitFor("first page repaints after width change", pdfSlotVisibleJS(1), "true")
		b.waitFor("visible second page repaints after width change", pdfSlotVisibleJS(2), "true")
	})
}

func TestBrowserFunctional_PDFRapidZoomKeepsLatestScaleVisible(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := pdfZoomRepaintServer()
	defer server.Close()

	runComposerFocusCDP(t, chrome, server.URL+"/pdf-zoom", "pdf-rapid-zoom-latest-scale", func(b *composerFocusCDP) {
		b.waitFor("PDF viewer API ready", `String(!!window.OVFileViewer&&!!window.OVFilesPDF)`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 900, "height": 700, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`window.OVFileViewer.open('/fixture/landscape.pdf');'opened'`)
		b.waitFor("two-page landscape PDF opens", `document.querySelector('[data-pdf-page-number]')?.textContent||''`, "1 / 2")
		b.waitFor("both landscape pages paint before rapid zoom", `String(!!document.querySelector('[data-pdf-slot="1"] canvas')&&!!document.querySelector('[data-pdf-slot="2"] canvas'))`, "true")
		b.evaluate(`window.pdfStartHeight=parseFloat(document.querySelector('[data-pdf-slot="1"] canvas').style.height);'recorded'`)
		// Net zoom 1 -> 0.5 through four clicks with no waits between them.
		b.click("[data-pdf-zoom=out]")
		b.click("[data-pdf-zoom=in]")
		b.click("[data-pdf-zoom=out]")
		b.click("[data-pdf-zoom=out]")
		// Both visible canvases must sit at the latest scale: half the starting height, equal to each other.
		b.waitFor("rapid zoom leaves both visible pages at the latest scale", `(()=>{const h=n=>{const c=document.querySelector('[data-pdf-slot="'+n+'"] canvas');return c?parseFloat(c.style.height):NaN};const a=h(1),c2=h(2);return String(Number.isFinite(a)&&Number.isFinite(c2)&&Math.abs(c2-a)<1&&Math.abs(a/window.pdfStartHeight-.5)<.02)})()`, "true")
		b.waitFor("visible second page repaints after rapid zoom", pdfSlotVisibleJS(2), "true")
	})
}
