// Open tables and queries, kept in this browser like the original does.
const base = '/project/default'
export function tabs() {
  const el = document.querySelector('[data-tabs]')
  if (!el) return
  const set = el.dataset.tabs, key = 'gobibase-tabs-' + set, path = { editor: '/editor', sql: '/sql' }[set]
  let list = []
  try { list = JSON.parse(localStorage.getItem(key)) || [] } catch {}
  const { id, name } = el.dataset
  if (id && id !== 'new') { const t = list.find(x => x.id === id); t ? t.name = name : list.push({ id, name }) }
  const save = () => localStorage.setItem(key, JSON.stringify(list.slice(-20)))
  save()
  const show = id === 'new' ? [...list, { id, name }] : list
  for (const t of show) {
    const d = document.createElement('div'); d.className = 'gb-tab'; d.setAttribute('role', 'tab'); d.setAttribute('aria-selected', t.id === id)
    const a = document.createElement('a'); a.href = `${base}${path}/${encodeURIComponent(t.id)}`; a.className = 'truncate flex items-center gap-2'; a.append(document.querySelector('#tabicon')?.content.cloneNode(true) ?? '', t.name)
    const x = document.createElement('button'); x.type = 'button'; x.textContent = '×'; x.setAttribute('aria-label', 'Close ' + t.name)
    x.onclick = () => {
      list = list.filter(y => y.id !== t.id); save(); d.remove()
      if (t.id === id) location.assign(base + path + (list.length ? '/' + encodeURIComponent(list.at(-1).id) : set === 'sql' ? '/new' : ''))
    }
    d.append(a, x); el.append(d)
  }
  const plus = document.createElement('a'); plus.href = base + path + (set === 'sql' ? '/new' : ''); plus.setAttribute('aria-label', 'New tab')
  plus.className = 'flex items-center justify-center w-10 h-full hover:bg-surface-100 shrink-0 border-b text-foreground-lighter'; plus.textContent = '+'
  const rest = document.createElement('div'); rest.className = 'grow h-full border-b'
  if (show.length) el.append(plus, rest)
  const recent = document.querySelector(`[data-recent="${set}"]`)
  if (recent && list.length) recent.replaceChildren(...list.slice().reverse().map(t => {
    const a = document.createElement('a'); a.href = `${base}${path}/${encodeURIComponent(t.id)}`; a.className = 'text-sm text-foreground-light hover:text-foreground py-1.5'; a.textContent = t.name; return a
  }))
}
export function collapse() {
  const p = document.getElementById('panel-left'), b = document.querySelector('[data-collapse]')
  if (p && b) b.onclick = () => { p.hidden = !p.hidden }
}
