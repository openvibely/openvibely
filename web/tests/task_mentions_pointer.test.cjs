// Development only. From web/tests run npm install --no-save playwright,
// npx playwright install chromium webkit, then node --test task_mentions_pointer.test.cjs.
const {test} = require('node:test');
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {join} = require('node:path');
const {chromium, webkit} = require('playwright');

const layout = readFileSync(join(__dirname, '../templates/layout/base.templ'), 'utf8');
const styles = layout.split('\n').filter(line =>
    /^\s*(?:\[data-task-mention\]|ov-editor|\.ov-mention-editor\b)/.test(line)
).join('\n');

for (const engine of [chromium, webkit]) {
    test(`${engine.name()} types at the clicked end of a thread mention line`, async t => {
        const browser = await engine.launch();
        t.after(() => browser.close());
        const page = await browser.newPage();
        await page.setContent(`<style>${styles}</style><form><ov-editor class="text-sm leading-relaxed" data-mention-project="p"></ov-editor></form>`);
        await page.addScriptTag({path: join(__dirname, '../assets/task-mentions.js')});
        for (const name of ['app', 'app-utilities']) {
            await page.addStyleTag({path: join(__dirname, `../static/dist/${name}.css`)});
        }
        const draft = page.locator('ov-editor');
        const tag = '[Tab expansion](ov://task/t2)';
        for (const [before, after, spaceOffset] of [
            ['Review\n' + tag, ''],
            [tag + '  ', '   ', 2],
            [tag + '  ', '   \nnext', 2],
            ['[One](ov://task/t1)\n' + tag + ' ', ''],
            ['Review\n' + tag, '\n[Three](ov://task/t3)'],
        ]) {
            await draft.evaluate((input, value) => {
                input.value = value;
                window.ovTaskMentions.focus(input, 0);
            }, before + after);
            const badge = page.locator('[data-task-mention="t2"]');
            const box = await badge.boundingBox();
            const textHeight = await badge.evaluate(button => {
                const range = document.createRange();
                range.selectNodeContents(button);
                return range.getBoundingClientRect().height;
            });
            assert.ok(box.height <= textHeight + 1, 'badge expands the native caret beyond text height');
            const y = box.y + box.height / 2;
            const x = spaceOffset === undefined ? box.x + box.width + 30 : await badge.evaluate((button, offset) => {
                const range = document.createRange();
                range.setStart(button.nextSibling, offset);
                range.collapse(true);
                return range.getBoundingClientRect().left;
            }, spaceOffset);
            await page.mouse.click(x, y);
            const cursor = await page.evaluate(([x, y]) => getComputedStyle(document.elementFromPoint(x, y)).cursor, [x, y]);
            assert.equal(cursor, 'text');
            await page.keyboard.type('abc');
            assert.equal(await draft.evaluate(el => el.value), before + 'abc' + after);
        }
    });
}

for (const engine of [chromium, webkit]) {
    test(`${engine.name()} restores the caret and selection after tabbing away`, async t => {
        const browser = await engine.launch();
        t.after(() => browser.close());
        const page = await browser.newPage();
        await page.setContent(`<style>${styles}</style><ov-editor></ov-editor><input>`);
        await page.addScriptTag({path: join(__dirname, '../assets/task-mentions.js')});
        const editor = page.locator('ov-editor');
        const roundTrip = async () => {
            await page.keyboard.press('Tab');
            assert.equal(await page.evaluate(() => document.activeElement.tagName), 'INPUT');
            await page.keyboard.press('Shift+Tab');
            assert.ok(await editor.evaluate(el => document.activeElement === el));
        };
        await editor.focus();
        await page.keyboard.type('Hello');
        await roundTrip();
        await page.keyboard.type('!');
        assert.equal(await editor.evaluate(el => el.value), 'Hello!');
        await page.keyboard.press('ArrowLeft');
        await page.keyboard.press('Shift+ArrowLeft');
        await roundTrip();
        assert.deepEqual(await editor.evaluate(el => el.getSelection()), [4, 5]);
        await page.keyboard.press('Shift+ArrowLeft');
        assert.deepEqual(await editor.evaluate(el => el.getSelection()), [3, 5]);
        await editor.evaluate(el => el.setSelectionRange(1, 1));
        await page.keyboard.press('Shift+ArrowRight');
        await roundTrip();
        await page.keyboard.press('Shift+ArrowRight');
        assert.deepEqual(await editor.evaluate(el => el.getSelection()), [1, 3]);
    });

    test(`${engine.name()} uses one editor for plain text, mentions and submission`, async t => {
        const browser = await engine.launch();
        t.after(() => browser.close());
        const page = await browser.newPage();
        await page.setContent(`<style>${styles}</style><form><ov-editor name="message" data-mention-project="p"></ov-editor></form>`);
        await page.addScriptTag({path: join(__dirname, '../assets/task-mentions.js')});
        const editor = await page.$('ov-editor');
        const value = () => editor.evaluate(el => el.value);
        await editor.focus();
        await page.keyboard.type('one');
        await page.keyboard.press('Shift+Enter');
        await page.keyboard.type('two');
        assert.equal(await value(), 'one\ntwo');
        await page.keyboard.press('Control+z');
        assert.equal(await value(), 'one\n');
        await page.keyboard.press('Control+Shift+z');
        assert.equal(await value(), 'one\ntwo');
        const tag = '[Example](ov://task/id)';
        await editor.evaluate((el, tag) => el.insertText(tag), tag);
        assert.equal(await editor.evaluate(el => new FormData(el.form).get('message')), 'one\ntwo' + tag);
        await page.keyboard.press('Backspace');
        assert.equal(await value(), 'one\ntwo');
        assert.ok(await editor.evaluate(el => document.activeElement === el && !el.form.querySelector('textarea,button')));
        assert.deepEqual(await editor.evaluate(el => {
            el.setSelectionRange(0, 3);
            const data = new DataTransfer();
            data.setData('text/html', '<b>first</b>');
            el.dispatchEvent(new ClipboardEvent('paste', {clipboardData:data, bubbles:true, cancelable:true}));
            return [el.value, el.selectionStart, el.selectionEnd];
        }), ['one\ntwo', 0, 3]);
        await editor.evaluate(el => {
            const data = new DataTransfer();
            data.setData('text/plain', 'first');
            data.setData('text/html', '<b>first</b>');
            el.dispatchEvent(new ClipboardEvent('paste', {clipboardData:data, bubbles:true, cancelable:true}));
        });
        assert.equal(await value(), 'first\ntwo');
        assert.equal(await page.locator('ov-editor b').count(), 0);
        await editor.evaluate(el => el.clear());
        await page.keyboard.press('Control+z');
        assert.equal(await value(), '');
    });
}
