// Native pointer regression: keep browser pointer capture enabled.
import {spawn} from 'node:child_process';
import {once} from 'node:events';
import {createServer} from 'node:http';
import {readFile, mkdtemp, rm} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import assert from 'node:assert/strict';

const source = await readFile(new URL('../../assets/prompt-navigation.js', import.meta.url), 'utf8');
const css = await readFile(new URL('../../assets/prompt-navigation.css', import.meta.url), 'utf8');
const prompt = i => i === 2 ? 'Long prompt '.repeat(12).trim() : `Prompt ${i}`;
const response = i => i === 2 ? 'Long response '.repeat(16) : 'Short';
const server = createServer((req, res) => {
    res.setHeader('Content-Type', 'text/html');
    res.end(`<style>${css}body{margin:0}.host{position:relative;width:800px;height:500px}.messages{height:500px;overflow:auto;padding-left:80px}.pair{height:300px}</style><div class="host"><div class="messages" data-chat-transcript>${Array.from({length:8}, (_, i) => `<div class="pair" data-execution-pair data-exec-id="${i}"><div class="chat-bubble-user-msg"><div class="chat-bubble-inner"><div class="whitespace-pre-wrap">${prompt(i)}</div></div></div><div class="chat-bubble-assistant-msg"><div class="chat-bubble-inner">${response(i)}</div></div></div>`).join('')}</div></div><script>${source}</script>`);
});
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
const profile = await mkdtemp(join(tmpdir(), 'prompt-pointer-'));
const chrome = spawn(process.argv[2], ['--headless=new', '--no-sandbox', '--no-first-run', '--disable-gpu', '--force-prefers-reduced-motion', '--remote-debugging-pipe', `--user-data-dir=${profile}`, '--window-size=1100,900'], {stdio:['ignore', 'ignore', 'ignore', 'pipe', 'pipe']});
let nextID = 0, buffer = '';
const pending = new Map();
chrome.stdio[4].on('data', chunk => {
    buffer += chunk.toString();
    let end;
    while ((end = buffer.indexOf('\0')) !== -1) {
        const message = JSON.parse(buffer.slice(0, end)); buffer = buffer.slice(end + 1);
        const request = pending.get(message.id);
        if (request) { pending.delete(message.id); message.error ? request.reject(Error(JSON.stringify(message.error))) : request.resolve(message.result); }
    }
});
function send(method, params = {}, sessionId) {
    return new Promise((resolve, reject) => {
        const id = ++nextID; pending.set(id, {resolve, reject});
        chrome.stdio[3].write(JSON.stringify({id, method, params, sessionId}) + '\0');
    });
}
try {
    const {targetId} = await send('Target.createTarget', {url:'about:blank'});
    const {sessionId} = await send('Target.attachToTarget', {targetId, flatten:true});
    const evaluate = async expression => {
        const result = await send('Runtime.evaluate', {expression, awaitPromise:true, returnByValue:true}, sessionId);
        if (result.exceptionDetails) throw Error(JSON.stringify(result.exceptionDetails));
        return result.result.value;
    };
    await send('Page.navigate', {url:`http://127.0.0.1:${server.address().port}`}, sessionId);
    for (let i = 0; i < 100; i++) {
        if (await evaluate(`document.querySelector('[data-prompt-navigation]')?.dataset.rail === 'true'`)) break;
        await new Promise(resolve => setTimeout(resolve, 20));
    }
    const marker = i => evaluate(`(() => {const r=document.querySelectorAll('.ov-prompt-marker')[${i}].getBoundingClientRect();return {x:r.left+10,y:r.top+5}})()`);
    const mouse = (type, point, extra = {}) => send('Input.dispatchMouseEvent', {type, ...point, ...extra}, sessionId);
    const top = () => evaluate(`document.querySelector('[data-chat-transcript]').scrollTop`);
    await evaluate(`window.clickTargets=[];document.querySelector('.ov-prompt-rail').addEventListener('click',e=>clickTargets.push(e.target.className))`);
    // Two consecutive ordinary clicks must both jump, despite capture retargeting.
    for (const i of [3, 5]) {
        const point = await marker(i);
        await mouse('mouseMoved', point);
        await mouse('mousePressed', point, {button:'left', buttons:1, clickCount:1});
        await mouse('mouseReleased', point, {button:'left', buttons:0, clickCount:1});
        assert.equal(await top(), i * 300, `native click on marker ${i}`);
    }
    assert.deepEqual(await evaluate('clickTargets'), ['ov-prompt-rail', 'ov-prompt-rail']);
    const start = await marker(2), end = await marker(4);
    await mouse('mouseMoved', start);
    await mouse('mousePressed', start, {button:'left', buttons:1, clickCount:1});
    await mouse('mouseMoved', end, {button:'left', buttons:1});
    assert.equal(await top(), 1200, 'drag scrubs to destination');
    await mouse('mouseReleased', end, {button:'left', buttons:0, clickCount:1});
    assert.equal(await top(), 1200, 'release does not jump back');
    const pause = () => new Promise(resolve => setTimeout(resolve, 200));
    const hidden = () => evaluate(`document.querySelector('.ov-prompt-preview').hidden`);
    await mouse('mouseMoved', {x:700,y:100});
    await pause();
    assert.equal(await hidden(), true, 'start with preview closed');
    for (const i of [1, 2, 3]) {
        await mouse('mouseMoved', await marker(i));
        assert.equal(await hidden(), false, 'preview opens without pausing on a marker');
        assert.equal(await evaluate(`document.querySelector('.ov-prompt-preview-title').textContent`), prompt(i));
        const masks = await evaluate(`['title','excerpt'].map(part => getComputedStyle(document.querySelector('.ov-prompt-preview-' + part)).maskImage)`);
        if (i === 2) {
            assert.match(masks[0], /18px/);
            assert.match(masks[1], /18px/);
            assert.equal(await evaluate(`(() => {
                const el = document.querySelector('.ov-prompt-preview-excerpt');
                return Math.abs(el.getBoundingClientRect().height - 3 * parseFloat(getComputedStyle(el).lineHeight)) < 1;
            })()`), true, 'excerpt stays three lines tall');
        } else {
            assert.deepEqual(masks, ['none', 'none'], 'short previews stay fully visible');
        }
    }
    const previewPoint = await evaluate(`(() => {const r=document.querySelector('.ov-prompt-preview').getBoundingClientRect();return {x:r.left+20,y:r.top+10}})()`);
    await mouse('mouseMoved', previewPoint);
    await pause();
    assert.equal(await hidden(), false, 'moving into preview keeps it open');
    await mouse('mouseMoved', {x:700,y:100});
    await pause();
    assert.equal(await hidden(), true, 'leaving preview inside wrapper closes it');
    const point = await marker(3);
    await mouse('mouseMoved', point);
    await mouse('mousePressed', point, {button:'left',buttons:1,clickCount:1});
    await mouse('mouseReleased', point, {button:'left',buttons:0,clickCount:1});
    await mouse('mouseMoved', {x:700,y:100});
    await pause();
    assert.equal(await hidden(), true, 'mouse focus does not pin preview');
    await evaluate(`document.querySelectorAll('.ov-prompt-marker')[2].focus()`);
    await pause();
    assert.equal(await hidden(), false, 'keyboard focus still opens preview');
    const fades = () => evaluate(`(() => {const r=document.querySelector('.ov-prompt-rail');return [r.hasAttribute('data-fade-top'),r.hasAttribute('data-fade-bottom')]})()`);
    assert.deepEqual(await fades(), [false,false], 'short rail has no fades');
    await evaluate(`document.activeElement.blur();const messages=document.querySelector('[data-chat-transcript]');for(let i=8;i<40;i++){const row=messages.firstElementChild.cloneNode(true);row.dataset.execId=String(i);messages.append(row)}`);
    await pause();
    await evaluate(`document.querySelector('.ov-prompt-rail').scrollTop=0`);
    await pause();
    assert.deepEqual(await fades(), [false,true], 'top shows only bottom fade');
    assert.match(await evaluate(`getComputedStyle(document.querySelector('.ov-prompt-rail')).maskImage`), /linear-gradient/, 'fade mask is supported');
    await evaluate(`document.querySelector('.ov-prompt-rail').scrollTop=25`);
    await pause();
    assert.deepEqual(await fades(), [true,true], 'middle fades both edges');
    await evaluate(`const rail=document.querySelector('.ov-prompt-rail');rail.scrollTop=rail.scrollHeight`);
    await pause();
    assert.deepEqual(await fades(), [true,false], 'bottom shows only top fade');
    await evaluate(`document.querySelector('.messages').style.height='1000px';document.querySelector('.host').style.height='1000px'`);
    await pause();
    assert.deepEqual(await fades(), [false,false], 'resizing to fit removes fades');
    console.log('Native pointer, preview dismissal and directional edge fades passed');
} finally {
    if (chrome.exitCode === null && chrome.signalCode === null) {
        const stopped = once(chrome, 'close');
        chrome.kill('SIGTERM');
        const timer = setTimeout(() => chrome.kill('SIGKILL'), 5000);
        try {
            await stopped;
        } finally {
            clearTimeout(timer);
        }
    }
    server.close();
    // Chrome subprocesses can finish profile writes after the main process exits.
    await rm(profile, {recursive:true, force:true, maxRetries:5, retryDelay:100});
}
