package pages

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/openvibely/openvibely/web/static"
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
 XLSX.utils.book_append_sheet(workbook, {'!ref':'A1:XFD10001', B4:{t:'s',v:'kept'}, A5:{t:'e',v:0}, B5:{t:'n',v:0.5,z:'0%'}, XFD10001:{t:'e',v:7}}, 'Wide'+i);
}
XLSX.utils.book_append_sheet(workbook, {}, 'Empty');
// Supply the parsed sparse workbook directly: fixture serialization also walks
// the entire declared range, which is unrelated to the preview allocation.
XLSX.read = () => workbook;
const input = new ArrayBuffer(0);
// Fail before allocating if a regression requests the original 163 million cells.
const original = XLSX.utils.sheet_to_json;
let allocated = 0;
XLSX.utils.sheet_to_json = function(sheet, options) {
 const range = options.range, rows = range.e.r-range.s.r+1, columns = range.e.c-range.s.c+1;
 assert.equal(range.s.r,0); assert.equal(range.s.c,0);
 assert.ok(columns <= 100, 'column cap must apply before expansion');
 assert.ok(rows * columns <= 100000, 'per-sheet cell cap must apply before expansion');
 allocated += rows * columns;
 assert.ok(allocated <= 200000, 'workbook allocation must be bounded');
 return original(sheet, options);
};
let output;
const context = {XLSX, TextDecoder, importScripts(){}, postMessage(value){output=value}, close(){}};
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
assert.deepEqual(output.sheets[0].rows[4].slice(0,2),['#NULL!','50%']);
assert.equal(output.sheets[2].rows.length,0);
assert.equal(output.sheets[3].truncated,false);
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
 {name:'utf-16le bom', bytes:utf16, rows:[['Name','City'],['José','Zürich']]},
];
for (const {name, bytes, rows: expected} of cases) {
  const input = Uint8Array.from(bytes).buffer;
  let output;
  const context = {XLSX, TextDecoder, importScripts(){}, postMessage(value){output=value}, close(){}};
  vm.createContext(context);
  vm.runInContext(fs.readFileSync('../../assets/files/file-spreadsheet-worker.js','utf8'), context);
  context.onmessage({data:input});
  assert.equal(output.error, undefined, name);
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
 {name:'utf16 tsv', bytes:utf16('Name\tNote\nAda\ta,b,c,d\n'), rows:[['Name','Note'],['Ada','a,b,c,d']]},
 {name:'nul-containing tsv', bytes:Buffer.concat([Buffer.from('Name\tNote\nAda\ta,b,c,d\n', 'utf8'), Buffer.from([0])]), rows:[['Name','Note'],['Ada','a,b,c,d'],['\u0000','']]},
];
for (const {name, bytes, rows: expected} of cases) {
 const input = Uint8Array.from(bytes).buffer;
 let output;
 const context = {XLSX, TextDecoder, importScripts(){}, postMessage(value){output=value}, close(){}};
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
  const context = {XLSX, TextDecoder, importScripts(){}, postMessage(value){output=value}, close(){}};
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
 const context = {XLSX, TextDecoder, importScripts(){}, postMessage(value){output=value}, close(){}};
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

func TestSpreadsheetWorkerLoadsSheetJSOnlyWhenNeeded(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	script := `
const assert = require('node:assert/strict'), fs = require('node:fs'), vm = require('node:vm');
const XLSX = require('../../assets/file-vendor/xlsx.full.min.js');
const worker = fs.readFileSync('../../static/dist/file-spreadsheet-worker.js', 'utf8');
const sheets = fs.readFileSync('../../static/dist/file-sheets.js', 'utf8');
assert.ok(sheets.includes("new Worker('" + process.argv[2] + "')"));
function parse(text, format, expectLibrary) {
 let output, imports = 0, closed = 0;
 const context = {
  TextDecoder,
  importScripts(path) {
   assert.equal(path, process.argv[1]);
   imports++;
   context.XLSX = XLSX;
  },
  postMessage(value) { output = value },
  close() { closed++ }
 };
 vm.runInNewContext(worker, context);
 context.onmessage({data:{buffer:new TextEncoder().encode(text).buffer, [format]:true}});
 assert.equal(imports, Number(expectLibrary), text.slice(0, 40));
 assert.equal(closed, 1);
 assert.equal(output.error, undefined);
 return JSON.parse(JSON.stringify(output.sheets));
}
for (const format of ['csv', 'tsv']) {
 const separator = format === 'csv' ? ',' : '\t';
 const text = 'Task,Owner,Count\r\nReview PR,Alex,0\r\nReport,Mary Smith,123456789\r\n'.replaceAll(',', separator);
 // The original bare request always goes through SheetJS.
 assert.deepEqual(parse(text, format, false), parse(text, 'unknown', true));
}
for (const text of [
 'Task,Owner\nReport,"Doe, Jane"', 'Task,Owner\nReport,Zoë', 'Task,Owner\nReport,',
 'Task,Owner\nReport', 'Task,Owner\nReport,001', 'Task,Owner\nReport,2026-01-01',
 'Task,Owner\nReport,=A1', 'Task;Owner\nReport;Alex', 'ID,Name\n1,Alex',
 'TABLE,Value\nReport,Alex', 'Task,Owner\n' + 'Report,Alex\n'.repeat(1000),
 'Task,Owner\nReport,' + 'A'.repeat(32768), ('a,'.repeat(100)+'a\n').repeat(2)
]) parse(text, 'csv', true);
`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, node, "-e", script, static.URL("vendor/xlsx.full.min.js"), static.URL("file-spreadsheet-worker.js")).CombinedOutput(); err != nil {
		t.Fatalf("spreadsheet worker lazy parsing: %v\n%s", err, output)
	}
}
