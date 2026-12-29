import { toast, post, done, mount, openForm, openPop, confirmThen } from 'studio'
import { tabs, collapse } from 'tabs'
tabs(); collapse()
const base = '/project/default', $ = (s, r = document) => r.querySelector(s), $$ = (s, r = document) => [...r.querySelectorAll(s)]
const grid = $('#grid')
if (grid) start()

function start() {
  const oid = grid.dataset.oid, editable = grid.dataset.editable === 'true', rdg = $('.rdg', grid)
  const cols = $$('[data-col]', grid).map(e => e.dataset)
  const json = body => fetch(`${base}/_/rows/${oid}`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) })
    .then(async r => { const j = await r.json(); if (!r.ok) throw new Error(j.message); return j })
  const key = row => JSON.parse(row.dataset.key)
  const value = c => c.querySelector('[data-isnull]') ? null : (c.querySelector('span') ?? c).textContent
  const go = f => { const u = new URL(location); f(u.searchParams); location.assign(u) }

  // filters: "column operator value"
  const ops = { '=': 'eq', '!=': 'neq', '<>': 'neq', '>=': 'gte', '<=': 'lte', '>': 'gt', '<': 'lt', like: 'like', ilike: 'ilike', in: 'in', is: 'is' }
  $('[data-filter-form]')?.addEventListener('submit', e => {
    e.preventDefault()
    const q = e.target.q.value.trim()
    const c = cols.map(c => c.name).sort((a, b) => b.length - a.length).find(n => q.startsWith(n))
    const m = c && q.slice(c.length).match(/^\s*(=|!=|<>|>=|<=|>|<|(?:like|ilike|in|is)\b)\s*(.*)$/i)
    if (!m) return toast('Write a filter as: column = value. Operators: = <> > < >= <= like ilike in is', true)
    go(p => { p.append('filter', `${c}:${ops[m[1].toLowerCase()]}:${m[2]}`); p.delete('page') })
  })
  $('[data-page-form]')?.addEventListener('submit', e => { e.preventDefault(); go(p => p.set('page', e.target.page.value)) })

  // selection
  const boxes = $$('.rdg-row input[type=checkbox]', grid), all = $('[data-select-all]')
  const picked = () => boxes.filter(b => b.checked).map(b => b.closest('.rdg-row'))
  function selection() {
    const n = picked().length
    all.checked = n > 0 && n === boxes.length; all.indeterminate = n > 0 && n < boxes.length
    boxes.forEach(b => b.closest('.rdg-row').setAttribute('aria-selected', b.checked))
    $('[data-default-bar]').hidden = n > 0; $('[data-selection-bar]').hidden = n === 0
    $('[data-count]').textContent = `${n} row${n > 1 ? 's' : ''} selected`
    $('[data-delete-selected]').hidden = !editable
  }
  if (all) {
    all.onchange = () => { boxes.forEach(b => { b.checked = all.checked }); selection() }
    let last = -1
    boxes.forEach((b, i) => { b.onclick = e => { if (e.shiftKey && last >= 0) for (let k = Math.min(i, last); k <= Math.max(i, last); k++) boxes[k].checked = b.checked; last = i; selection() } })
  }
  const remove = rows => confirmThen(`Delete ${rows.length} row${rows.length > 1 ? 's' : ''}`, 'This cannot be undone.', 'Delete', () => {
    if (rows.some(r => !r.dataset.key)) throw new Error('Add a primary key to this table to change its rows here.')
    return json({ op: 'delete', keys: rows.map(key) })
  })
  const record = r => Object.fromEntries($$('[data-c]', r).map(c => [cols[c.dataset.c].name, value(c)]))
  const copy = t => navigator.clipboard.writeText(t).then(() => toast('Copied to clipboard'))
  grid.addEventListener('click', e => {
    if (e.target.closest('[data-delete-selected]')) remove(picked())
    if (e.target.closest('[data-copy-selected]')) copy(JSON.stringify(picked().map(record), null, 2))
    const x = e.target.closest('[data-expand]')
    if (x) editRow(x.closest('.rdg-row'))
  })
  document.addEventListener('click', e => {
    if (e.target.closest('[data-truncate]')) confirmThen('Delete all rows', 'Every row of this table will be deleted. This cannot be undone.', 'Delete all rows', () => json({ op: 'truncate' }))
    if (e.target.closest('[data-import]')) mount($('#importcsv').innerHTML)
  })
  const editRow = (r, dup) => r.dataset.key ? openForm(`row?oid=${oid}&key=${encodeURIComponent(r.dataset.key)}${dup ? '&copy=1' : ''}`, r) : toast('Add a primary key to this table to change its rows here.', true)

  // context menu
  if (rdg) rdg.addEventListener('contextmenu', e => {
    const cell = e.target.closest('[data-c]'); if (!cell) return
    e.preventDefault(); cell.focus()
    const node = $('#rowmenu').content.cloneNode(true), row = cell.parentElement
    if (!editable || !row.dataset.key) node.querySelector('[data-needs-key]').remove()
    const name = cols[cell.dataset.c].name
    const run = { copy: () => copy(value(cell) ?? ''), copyrow: () => copy(JSON.stringify(record(row))), edit: () => editRow(row), duplicate: () => editRow(row, true), delete: () => remove([row]),
      filter: () => go(p => { const v = value(cell); p.append('filter', v === null ? `${name}:is:null` : `${name}:eq:${v}`); p.delete('page') }) }
    const pop = openPop(cell, node, { x: e.clientX, y: e.clientY })
    pop.el.addEventListener('click', x => { const b = x.target.closest('[data-cell]'); if (b) { pop.close(); run[b.dataset.cell]() } })
  })

  // edit in place
  function edit(cell) {
    const col = cols[cell.dataset.c], row = cell.parentElement
    if (!editable || col.ro === 'true') return
    if (!row.dataset.key || cell.hasAttribute('data-cut')) return editRow(row)
    const old = value(cell), r = cell.getBoundingClientRect()
    const list = col.type === 'bool' ? ['true', 'false'] : col.enum?.split('\n')
    const i = document.createElement(list ? 'select' : 'textarea'); i.className = 'gb-cellinput'
    if (list) for (const v of [...(col.null === 'true' ? [''] : []), ...list]) i.add(new Option(v || 'NULL', v))
    i.value = list ? (old ?? '').toLowerCase() === 'true' || (old ?? '').toLowerCase() === 'false' ? old.toLowerCase() : old ?? '' : old ?? ''
    Object.assign(i.style, { left: r.left + 'px', top: r.top + 'px', width: Math.max(r.width, 180) + 'px', height: (list ? r.height : Math.max(r.height, Math.min(180, 21 * (i.value.split('\n').length + 0.6)))) + 'px' })
    i.setAttribute('aria-label', `Edit ${col.name}`)
    document.body.append(i); i.focus(); i.select?.()
    let ended = false
    const stop = async (save, nul) => {
      if (ended) return; ended = true
      const v = nul || (list && i.value === '') ? null : i.value
      i.remove(); cell.focus({ preventScroll: true })
      const same = v === old || (list && col.type === 'bool' && v === old?.toLowerCase())
      if (!save || same || (old === null && v === '' && !/text|char/.test(col.type))) return
      try { await json({ op: 'update', keys: [key(row)], set: { [col.name]: v } }); location.reload() } catch (e) { toast(e.message, true) }
    }
    i.onkeydown = e => {
      e.stopPropagation()
      if (e.key === 'Escape') stop(false)
      if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); stop(true) }
      if (e.key === 'Backspace' && (e.metaKey || e.ctrlKey) && col.null === 'true') { e.preventDefault(); stop(true, true) }
    }
    i.onblur = () => stop(true)
  }
  if (rdg) {
    rdg.addEventListener('mousedown', e => { const c = e.target.closest('[data-c]'); if (c && !e.target.closest('a')) c.focus({ preventScroll: true }) })
    rdg.addEventListener('dblclick', e => { const c = e.target.closest('[data-c]'); if (c) edit(c) })
    rdg.addEventListener('keydown', e => {
      const c = e.target.closest('[data-c]'); if (!c || e.target !== c) return
      const n = +c.dataset.c, row = c.parentElement
      const to = { ArrowLeft: () => $(`[data-c="${n - 1}"]`, row), ArrowRight: () => $(`[data-c="${n + 1}"]`, row), ArrowUp: () => row.previousElementSibling && $(`[data-c="${n}"]`, row.previousElementSibling), ArrowDown: () => row.nextElementSibling && $(`[data-c="${n}"]`, row.nextElementSibling) }[e.key]
      if (to) { e.preventDefault(); to()?.focus() }
      if (e.key === 'Enter') { e.preventDefault(); edit(c) }
      if (e.key === 'c' && (e.metaKey || e.ctrlKey) && !getSelection().toString()) copy(value(c) ?? '')
    })
    // column widths
    const wkey = 'goatbase-widths-' + oid, w = getComputedStyle(rdg).gridTemplateColumns.split(' ')
    let kept = {}; try { kept = JSON.parse(localStorage.getItem(wkey)) || {} } catch {}
    cols.forEach((c, i) => { if (kept[c.name]) w[i + 1] = kept[c.name] + 'px' })
    const apply = () => { rdg.style.gridTemplateColumns = w.join(' ') }
    if (Object.keys(kept).length) apply()
    $$('[data-resize]', rdg).forEach((h, i) => {
      h.onpointerdown = e => {
        e.preventDefault(); h.setPointerCapture(e.pointerId)
        const x = e.clientX, from = parseFloat(w[i + 1])
        h.onpointermove = m => { const n = Math.max(80, from + m.clientX - x); w[i + 1] = n + 'px'; kept[cols[i].name] = n; apply() }
        h.onpointerup = () => { h.onpointermove = h.onpointerup = null; localStorage.setItem(wkey, JSON.stringify(kept)) }
      }
    })
  }
}
