// Development only. From web/tests run npm install --no-save playwright,
// npx playwright install chromium webkit, then node --test task_mentions_pointer.test.cjs.
const {test} = require('node:test');
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {join} = require('node:path');
const {chromium, webkit} = require('playwright');

const layout = readFileSync(join(__dirname, '../templates/layout/base.templ'), 'utf8');
const styles = layout.split('\n').filter(line =>
    /^\s*(?:\[data-task-mention\]|textarea\[data-mention-source\]|\.ov-mention-editor\s*\{)/.test(line)
).join('\n');

for (const engine of [chromium, webkit]) {
    test(`${engine.name()} types at the clicked end of a thread mention line`, async t => {
        const browser = await engine.launch();
        t.after(() => browser.close());
        const page = await browser.newPage();
        await page.setContent(`<style>${styles}</style><form><textarea data-mention-project="p"></textarea></form>`);
        await page.addScriptTag({path: join(__dirname, '../assets/task-mentions.js')});
        const draft = page.locator('textarea');
        const tag = '[Tab expansion](ov://task/t2)';
        for (const [before, after] of [
            ['Review\n' + tag, ''],
            ['[One](ov://task/t1)\n' + tag + ' ', ''],
            ['Review\n' + tag, '\n[Three](ov://task/t3)'],
        ]) {
            await draft.evaluate((input, value) => {
                input.value = value;
                window.ovTaskMentions.sync(input);
                window.ovTaskMentions.focus(input, 0);
            }, before + after);
            const box = await page.locator('[data-task-mention="t2"]').boundingBox();
            const x = box.x + box.width + 30, y = box.y + box.height / 2;
            await page.mouse.click(x, y);
            const cursor = await page.evaluate(([x, y]) => getComputedStyle(document.elementFromPoint(x, y)).cursor, [x, y]);
            assert.equal(cursor, 'text');
            await page.keyboard.type('abc');
            assert.equal(await draft.inputValue(), before + 'abc' + after);
        }
    });
}
