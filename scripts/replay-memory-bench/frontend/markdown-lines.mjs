// Run from the repository root: node scripts/replay-memory-bench/frontend/markdown-lines.mjs <baseline-ref>
// Compare the selected Git revision with the working copy, including uncommitted changes.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { performance } from 'node:perf_hooks';

const file = 'web/assets/conversation-renderer.js';
const ref = process.argv[2] || 'HEAD';
function renderer(source) {
    const window = {};
    new Function('window', source)(window);
    return window;
}
const original = renderer(execFileSync('git', ['show', `${ref}:${file}`], {encoding: 'utf8'}));
const current = renderer(readFileSync(file, 'utf8'));
const cases = [['short', 'Here is a short reply.\nTry `go test` next.'], ['single-1MiB', 'x'.repeat(1024 ** 2)]];
for (const count of [5000, 10000, 20000]) {
    for (const [name, endings] of [['LF', ['\n']], ['CRLF', ['\r\n']], ['mixed', ['\r', '\n', '\r\n']]]) {
        const lines = Array.from({length: count}, (_, i) => {
            const line = ['```js', 'let x = 1;', '```', 'Try `go test` next.'][i % 20] ??
                'This is an ordinary line of text in a streamed Markdown response.';
            return line + (i + 1 === count ? '' : endings[i % endings.length]);
        });
        cases.push([`${name}-${count}`, lines.join('')]);
    }
}

// Exhaust every combination through six symbols, including surrogate pairs and empty lines.
let checked = 0;
function check(text) {
    assert.deepEqual(current.markdownLineRanges(text), original.markdownLineRanges(text));
    for (const transcript of [false, true]) {
        assert.deepEqual(current.codeRanges(text, transcript), original.codeRanges(text, transcript));
    }
    checked++;
}
function enumerate(text, remaining) {
    check(text);
    if (remaining) for (const c of ['\r', '\n', '😀', '`', 'x']) enumerate(text + c, remaining - 1);
}
enumerate('', 6);
for (const [, text] of cases) check(text);
console.error(`Verified ${checked} inputs, Node ${process.version}, ${process.platform}/${process.arch}`);

let checksum = 0;
function time(fn, text, iterations) {
    const start = performance.now();
    for (let i = 0; i < iterations; i++) checksum += fn(text, true).length;
    return (performance.now() - start) / iterations;
}
function batchSize(fn, text) {
    let n = 1;
    while (time(fn, text, n) * n < 6 && n < 131072) n *= 2;
    return n;
}
function median(values) {
    return [...values].sort((a,b) => a-b)[values.length >> 1];
}
for (const method of ['markdownLineRanges', 'codeRanges']) {
    const pair = [original[method], current[method]];
    for (const [name, text] of cases) {
        const batches = pair.map(fn => batchSize(fn, text));
        const samples = [[], []];
        for (let i = 0; i < 9; i++) {
            for (const j of i % 2 ? [1, 0] : [0, 1]) {
                samples[j].push(time(pair[j], text, batches[j]));
            }
        }
        const [before, after] = samples.map(median);
        console.log(JSON.stringify({method, name, length: text.length, before, after, batches, samples}));
    }
}
console.error(`Checksum ${checksum}`);
