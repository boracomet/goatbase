import { toast, confirmThen } from 'studio'
const $ = (s, r = document) => r.querySelector(s), $$ = (s, r = document) => [...r.querySelectorAll(s)]
document.addEventListener('click', e => {
  const b = e.target.closest('button'); if (!b) return
  if (b.dataset.detail) {
    const el = confirmThen(b.dataset.detail, '', b.dataset.code ? 'Copy' : 'Close', async () => { if (b.dataset.code) { await navigator.clipboard.writeText(b.dataset.code); toast('Copied to clipboard') } }, b), p = $('[data-body]', el)
    const pre = document.createElement(b.dataset.code ? 'pre' : 'p'); pre.textContent = b.dataset.code || b.dataset.text; if (b.dataset.code) pre.className = 'text-xs font-mono whitespace-pre-wrap break-all max-h-96 overflow-auto'; p.append(pre)
    if (b.dataset.link) { const a = document.createElement('a'); a.href = b.dataset.link; a.target = '_blank'; a.rel = 'noopener noreferrer'; a.textContent = 'How to fix this issue'; a.className = 'underline block mt-3'; p.append(a) }
    if (!b.dataset.code) { const no = $('[data-close]', el), ok = $('[data-ok]', el); ok.className = no.className; no.remove(); ok.focus() } // nothing to confirm here
  }
  if (b.dataset.csv !== undefined) {
    const q = v => `"${v.trim().replaceAll('"', '""')}"`, rows = $$('.gb-results tr').filter(r => !r.hidden).map(r => [...r.children].map(c => q(c.textContent)).join(','))
    const a = document.createElement('a'); a.href = URL.createObjectURL(new Blob([rows.join('\n')], { type: 'text/csv' })); a.download = document.title.split('|')[0].trim().toLowerCase().replaceAll(' ', '-') + '.csv'; a.click()
  }
  if (b.dataset.copyprompt !== undefined) navigator.clipboard.writeText(`Connect this app to its backend with @supabase/supabase-js.\n\nProject URL: ${b.dataset.url}\nPublishable key: ${b.dataset.key}\n\n1. Install @supabase/supabase-js.\n2. Put the URL and the key in environment variables.\n3. Create one shared client with createClient(url, key).\n4. Turn on Row Level Security for every table and write policies before reading or writing data from the browser.\n5. Never put a secret or service_role key in the browser.`).then(() => toast('Copied to clipboard'))
})
$('[data-graphql]')?.addEventListener('submit', async e => {
  e.preventDefault(); const f = e.target, out = $('[data-out]', f); out.textContent = '...'
  try { const r = await fetch('/graphql/v1', { method: 'POST', headers: { 'content-type': 'application/json', apikey: f.dataset.key, authorization: 'Bearer ' + f.dataset.key }, body: JSON.stringify({ query: $('#gq').value, variables: JSON.parse($('#gv').value || '{}') }) }); const t = await r.text(); try { out.textContent = JSON.stringify(JSON.parse(t), null, 2) } catch { out.textContent = t } } catch (x) { out.textContent = x.message }
})
if ($('#schema')) visualizer()

function visualizer() {
  const box = $('#schema'), { tables, links } = JSON.parse($('#schema-data').textContent), W = 240, H = 26, icons = [...$('#schema-icons').content.querySelectorAll('svg')]
  const key = 'goatbase-schema-' + box.dataset.schema, stage = document.createElement('div'), svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg'); stage.className = 'absolute left-0 top-0 gb-stage'; svg.setAttribute('class', 'absolute overflow-visible text-foreground-lighter'); stage.append(svg); box.append(stage)
  let pos = {}, view = { x: 40, y: 40, k: 1 }; try { pos = JSON.parse(localStorage.getItem(key)) || {} } catch {}
  const L = links || [], byId = new Map(tables.map(t => [t.id, t])), height = t => H * ((t.cols?.length || 0) + 1) + 2
  for (const t of tables) {
    const d = t.el = document.createElement('div'); d.className = 'absolute rounded border bg-surface-100 text-xs overflow-hidden select-none'; d.style.width = W + 'px'; d.dataset.table = t.name
    const h = document.createElement('div'); h.className = 'flex items-center gap-2 px-2 bg-alternative cursor-move border-b'; h.style.height = H + 'px'; h.append(icons[5].cloneNode(true), t.name); d.append(h)
    for (const c of t.cols || []) { const r = document.createElement('div'); r.className = 'flex items-center gap-1 px-2 border-b last:border-none'; r.style.height = H + 'px'; if (c.pk) r.append(icons[0].cloneNode(true)); r.append(icons[c.nn ? 4 : 3].cloneNode(true)); if (c.id) r.append(icons[1].cloneNode(true)); if (c.u) r.append(icons[2].cloneNode(true)); const n = document.createElement('span'); n.textContent = c.n; n.className = 'truncate grow ml-1'; const y = document.createElement('span'); y.textContent = c.t; y.className = 'font-mono text-foreground-lighter truncate'; r.append(n, y); d.append(r) }
    d.ondblclick = () => location.assign('/project/default/editor/' + t.id); stage.append(d)
    h.onpointerdown = e => { e.stopPropagation(); h.setPointerCapture(e.pointerId); const s = { x: e.clientX, y: e.clientY, ...{ px: pos[t.name].x, py: pos[t.name].y } }; h.onpointermove = m => { pos[t.name] = { x: s.px + (m.clientX - s.x) / view.k, y: s.py + (m.clientY - s.y) / view.k }; draw() }; h.onpointerup = () => { h.onpointermove = null; localStorage.setItem(key, JSON.stringify(pos)) } }
  }
  // Tables stand to the left of the ones they point to; the rest fill a grid below.
  function layout() {
    const linked = new Set(L.filter(l => byId.has(l.b) && l.a !== l.b).flatMap(l => [l.a, l.b])), depth = new Map(), seen = new Set()
    const go = id => { if (depth.has(id)) return depth.get(id); if (seen.has(id)) return 0; seen.add(id); const d = Math.max(-1, ...L.filter(l => l.a === id && l.b !== id && byId.has(l.b)).map(l => go(l.b))) + 1; depth.set(id, d); return d }
    linked.forEach(go); const max = Math.max(0, ...depth.values()), ys = {}
    let bottom = 0; for (const id of linked) { const t = byId.get(id), c = max - depth.get(id); if (!t) continue; pos[t.name] = { x: c * (W + 80), y: ys[c] || 0 }; ys[c] = (ys[c] || 0) + height(t) + 40; bottom = Math.max(bottom, ys[c]) }
    const rest = tables.filter(t => !linked.has(t.id)), n = Math.max(1, Math.ceil(Math.sqrt(rest.length))), cy = Array(n).fill(bottom)
    for (const t of rest) { const c = cy.indexOf(Math.min(...cy)); pos[t.name] = { x: c * (W + 40), y: cy[c] }; cy[c] += height(t) + 40 }
  }
  function draw() {
    stage.style.transform = `translate(${view.x}px,${view.y}px) scale(${view.k})`; stage.style.transformOrigin = '0 0'
    for (const t of tables) { t.el.style.left = pos[t.name].x + 'px'; t.el.style.top = pos[t.name].y + 'px' }
    svg.replaceChildren(...L.filter(l => byId.has(l.a) && byId.has(l.b)).map(l => {
      const a = byId.get(l.a), b = byId.get(l.b), y = (t, c) => pos[t.name].y + H * (1.5 + Math.max(0, t.cols.findIndex(x => x.n === c))), right = pos[a.name].x <= pos[b.name].x
      const x1 = pos[a.name].x + (right ? W : 0), x2 = pos[b.name].x + (right && a !== b && pos[a.name].x + W < pos[b.name].x ? 0 : W), m = x2 >= x1 && right && a !== b && pos[a.name].x + W < pos[b.name].x ? (x1 + x2) / 2 : Math.max(x1, x2) + 24
      const p = document.createElementNS('http://www.w3.org/2000/svg', 'path'); p.setAttribute('d', `M${x1} ${y(a, l.ac)}H${m}V${y(b, l.bc)}H${x2}`); p.setAttribute('fill', 'none'); p.setAttribute('stroke', 'currentColor'); return p
    }))
  }
  function fit() { const r = box.getBoundingClientRect(), xs = tables.map(t => pos[t.name].x), ys = tables.map(t => pos[t.name].y), w = Math.max(...xs) + W - Math.min(...xs), h = Math.max(...tables.map(t => pos[t.name].y + height(t))) - Math.min(...ys); const k = Math.min(1, (r.width - 80) / w, (r.height - 80) / h); view = { k, x: (r.width - w * k) / 2 - Math.min(...xs) * k, y: (r.height - h * k) / 2 - Math.min(...ys) * k }; draw() }
  if (tables.some(t => !pos[t.name])) { pos = {}; layout() } fit()
  box.onpointerdown = e => { if (e.button) return; box.setPointerCapture(e.pointerId); const s = { x: e.clientX - view.x, y: e.clientY - view.y }; box.onpointermove = m => { view.x = m.clientX - s.x; view.y = m.clientY - s.y; draw() }; box.onpointerup = () => { box.onpointermove = null } }
  box.onwheel = e => { e.preventDefault(); if (e.ctrlKey || e.metaKey) { const r = box.getBoundingClientRect(), k = Math.min(2, Math.max(.1, view.k * Math.exp(-e.deltaY / 200))), x = e.clientX - r.left, y = e.clientY - r.top; view = { k, x: x - (x - view.x) * k / view.k, y: y - (y - view.y) * k / view.k } } else { view.x -= e.deltaX; view.y -= e.deltaY } draw() }
  box.onkeydown = e => { const d = { ArrowLeft: [60, 0], ArrowRight: [-60, 0], ArrowUp: [0, 60], ArrowDown: [0, -60] }[e.key]; if (d) { e.preventDefault(); view.x += d[0]; view.y += d[1]; draw() } else if ('+-'.includes(e.key)) { view.k = Math.min(2, Math.max(.1, view.k * (e.key === '+' ? 1.2 : 1 / 1.2))); draw() } }
  $('[data-autolayout]').onclick = () => { pos = {}; layout(); localStorage.setItem(key, JSON.stringify(pos)); fit() }
  $('[data-findtable]').oninput = e => { const q = e.target.value.toLowerCase(), t = q && tables.find(t => t.name.toLowerCase().includes(q)); tables.forEach(x => { x.el.style.outline = x === t ? '1px solid #24b47e' : '' }); if (t) { const r = box.getBoundingClientRect(); view.x = r.width / 2 - (pos[t.name].x + W / 2) * view.k; view.y = r.height / 2 - (pos[t.name].y + height(t) / 2) * view.k; draw() } }
  $('[data-copysql]').onclick = () => { const i = n => /^[a-z_][a-z0-9_]*$/.test(n) ? n : `"${n.replaceAll('"', '""')}"`, s = i(box.dataset.schema); navigator.clipboard.writeText('-- For context only, not meant to be run.\n\n' + tables.map(t => `create table ${s}.${i(t.name)} (\n${[...(t.cols || []).map(c => `  ${i(c.n)} ${c.t}${c.nn ? ' not null' : ''}${c.u ? ' unique' : ''}`), ...((t.cols || []).some(c => c.pk) ? [`  primary key (${t.cols.filter(c => c.pk).map(c => i(c.n)).join(', ')})`] : []), ...L.filter(l => l.a === t.id && byId.has(l.b)).map(l => `  foreign key (${i(l.ac)}) references ${s}.${i(byId.get(l.b).name)} (${i(l.bc)})`)].join(',\n')}\n);`).join('\n\n')).then(() => toast('Copied to clipboard')) }
}
