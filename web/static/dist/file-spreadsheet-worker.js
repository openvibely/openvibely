// Only accept rectangular exports whose displayed values are already literal.
// Quotes, ambiguous separators, dates, padded numbers and workbook formats
// all need the full SheetJS parser. Keep this smaller than the preview caps.
function plainSheet(text, separator) {
  if (!text || text.length > 32768) return null;
  // SheetJS sniffs SYLK and DIF signatures before delimiter detection.
  if (text.startsWith('ID') || text.startsWith('TABL')) return null;
  const lines = text.split(/\r?\n/);
  if (lines[lines.length - 1] === '') lines.pop();
  if (lines.length < 2 || lines.length > 1000) return null;
  const rows = lines.map(line => line.split(separator));
  const columns = rows[0].length;
  if (columns < 2 || columns > 100) return null;
  const literal = /^(?:[A-Za-z]+(?: [A-Za-z]+)*|0|[1-9][0-9]{0,8})$/;
  for (const row of rows) {
    if (row.length !== columns || !row.every(value => literal.test(value))) return null;
  }
  return {name: 'Sheet1', rows, totalRows: rows.length, totalColumns: columns, truncated: false};
}

// Compare logical record widths before overriding SheetJS's frequency-based guess.
function consistentColumns(text, separator) {
  let quoted = false, start = 0, fields = 1, width = 0, records = 0;
  for (let i = 0; i <= text.length; i++) {
    const c = text[i];
    if (c === '"') {
      if (quoted && text[i + 1] === '"') i++;
      else quoted = !quoted;
    } else if (!quoted && c === separator) {
      fields++;
    } else if (!quoted && (c === '\n' || c === '\r' || i === text.length)) {
      if (i > start) {
        if (fields < 2 || (width && fields !== width)) return false;
        width = fields;
        records++;
      }
      start = i + 1;
      fields = 1;
    }
  }
  return !quoted && records > 1;
}

onmessage = event => {
  try {
    // Requests are {buffer, tsv, csv}; a bare ArrayBuffer is still accepted and parsed with SheetJS's guessed delimiter.
    const request = event.data && event.data.buffer ? event.data : {buffer: event.data};
    const bytes = new Uint8Array(request.buffer);
    // Binary workbooks (ZIP/OLE containers, UTF-16 text) contain NUL bytes or fail strict UTF-8
    // decoding. Other input is plain-text CSV/TSV, which must be decoded as UTF-8 explicitly
    // because SheetJS otherwise treats the bytes as a legacy single-byte codepage.
    let text = null;
    if (bytes.length && !bytes.includes(0)) {
      try { text = new TextDecoder('utf-8', {fatal: true}).decode(bytes); } catch (_) { text = null; }
    }
    const plain = (request.csv || request.tsv) && plainSheet(text, request.tsv ? '\t' : ',');
    if (plain) {
      postMessage({sheets: [plain]});
      close();
      return;
    }
    // Without an explicit separator SheetJS guesses one, so commas inside TSV values create extra columns.
    // FS applies to every text path, including UTF-16 and NUL-containing TSV that falls through to the array path.
    const options = {bookVBA: false, cellHTML: false};
    if (request.tsv) options.FS = '\t';
    else if (request.csv && text && !/^sep=.[\r\n]/i.test(text) && consistentColumns(text, ',') &&
             !consistentColumns(text, ';') && !consistentColumns(text, '\t')) {
      options.FS = ',';
      // SheetJS ignores FS for any leading "sep=". Declare the comma so the header stays data.
      if (text.startsWith('sep=')) text = 'sep=,\n' + text;
    }
    importScripts('/static/vendor/xlsx.full.min.js?v=cc015130aa85');
    const workbook = text !== null
      ? XLSX.read(text, {type: 'string', ...options})
      : XLSX.read(request.buffer, {type: 'array', ...options});
    const maxRows = 10001, maxColumns = 100, maxSheetCells = 100000;
    let remainingCells = 200000;
    const sheets = workbook.SheetNames.map(name => {
      const sheet = workbook.Sheets[name];
      const end = XLSX.utils.decode_range(sheet['!ref'] || 'A1').e;
      const totalRows = sheet['!ref'] ? end.r + 1 : 0;
      const totalColumns = totalRows ? end.c + 1 : 0;
      // Bound both dimensions and the workbook's total allocation before expanding
      // sparse cells. Keep coordinates anchored at A1, including blank rows.
      const columns = Math.min(totalColumns, maxColumns);
      const rowCount = columns ? Math.min(totalRows, maxRows, Math.floor(Math.min(maxSheetCells, remainingCells) / columns)) : 0;
      const range = {s: {r: 0, c: 0}, e: {r: rowCount - 1, c: columns - 1}};
      const rows = rowCount ? XLSX.utils.sheet_to_json(sheet, {
        header: 1, blankrows: true, range, defval: '', raw: false
      }).map((row, r) => row.map((value, c) => {
        // SheetJS replaces errors with defval or null. Look up only those
        // candidates inside the preview, without evaluating formulas.
        if (value === '' || value === null) {
          const cell = sheet[XLSX.utils.encode_cell({r, c})];
          if (cell?.t === 'e') return cell.w || XLSX.utils.format_cell(cell) || '#ERROR!';
        }
        return String(value);
      })) : [];
      remainingCells -= rowCount * columns;
      return {name, rows, totalRows, totalColumns, truncated: totalRows > rowCount || totalColumns > columns};
    });
    postMessage({sheets});
  } catch (error) {
    postMessage({error: 'Could not read this spreadsheet: ' + error.message});
  }
  close();
};
