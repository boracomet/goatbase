import { toast } from 'studio'
const base = '/project/default', key = 'gobibase-assistant'
const el = (tag, cls = '', text) => { const e = document.createElement(tag); if (cls) e.className = cls; if (text != null) e.textContent = text; return e }

// Markdown becomes DOM nodes, never HTML, so an answer cannot inject anything.
function inline(p, text) {
  for (const t of text.split(/(`[^`]+`|\*\*[^*]+\*\*|\[[^\]]+\]\(https:\/\/[^)\s]+\))/)) {
    let m
    if (t.length > 2 && t[0] === '`' && t.at(-1) === '`') p.append(el('code', 'text-code-inline', t.slice(1, -1)))
    else if (t.length > 4 && t.startsWith('**') && t.endsWith('**')) p.append(el('strong', '', t.slice(2, -2)))
    else if ((m = /^\[([^\]]+)\]\((https:\/\/\S+)\)$/.exec(t))) { const a = el('a', 'underline', m[1]); a.href = m[2]; a.title = m[2]; a.target = '_blank'; a.rel = 'noopener noreferrer'; p.append(a) }
    else p.append(t)
  }
  return p
}
function code(text, lang) {
  const box = el('div', 'rounded-md border bg-surface-100 overflow-hidden my-2'), bar = el('div', 'flex items-center justify-between px-3 py-1 border-b text-xs text-foreground-light'), copy = el('button', 'hover:text-foreground', 'Copy')
  copy.type = 'button'; copy.onclick = () => navigator.clipboard.writeText(text).then(() => toast('Copied to clipboard'))
  bar.append(el('span', '', lang || 'code'), copy); box.append(bar, el('pre', 'px-3 py-2 text-xs font-mono overflow-auto gb-aicode', text)); return box
}
function markdown(text) {
  const out = document.createDocumentFragment()
  text.split(/^```/m).forEach((part, i) => {
    if (i % 2) { const n = part.indexOf('\n'); return out.append(code(n < 0 ? '' : part.slice(n + 1).trimEnd(), n < 0 ? part : part.slice(0, n).trim())) }
    let list, para
    for (const line of part.split('\n')) {
      let m
      if (!line.trim()) { para = null; continue }
      if ((m = /^#{1,6}\s+(.*)/.exec(line))) { out.append(inline(el('h3', 'text-sm font-medium mt-4 mb-1'), m[1])); list = para = null }
      else if ((m = /^\s*(?:([-*])|\d+[.)])\s+(.*)/.exec(line))) {
        const tag = m[1] ? 'ul' : 'ol'
        if (list?.localName !== tag) out.append(list = el(tag, (m[1] ? 'list-disc' : 'list-decimal') + ' pl-5 space-y-1 my-2'))
        list.append(inline(el('li'), m[2])); para = null
      } else if (para) { para.append(' '); inline(para, line) }
      else { list = null; out.append(para = inline(el('p', 'my-2'), line)) }
    }
  })
  return out
}

const labels = { list_tables: 'Listed tables', list_policies: 'Listed policies', list_functions: 'Listed functions', list_extensions: 'Listed extensions', get_advisors: 'Checked the advisors', list_edge_functions: 'Listed Edge Functions', load_knowledge: 'Read the guidelines' }

export function open(root) {
  const $ = s => root.querySelector(s), log = $('[data-log]'), form = $('form'), input = $('textarea'), send = $('[data-send]'), stop = $('[data-stop]')
  let msgs = [], busy
  try { msgs = JSON.parse(sessionStorage.getItem(key)) || [] } catch { }
  const save = () => { try { sessionStorage.setItem(key, JSON.stringify(msgs)) } catch { sessionStorage.removeItem(key) } }
  const down = () => { log.scrollTop = log.scrollHeight }
  const pending = () => { const done = new Set(msgs.filter(m => m.role === 'tool').map(m => m.tool_call_id)); return msgs.flatMap(m => m.tool_calls || []).filter(c => !done.has(c.id)) }

  function result(content, box) {
    let r; try { r = JSON.parse(content) } catch { box.append(el('p', 'px-3 py-2 text-xs text-foreground-light border-t', content)); return }
    if (!r.columns?.length) { box.append(el('p', 'px-3 py-2 text-xs text-foreground-light border-t', 'Success. No rows returned')); return }
    const wrap = el('div', 'overflow-auto border-t gb-aicode'), t = el('table', 'gb-results'), h = el('tr'), b = el('tbody')
    r.columns.forEach(c => h.append(el('th', '', c))); r.rows.forEach(x => { const tr = el('tr'); x.forEach(v => tr.append(el('td', v == null ? 'text-foreground-muted' : '', v ?? 'NULL'))); b.append(tr) })
    const head = el('thead'); head.append(h); t.append(head, b); wrap.append(t); box.append(wrap)
  }
  function query(call) {
    let a = {}; try { a = JSON.parse(call.function.arguments) } catch { }
    const sql = String(a.sql || ''), box = el('div', 'rounded-md border bg-surface-100 overflow-hidden my-3'), done = msgs.find(m => m.tool_call_id === call.id)
    box.append(el('div', 'px-3 py-2 border-b text-xs text-foreground', a.label || 'SQL query'), el('pre', 'px-3 py-2 text-xs font-mono overflow-auto gb-aicode', sql))
    if (done) { result(done.content, box); return box }
    if (/\b(drop|truncate)\b/i.test(sql) || sql.split(';').some(s => /\b(delete\s+from|update)\b/i.test(s) && !/\bwhere\b/i.test(s))) box.append(el('p', 'px-3 py-2 text-xs text-warning border-t', 'This query has destructive operations. They cannot be undone.'))
    const bar = el('div', 'flex items-center justify-between gap-2 px-3 py-2 border-t text-xs text-foreground-light'), btns = el('div', 'flex gap-2 shrink-0')
    const answer = async content => { msgs.push({ role: 'tool', tool_call_id: call.id, content }); save(); draw(); if (!pending().length) await ask() }
    const no = $('[data-skip]').content.firstElementChild.cloneNode(true), yes = $('[data-run]').content.firstElementChild.cloneNode(true)
    no.onclick = () => answer('The user chose not to run this query.')
    yes.onclick = async () => {
      no.disabled = yes.disabled = true
      try {
        const r = await fetch(base + '/_/query', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ sql, limit: '100' }) }), j = await r.json()
        if (!r.ok) return answer(`Error: ${j.code ? j.code + ': ' : ''}${j.message}`)
        const rows = []; let size = 0
        for (const x of j.rows.slice(0, 100)) { if ((size += JSON.stringify(x).length) > 30000) break; rows.push(x) }
        answer(JSON.stringify({ columns: j.columns, rows, total: j.rows.length, tag: j.tag }))
      } catch { no.disabled = yes.disabled = false; toast('The server did not answer.', true) }
    }
    btns.append(no, yes); bar.append(el('span', '', 'The result is sent to the AI service.'), btns); box.append(bar); return box
  }
  function draw() {
    log.replaceChildren(); $('[data-start]').hidden = msgs.length > 0; log.hidden = !msgs.length
    for (const m of msgs) {
      if (m.role === 'user') log.append(el('div', 'rounded-md bg-surface-200 px-3 py-2 my-3 text-sm whitespace-pre-wrap', m.content))
      if (m.role !== 'assistant') continue
      const d = el('div', 'text-sm text-foreground-light'); if (m.content) d.append(markdown(m.content))
      for (const c of m.tool_calls || []) d.append(c.function.name === 'execute_sql' ? query(c) : el('p', 'text-xs text-foreground-lighter my-1', labels[c.function.name] || c.function.name))
      log.append(d)
    }
    down()
  }
  async function ask() {
    busy = new AbortController(); send.hidden = true; stop.hidden = false
    const live = el('div', 'text-sm text-foreground-light'), wait = el('p', 'text-xs text-foreground-lighter my-2', 'Thinking…'); let text = '', error
    log.append(live, wait); down()
    try {
      const r = await fetch(base + '/_/assistant', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ messages: msgs }), signal: busy.signal })
      if (!r.ok) throw new Error((await r.json().catch(() => ({}))).message || 'The server did not answer.')
      const rd = r.body.pipeThrough(new TextDecoderStream()).getReader(); let buf = ''
      for (;;) {
        const { value, done } = await rd.read(); if (done) break
        const lines = (buf += value).split('\n'); buf = lines.pop()
        for (const l of lines) {
          const e = JSON.parse(l), near = log.scrollHeight - log.scrollTop - log.clientHeight < 80
          if (e.text) { text += e.text; live.replaceChildren(markdown(text)) }
          if (e.tool) wait.textContent = (labels[e.tool] || e.tool) + '…'
          if (e.keep) { msgs.push(e.keep); save(); if (e.keep.role === 'assistant' && e.keep.content) text += '\n\n' }
          if (e.error) error = e.error
          if (near) down()
        }
      }
    } catch (e) { if (e.name !== 'AbortError') error = e.message; else if (text.trim() && msgs.at(-1).role === 'user') msgs.push({ role: 'assistant', content: text }) }
    save(); busy = null; send.hidden = false; stop.hidden = true; draw()
    if (error) { log.append(el('p', 'text-sm text-destructive my-3', error)); down() }
  }
  form.onsubmit = e => {
    e.preventDefault(); const t = input.value.trim(); if (!t || busy) return
    for (const c of pending()) msgs.push({ role: 'tool', tool_call_id: c.id, content: 'The user did not run this query.' })
    msgs.push({ role: 'user', content: t }); input.value = ''; save(); draw(); ask()
  }
  input.onkeydown = e => { if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); form.requestSubmit() } }
  stop.onclick = () => busy?.abort()
  $('[data-new]').onclick = () => { busy?.abort(); msgs = []; save(); draw(); input.focus() }
  root.querySelectorAll('[data-idea]').forEach(b => { b.onclick = () => { input.value = b.dataset.idea; input.focus() } })
  draw()
}
