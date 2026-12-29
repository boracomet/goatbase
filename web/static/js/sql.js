import { toast, confirmThen } from 'studio'
import { tabs, collapse } from 'tabs'
tabs(); collapse()
const base = '/project/default', $ = (s, r = document) => r.querySelector(s), root = $('#sql')
const send = async (url, body) => {
  const r = await fetch(base + url, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) })
  const j = await r.json(); if (!r.ok) throw Object.assign(new Error(j.message), j); return j
}
const forget = (from, to) => { try { const k = 'goatbase-tabs-sql'; let l = JSON.parse(localStorage.getItem(k)) || []; l = to ? l.map(t => t.id === from ? { id: to, name: to } : t) : l.filter(t => t.id !== from); localStorage.setItem(k, JSON.stringify(l)) } catch {} }
document.addEventListener('click', e => {
  const b = e.target.closest('[data-snippet]'); if (!b) return
  const n = b.dataset.name, url = '/_/snippets/' + encodeURIComponent(n)
  if (b.dataset.snippet === 'delete') return confirmThen(`Delete query "${n}"`, 'This cannot be undone.', 'Delete', async () => { const j = await send(url, { op: 'delete' }); forget(n); return j })
  const to = prompt('Name of the query', n)
  if (to && to !== n) send(url, { op: 'rename', to }).then(j => { forget(n, to); location.assign(j.redirect) }, x => toast(x.message, true))
})
if (root) {
  require.config({ paths: { vs: '/static/monaco/vs' } })
  require(['vs/editor/editor.main', 'vs/basic-languages/pgsql/pgsql'], start, e => toast('The editor could not be loaded: ' + e, true))
}

function start() {
  const dark = () => document.documentElement.dataset.theme === 'dark'
  monaco.editor.defineTheme('studio-dark', { base: 'vs-dark', inherit: true, rules: [{ token: '', background: '1f1f1f' }, { token: 'string.sql', foreground: '24b47e' }, { token: 'comment', foreground: '666666' }, { token: 'predefined.sql', foreground: 'D4D4D4' }], colors: { 'editor.background': '#1f1f1f' } })
  monaco.editor.defineTheme('studio-light', { base: 'vs', inherit: true, rules: [{ token: 'string.sql', foreground: '24b47e' }, { token: 'comment', foreground: '666666' }], colors: {} })
  let name = root.dataset.name
  const text = $('[data-fallback]').value
  const ed = monaco.editor.create($('[data-editor]'), { value: text, language: 'pgsql', theme: dark() ? 'studio-dark' : 'studio-light', automaticLayout: true, fontSize: 13, minimap: { enabled: false }, wordWrap: 'on', scrollBeyondLastLine: false, padding: { top: 4 }, fixedOverflowWidgets: true, tabSize: 2 })
  window.sqlEditor = ed; ed.focus()

  // autosave
  const saved = $('[data-saved]'); let timer, chain = Promise.resolve()
  const save = () => {
    const sql = ed.getValue(); if (!name && !sql.trim()) return chain
    if (!name) { name = 'Untitled query ' + Math.floor(Math.random() * 900 + 100); history.replaceState(null, '', base + '/sql/' + encodeURIComponent(name)) }
    saved.textContent = 'Saving…'
    return chain = chain.then(() => send('/_/snippets/' + encodeURIComponent(name), { op: 'save', sql })).then(() => { saved.textContent = 'Saved' }, e => { saved.textContent = 'Not saved'; toast(e.message, true) })
  }
  ed.onDidChangeModelContent(() => { saved.textContent = 'Unsaved'; clearTimeout(timer); timer = setTimeout(save, 1000) })
  addEventListener('pagehide', () => { if (saved.textContent === 'Unsaved' && name) navigator.sendBeacon(base + '/_/snippets/' + encodeURIComponent(name), new Blob([JSON.stringify({ op: 'save', sql: ed.getValue() })], { type: 'application/json' })) })

  let last, view = 'results'
  const out = $('[data-results]'), stats = $('[data-stats]'), button = $('[data-run]')
  const p = (t, c = 'text-foreground-light') => { const e = document.createElement('p'); e.className = 'm-0 px-4 py-4 text-sm whitespace-pre-wrap font-mono ' + c; e.textContent = t; return e }
  const risky = /\b(drop\s+(table|schema|database|column|view|function)|truncate|delete\s+from|update)\b/i
  async function run() {
    const sel = ed.getSelection(), sql = sel && !sel.isEmpty() ? ed.getModel().getValueInRange(sel) : ed.getValue()
    if (!sql.trim()) return
    const plain = sql.replace(/--.*|\/\*[\s\S]*?\*\/|'(?:[^']|'')*'/g, ' ')
    const noWhere = plain.split(';').some(s => /^\s*(delete\s+from|update)\b/i.test(s) && !/\bwhere\b/i.test(s))
    if (/\b(drop|truncate)\b/i.test(plain) || noWhere) return confirmThen('Potential issue detected with your query', noWhere ? 'This query changes every row of a table: it has no WHERE clause.' : 'This query has destructive operations.', 'Run this query', () => { exec(sql); return null })
    exec(sql)
  }
  async function exec(sql) {
    button.disabled = true; stats.textContent = ''; out.replaceChildren(p('Running…'))
    monaco.editor.setModelMarkers(ed.getModel(), 'run', [])
    try {
      last = await send('/_/query', { sql, role: $('[data-role]').value, limit: $('[data-limit]').value }); show()
    } catch (e) {
      last = null; out.replaceChildren(p(`ERROR: ${e.code ? e.code + ': ' : ''}${e.message}`, 'text-warning'))
      if (e.position && sql === ed.getValue()) { const a = ed.getModel().getPositionAt(e.position - 1); monaco.editor.setModelMarkers(ed.getModel(), 'run', [{ severity: 8, message: e.message, startLineNumber: a.lineNumber, startColumn: a.column, endLineNumber: a.lineNumber, endColumn: a.column + 1 }]) }
    }
    button.disabled = false
  }
  function show() {
    if (!last) return
    stats.textContent = `${last.rows.length} row${last.rows.length === 1 ? '' : 's'}${last.cut ? ' (cut off)' : ''} · ${last.ms} ms`
    if (!last.columns.length) return out.replaceChildren(p('Success. No rows returned'))
    if (view === 'chart') return chart()
    if (!last.rows.length) return out.replaceChildren(p('Success. No rows returned'))
    const t = document.createElement('table'); t.className = 'gb-results'
    const h = t.createTHead().insertRow(); for (const c of last.columns) { const e = document.createElement('th'); e.textContent = c; h.append(e) }
    const b = t.createTBody()
    for (const r of last.rows) { const l = b.insertRow(); for (const v of r) { const c = l.insertCell(); if (v === null) { c.textContent = 'NULL'; c.className = 'text-foreground-muted' } else { c.textContent = v.length > 500 ? v.slice(0, 500) + '…' : v; c.title = v.slice(0, 2000) } } }
    out.replaceChildren(t)
  }
  // a bar chart of one numeric column over another column
  let cx = 0, cy = -1
  function chart() {
    const { columns, rows } = last, num = columns.map((_, i) => rows.some(r => r[i] !== null) && rows.every(r => r[i] === null || r[i] !== '' && isFinite(r[i])))
    if (cy < 0 || cy >= columns.length) cy = num.findLastIndex(Boolean); if (cx >= columns.length) cx = 0
    if (cy < 0) return out.replaceChildren(p('The results have no numeric column to draw.'))
    const pick = (label, v, set, ok) => { const l = document.createElement('label'), s = document.createElement('select'); l.className = 'text-xs text-foreground-light flex items-center gap-2'; s.className = 'gb-axis bg-surface-100 border rounded-md text-xs'; columns.forEach((c, i) => ok(i) && s.add(new Option(c, i, false, i === v))); s.onchange = () => { set(+s.value); chart() }; l.append(label, s); return l }
    const bar = document.createElement('div'); bar.className = 'flex gap-4 p-4'; bar.append(pick('X axis', cx, v => { cx = v }, () => true), pick('Y axis', cy, v => { cy = v }, i => num[i]))
    const data = rows.slice(0, 200), vals = data.map(r => +(r[cy] ?? 0)), max = Math.max(0, ...vals), min = Math.min(0, ...vals), span = max - min || 1, W = 900, H = 220, bw = W / data.length
    const ns = 'http://www.w3.org/2000/svg', svg = document.createElementNS(ns, 'svg'); svg.setAttribute('viewBox', `0 0 ${W} ${H}`); svg.setAttribute('role', 'img'); svg.setAttribute('aria-label', `${columns[cy]} by ${columns[cx]}`); svg.style.cssText = 'width:100%;height:240px;padding:0 16px'
    svg.setAttribute('preserveAspectRatio', 'none')
    data.forEach((r, i) => { const b = document.createElementNS(ns, 'rect'), v = vals[i]; b.setAttribute('x', i * bw + bw * .1); b.setAttribute('width', bw * .8); b.setAttribute('y', (max - Math.max(v, 0)) / span * H); b.setAttribute('height', Math.max(1, Math.abs(v) / span * H)); b.setAttribute('fill', 'hsl(var(--brand-default))'); const t = document.createElementNS(ns, 'title'); t.textContent = `${r[cx]}: ${r[cy]}`; b.append(t); svg.append(b) })
    const x = document.createElement('div'); const few = data.length <= 12; x.className = 'flex justify-between px-4 py-2 text-xs text-foreground-lighter'; x.append(...(few ? data : [data[0], data.at(-1)]).map(r => { const s = document.createElement('span'); s.textContent = s.title = r[cx]; if (few) s.className = 'flex-1 min-w-0 truncate text-center px-1'; return s }))
    out.replaceChildren(bar, svg, x)
  }
  for (const t of document.querySelectorAll('[data-tab]')) t.onclick = () => { view = t.dataset.tab; document.querySelectorAll('[data-tab]').forEach(x => x.setAttribute('aria-selected', x === t)); show() }
  button.onclick = run
  ed.addAction({ id: 'run', label: 'Run query', keybindings: [monaco.KeyMod.CtrlCmd | monaco.KeyCode.Enter], run })
  ed.addAction({ id: 'save', label: 'Save query', keybindings: [monaco.KeyMod.CtrlCmd | monaco.KeyCode.KeyS], run: () => { clearTimeout(timer); save() } })
  $('[data-prettify]').onclick = () => ed.executeEdits('format', [{ range: ed.getModel().getFullModelRange(), text: prettify(ed.getValue()) }])
  $('[data-export]').onclick = () => {
    if (!last?.columns.length) return toast('Run a query first.', true)
    const q = v => v === null ? '' : /[",\n\r]/.test(v) || v === '' ? '"' + v.replaceAll('"', '""') + '"' : v
    const a = document.createElement('a'); a.href = URL.createObjectURL(new Blob([[last.columns, ...last.rows].map(r => r.map(q).join(',')).join('\n')], { type: 'text/csv' })); a.download = (name || 'results') + '.csv'; a.click(); setTimeout(() => URL.revokeObjectURL(a.href), 1000)
  }
  const split = $('[data-split]')
  split.onpointerdown = e => { split.setPointerCapture(e.pointerId); const a = split.previousElementSibling, b = split.nextElementSibling, box = a.getBoundingClientRect(), tot = box.height + b.offsetHeight; split.onpointermove = m => { const h = Math.min(tot - 60, Math.max(60, m.clientY - box.top)); a.style.flex = `${h} 1 0`; b.style.flex = `${tot - h} 1 0` }; split.onpointerup = () => { split.onpointermove = null } }
}

// prettify lower-cases keywords and starts a line at every main clause; text in
// quotes, comments and function bodies stays as it is.
export function prettify(sql) {
  const parts = sql.match(/--[^\n]*|\/\*[\s\S]*?\*\/|\$(\w*)\$[\s\S]*?\$\1\$|[eE]?'(?:[^'\\]|''|\\.)*'|"(?:[^"]|"")*"|\s+|[A-Za-z_]\w*|[^\s\w]|\d[\w.]*/g) || []
  const kw = new Set('select from where group order by having limit offset insert into values update set delete join left right inner outer full cross on and or not null is in as distinct union all create table view function trigger drop alter add column primary key references default returning with case when then else end asc desc like ilike between exists using'.split(' '))
  const line = new Set(['select', 'from', 'where', 'group', 'order', 'having', 'limit', 'offset', 'insert', 'values', 'returning', 'union', 'set', 'join', 'left', 'right', 'inner', 'full', 'cross'])
  let o = '', depth = 0, prev = ''
  for (const t of parts) {
    if (/^\s+$/.test(t)) { if (o && !/\s$/.test(o)) o += ' '; continue }
    const l = t.toLowerCase(), word = kw.has(l) ? l : t
    if (t === '(') depth++
    if (t === ')') depth--
    if (depth === 0 && line.has(l) && o.trim() && !(['join', 'outer'].includes(l) && /^(left|right|inner|full|cross|outer)$/.test(prev)) && !(l === 'set' && prev !== 'update' && !/update/i.test(o.split(';').at(-1)))) o = o.trimEnd() + '\n'
    if (depth === 0 && (l === 'and' || l === 'or') && !/between/i.test(o.split('\n').at(-1))) o = o.trimEnd() + '\n  '
    o += word
    if (t.startsWith('--')) o += '\n'
    if (t === ';' && depth === 0) o += '\n\n'
    prev = l
  }
  return o.trim() + '\n'
}
