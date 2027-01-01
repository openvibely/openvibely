package pages

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

func TestSpreadsheetWorkerBoundsSparsePreview(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	script := `
const assert = require('node:assert/strict'), fs = require('node:fs'), vm = require('node:vm');
const XLSX = require('../../assets/file-vendor/xlsx.full.min.js');
const workbook = XLSX.utils.book_new();
for (let i = 0; i < 3; i++) {
 const sheet = {
  '!ref':'A1:XFD10001', B4:{t:'s',v:'kept'}, A5:{t:'e',v:0}, B5:{t:'n',v:0.5,z:'0%'},
  C5:{t:'n',v:0}, D5:{t:'b',v:false}, E5:{t:'n',v:43831,z:'yyyy-mm-dd'},
  F5:{t:'n',v:42,f:'1+1'}, G5:{t:'e',v:7}, H5:{t:'e',v:42}, I5:{t:'e'},
  J5:{t:'n',f:'1+1'}, XFD10001:{t:'e',v:7}
 };
 XLSX.utils.book_append_sheet(workbook, sheet, 'Wide'+i);
}
XLSX.utils.book_append_sheet(workbook, {}, 'Empty');
// Supply the parsed sparse workbook directly: fixture serialization also walks
// the entire declared range, which is unrelated to the preview allocation.
XLSX.read = () => workbook;
const input = new ArrayBuffer(0);
let reads = 0;
for (const name of workbook.SheetNames) {
 workbook.Sheets[name] = new Proxy(workbook.Sheets[name], {
  get(sheet, key) {
   if (typeof key === 'string' && /^[A-Z]+[0-9]+$/.test(key)) {
    assert.ok(++reads <= 200000, 'preview must read each visible coordinate at most once');
    assert.notEqual(key, 'XFD10001');
   }
   return sheet[key];
  }
 });
}
let output;
const context = {XLSX, TextDecoder, importScripts(){}, postMessage(value){output=structuredClone(value)}, close(){}};
vm.createContext(context);
vm.runInContext(fs.readFileSync('../../assets/files/file-spreadsheet-worker.js','utf8'), context);
context.onmessage({data:input});
assert.equal(output.error, undefined);
assert.equal(output.sheets.length,4);
for (const sheet of output.sheets.slice(0,3)) {
 assert.equal(sheet.totalRows,10001); assert.equal(sheet.totalColumns,16384); assert.equal(sheet.truncated,true);
}
assert.equal(output.sheets[0].rows[3][1],'kept');
assert.equal(output.sheets[0].rows[2][1],'');
for (const {rows} of output.sheets.slice(0,2)) {
 assert.equal(rows.length,1000);
 assert.ok(rows.every(row => row.length === 100));
 assert.equal(rows[0][0],'');
 assert.equal(rows[999][99],'');
 assert.deepEqual(rows[4].slice(0,10),['#NULL!','50%','0','FALSE','2020-01-01','42','#DIV/0!','#N/A','#ERROR!','']);
}
assert.equal(output.sheets[2].rows.length,0);
assert.deepEqual(output.sheets[3],{name:'Empty',rows:[],totalRows:0,totalColumns:0,truncated:false});
workbook.Sheets = {Tall:{'!ref':'A1:A10002', A10001:{t:'n',v:3}, A10002:{t:'e',v:7}}};
workbook.SheetNames = ['Tall'];
context.onmessage({data:input});
assert.equal(output.sheets[0].rows.length,10001);
assert.equal(output.sheets[0].rows[10000][0],'3');
assert.equal(output.sheets[0].truncated,true);
`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("spreadsheet worker bounds: %v\n%s", err, output)
	}
}

func TestSpreadsheetWorkerKeepsASCIIAndBinaryParsing(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	script := `
const assert = require('node:assert/strict'), fs = require('node:fs'), vm = require('node:vm');
const XLSX = require('../../assets/file-vendor/xlsx.full.min.js');
const workbook = XLSX.utils.book_new();
XLSX.utils.book_append_sheet(workbook, XLSX.utils.aoa_to_sheet([['Name','Count'],['Alpha',42]]), 'Data');
XLSX.utils.book_append_sheet(workbook, {
 '!ref':'A1:B3', A1:{t:'s',v:'Ratio'}, A2:{t:'e',v:7,f:'1/0'}, A3:{t:'e',v:42}, B3:{t:'n',v:5}
}, 'Errors');
const xlsx = XLSX.write(workbook, {type: 'array', bookType: 'xlsx'});
const utf16 = Buffer.concat([Buffer.from([0xFF, 0xFE]), Buffer.from('Name,City\nJosé,Zürich\n', 'utf16le')]);
const cases = [
 {name:'ascii csv', bytes:Buffer.from('Name,Value\nAlpha,42\n,\nBeta,84\n', 'utf8'), rows:[['Name','Value'],['Alpha','42'],['',''],['Beta','84']]},
 {name:'ascii tsv', bytes:Buffer.from('Name\tValue\nAlpha\t42\n', 'utf8'), rows:[['Name','Value'],['Alpha','42']]},
 {name:'xlsx', bytes:Buffer.from(xlsx), rows:[['Name','Count'],['Alpha','42']]},
 {name:'utf-16be bom', bytes:Buffer.from('\uFEFFName,City\nAda,東京🚀\n', 'utf16le').swap16(), rows:[['Name','City'],['Ada','東京🚀']]},
 {name:'truncated utf-16be', bytes:Buffer.from('\uFEFFName,City\nAda,東京\n', 'utf16le').swap16().subarray(0, -1), error:'Could not read this spreadsheet: The file appears to be damaged or incomplete.'},
 {name:'utf-16le bom', bytes:utf16, rows:[['Name','City'],['José','Zürich']]},
];
for (const {name, bytes, rows: expected, error} of cases) {
  const input = Uint8Array.from(bytes).buffer;
  let output;
  const context = {XLSX, TextDecoder, importScripts(){}, postMessage(value){output=structuredClone(value)}, close(){}};
  vm.createContext(context);
  vm.runInContext(fs.readFileSync('../../assets/files/file-spreadsheet-worker.js','utf8'), context);
  context.onmessage({data:input});
  assert.equal(output.error, error, name);
  if (error) continue;
  assert.deepEqual(output.sheets[0].rows, expected, name);
  if (name === 'xlsx') {
    const sheet = output.sheets[1];
    assert.deepEqual(sheet.rows, [['Ratio',''],['#DIV/0!',''],['#N/A','5']]);
    assert.deepEqual([sheet.totalRows,sheet.totalColumns,sheet.truncated], [3,2,false]);
  }
}
`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("spreadsheet worker ASCII and binary parsing: %v\n%s", err, output)
	}
}

func TestSpreadsheetWorkerParsesTSVWithTabDelimiter(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	script := `
const assert = require('node:assert/strict'), fs = require('node:fs'), vm = require('node:vm');
const XLSX = require('../../assets/file-vendor/xlsx.full.min.js');
const utf16 = (text) => Buffer.concat([Buffer.from([0xff, 0xfe]), Buffer.from(text, 'utf16le')]);
const cases = [
 {name:'comma-rich tsv', bytes:Buffer.from('Name\tNote\nAda\ta,b,c,d\n', 'utf8'), rows:[['Name','Note'],['Ada','a,b,c,d']]},
 {name:'semicolon-rich tsv', bytes:Buffer.from('Name\tNote\nBo\tx;y;z\n', 'utf8'), rows:[['Name','Note'],['Bo','x;y;z']]},
 {name:'utf16be tsv', bytes:utf16('Name\tNote\nAda\t東京,a,b,c\n').swap16(), rows:[['Name','Note'],['Ada','東京,a,b,c']]},
 {name:'utf16 tsv', bytes:utf16('Name\tNote\nAda\ta,b,c,d\n'), rows:[['Name','Note'],['Ada','a,b,c,d']]},
 {name:'nul-containing tsv', bytes:Buffer.concat([Buffer.from('Name\tNote\nAda\ta,b,c,d\n', 'utf8'), Buffer.from([0])]), rows:[['Name','Note'],['Ada','a,b,c,d'],['\u0000','']]},
];
for (const {name, bytes, rows: expected} of cases) {
 const input = Uint8Array.from(bytes).buffer;
 let output;
 const context = {XLSX, TextDecoder, importScripts(){}, postMessage(value){output=structuredClone(value)}, close(){}};
 vm.createContext(context);
 vm.runInContext(fs.readFileSync('../../assets/files/file-spreadsheet-worker.js','utf8'), context);
 context.onmessage({data:{buffer:input, tsv:true}});
 assert.equal(output.error, undefined, name);
 assert.equal(output.sheets[0].totalColumns, 2, name);
 assert.deepEqual(output.sheets[0].rows, expected, name);
}
`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("spreadsheet worker TSV delimiter: %v\n%s", err, output)
	}
}

func TestSpreadsheetWorkerDecodesUTF8Text(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	script := `
const assert = require('node:assert/strict'), fs = require('node:fs'), vm = require('node:vm');
const XLSX = require('../../assets/file-vendor/xlsx.full.min.js');
const cases = [
 {name:'csv', fs:',', text:'Name,City\nJosé,Zürich\n李雷,東京\n'},
 {name:'tsv', fs:'\t', text:'Name\tCity\nJosé\tZürich\n李雷\t東京\n'},
];
for (const {name, text} of cases) {
 for (const bom of ["", String.fromCharCode(0xFEFF)]) {
  const bytes = Buffer.from(bom + text, 'utf8');
  const input = Uint8Array.from(bytes).buffer;
  let output;
  const context = {XLSX, TextDecoder, importScripts(){}, postMessage(value){output=structuredClone(value)}, close(){}};
  vm.createContext(context);
  vm.runInContext(fs.readFileSync('../../assets/files/file-spreadsheet-worker.js','utf8'), context);
  context.onmessage({data:input});
  assert.equal(output.error, undefined, name);
  const rows = output.sheets[0].rows;
  assert.deepEqual(rows, [['Name','City'],['José','Zürich'],['李雷','東京']], name + ' bom=' + (bom ? 'yes' : 'no'));
 }
}
`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("spreadsheet worker utf-8 decoding: %v\n%s", err, output)
	}
}

func TestSpreadsheetWorkerCSVSeparators(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	script := `
const assert = require('node:assert/strict'), fs = require('node:fs'), vm = require('node:vm');
const XLSX = require('../../static/dist/vendor/xlsx.full.min.js');
const worker = fs.readFileSync('../../static/dist/file-spreadsheet-worker.js','utf8');
const tags = 'red;blue;green;gold;pink';
const rows = [['Name','Tags'],['Ada',tags],['Bo','orange']];
for (const [text, expected] of [
 ['Name,Tags\nAda,'+tags+'\nBo,orange\n', rows],
 ['Name,Tags\nAda,"'+tags+'"\nBo,orange\n', rows],
 ['Name,Tags\r\n"Ada, ""A""\nLovelace",'+tags+'\r\nBo,orange', [rows[0],['Ada, "A"\nLovelace',tags],rows[2]]],
 ['Name;Tags\nAda;red,blue\nBo;orange', [rows[0],['Ada','red,blue'],rows[2]]],
 ['sep=value,Tags\nAda,'+tags+'\nBo,orange\n', [['sep=value','Tags'],rows[1],rows[2]]],
 ['sep=;\nName;Tags\nAda;red,blue', [rows[0],['Ada','red,blue']]],
]) {
 let output;
 const context = {XLSX, TextDecoder, importScripts(){}, postMessage(value){output=structuredClone(value)}, close(){}};
 vm.runInNewContext(worker, context);
 context.onmessage({data:{buffer:new TextEncoder().encode(text).buffer, csv:true}});
 assert.equal(output.error, undefined, text);
 const sheet = output.sheets[0];
 assert.equal(sheet.totalRows, expected.length, text);
 assert.equal(sheet.totalColumns, 2, text);
 assert.deepEqual(sheet.rows, expected, text);
 assert.equal(sheet.truncated, false, text);
}
`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("spreadsheet worker CSV separators: %v\n%s", err, output)
	}
}

func TestSpreadsheetWorkerDelimitedTableHeaders(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	script := `
const assert = require('node:assert/strict'), fs = require('node:fs'), vm = require('node:vm');
const XLSX = require('../../static/dist/vendor/xlsx.full.min.js');
const worker = fs.readFileSync('../../static/dist/file-spreadsheet-worker.js','utf8');
for (const [format, separator] of [['csv', ','], ['tsv', '\t']]) {
 const check = (bytes, expected) => {
  let output;
  const context = {XLSX, TextDecoder, TextEncoder, importScripts(){}, postMessage(value){output=structuredClone(value)}, close(){}};
  vm.runInNewContext(worker, context);
  context.onmessage({data:{buffer:Uint8Array.from(bytes).buffer, csv:format==='csv', tsv:format==='tsv'}});
  const label = format + ' ' + bytes.toString();
  assert.equal(output.error, undefined, label);
  assert.equal(output.sheets.length, 1, label);
  const sheet = output.sheets[0];
  assert.equal(sheet.totalRows, expected.length, label);
  assert.equal(sheet.totalColumns, expected[0]?.length || 0, label);
  assert.deepEqual(sheet.rows, expected, label);
  assert.equal(sheet.truncated, false, label);
 };
 const counts = header => [[header,'ROW_COUNT'],['orders','42'],['customers','17']];
 const encode = rows => rows.map(row => row.join(separator)).join('\n') + '\n';
 for (const header of ['TABLE_NAME', 'TABLE', 'TABL', '"TABLE_NAME"', 'Table_name']) {
  check(Buffer.from(encode(counts(header))), counts(header.replaceAll('"', '')));
 }
 const rows = counts('TABLE_NAME');
 const latin1 = [['TABLE_NAME','ROW_COUNT'],['café','42']];
 check(Buffer.from(encode(latin1), 'latin1'), latin1);
 const withBOM = '\uFEFF' + encode(rows);
 check(Buffer.from(withBOM), rows);
 check(Buffer.from(withBOM, 'utf16le'), rows);
 check(Buffer.from(withBOM, 'utf16le').swap16(), rows);
 check(Buffer.alloc(0), []);
 if (format === 'csv') {
  check(Buffer.from('TABLE_NAME;ROW_COUNT\norders;42\ncustomers;17\n'), rows);
  check(Buffer.from('sep=;\nTABLE_NAME;ROW_COUNT\norders;42\ncustomers;17\n'), rows);
  check(Buffer.from('TABLE_NAME,ROW_COUNT\n"orders, ""東京""",42\n'), [['TABLE_NAME','ROW_COUNT'],['orders, "東京"','42']]);
 }
}
`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("spreadsheet worker delimited table headers: %v\n%s", err, output)
	}
}
