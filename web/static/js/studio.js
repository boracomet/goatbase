const base = '/project/default'
const $ = (s, r = document) => r.querySelector(s)
const $$ = (s, r = document) => [...r.querySelectorAll(s)]

export function toast(text, bad) {
  const d = document.createElement('div')
  d.setAttribute('role', bad ? 'alert' : 'status')
  d.className = 'rounded-md border bg-overlay floating-surface-shadow-md px-4 py-3 text-sm max-w-md ' + (bad ? 'border-destructive-400' : '')
  d.textContent = text
  $('#toasts').append(d)
  setTimeout(() => d.remove(), bad ? 9000 : 4000)
}

export async function post(url, body) {
  const r = await fetch(url, { method: 'POST', body })
  const j = await r.json().catch(() => ({ message: r.statusText || 'The server did not answer.' }))
  if (!r.ok) throw new Error(j.message)
  return j
}

export function done(j) {
  if (j.message) sessionStorage.setItem('toast', j.message)
  if (j.redirect) location.assign(j.redirect)
  else location.reload()
}
const kept = sessionStorage.getItem('toast')
if (kept) { sessionStorage.removeItem('toast'); toast(kept) }

// ---- popovers and menus: a trigger followed by its <template>
let pop
function closePop() {
  if (!pop) return
  pop.el.remove(); pop.trigger.dataset.state = 'closed'; pop.trigger.setAttribute('aria-expanded', 'false')
  pop = null
}
export function openPop(trigger, node, at) {
  closePop()
  const el = document.createElement('div')
  el.dataset.popper = ''
  el.append(node)
  document.body.append(el)
  for (const c of $$('input[type=checkbox]', el)) c.checked = filters[trigger.dataset.filterBy]?.has(c.value) ?? false
  const t = at ? { left: at.x, right: at.x, top: at.y, bottom: at.y, width: 0 } : trigger.getBoundingClientRect(), p = el.getBoundingClientRect()
  if (trigger.hasAttribute('data-popover')) el.style.minWidth = t.width + 'px'
  const left = trigger.hasAttribute('data-menu') ? t.right - p.width : t.left
  el.style.left = Math.max(8, Math.min(left, innerWidth - p.width - 8)) + 'px'
  el.style.top = Math.max(8, Math.min(t.bottom + p.height + 8 > innerHeight && t.top > p.height ? t.top - p.height - 4 : t.bottom + 4, innerHeight - p.height - 8)) + 'px'
  trigger.dataset.state = 'open'; trigger.setAttribute('aria-expanded', 'true')
  pop = { el, trigger, top: trigger.getBoundingClientRect().top }
  $('input,[role=menuitem]', el)?.focus({ preventScroll: true })
  return { el, close: closePop }
}

let added = 1000 // numbers of new columns stay clear of existing ones

// ---- dialogs and sheets
export function mount(html, opener) {
  const t = document.createElement('template')
  t.innerHTML = html
  const el = t.content.firstElementChild
  el.opener = opener
  document.body.append(el)
  showIf(el)
  $('input:not([type=hidden]):not([readonly]),select,textarea', el)?.focus()
  return el
}
function closeOverlay(el) { el.remove(); el.opener?.focus?.() }
export async function openForm(name, opener) {
  const r = await fetch(`${base}/_/form/${name}`)
  if (!r.ok) return toast((await r.json().catch(() => ({}))).message || 'The form could not be opened.', true)
  mount(await r.text(), opener)
}
function confirmBox(b) {
  const url = b.dataset.actionUrl, all = document.createElement('input')
  const el = confirmThen(b.dataset.confirm, b.dataset.text || '', b.dataset.button || 'Confirm', () => post(`${base}/_/action/${url}${all.checked ? '&cascade=1' : ''}`), b)
  if (/^drop-(relation|column)/.test(url)) {
    const l = document.createElement('label')
    all.type = 'checkbox'; all.className = 'gb-check'; l.className = 'flex items-center gap-2 px-5 pb-4 text-sm'
    l.append(all, 'Also delete everything that depends on it (cascade)'); $('[data-body]', el).after(l)
  }
}
// confirmThen asks first; run may throw, which keeps the dialog open.
export function confirmThen(title, text, button, run, opener) {
  const el = mount($('#confirm').innerHTML, opener)
  $('h2', el).textContent = title
  $('[data-body]', el).textContent = text
  const ok = $('[data-ok]', el)
  $('span', ok).textContent = button
  $('[data-close]', el).focus()
  ok.onclick = async () => {
    ok.disabled = true
    try { const j = await run(); j ? done(j) : closeOverlay(el) }
    catch (e) { ok.disabled = false; const p = $('[data-error]', el); p.hidden = false; p.textContent = e.message }
  }
  return el
}

// data-show-if="field=a|b" shows a field only for those values of another.
function showIf(root) {
  for (const e of $$('[data-show-if]', root)) {
    const [name, values] = e.dataset.showIf.split('=')
    const f = $(`[name="${name}"]`, e.closest('form'))
    e.hidden = !values.split('|').includes(f?.value ?? '')
  }
}

function setSwitch(b, on) {
  b.setAttribute('aria-checked', on)
  for (const e of [b, b.firstElementChild]) { e.toggleAttribute('data-checked', on); e.toggleAttribute('data-unchecked', !on) }
  const i = b.parentElement.querySelector('input[type=hidden]')
  if (i) { i.value = on ? 'true' : ''; i.dispatchEvent(new Event('change', { bubbles: true })) }
}

const actions = {
  user: b => openPop(b, $('#usermenu').content.cloneNode(true)),
  sql: () => location.assign(base + '/sql/new'),
  search: b => palette(b),
  sidebar: () => document.querySelector('[data-collapse]')?.click(),
}
for (const n of ['connect', 'help', 'advisor', 'assistant']) actions[n] = async b => {
  b.disabled = true
  try { const r = await fetch(`${base}/_/panel/${n}`); const t = await r.text(); if (!r.ok) return toast(JSON.parse(t).message, true); const el = $('[data-assistant]', mount(t, b)); if (el) (await import('assistant')).open(el) }
  catch (e) { toast('The panel could not be opened.', true) } finally { b.disabled = false }
}
function palette(b) {
  const el = mount($('#palette').innerHTML, b)
  const list = $$('a', el), input = $('input', el)
  input.oninput = () => { const q = input.value.toLowerCase(); list.forEach(a => { a.hidden = !a.textContent.toLowerCase().includes(q) }) }
  input.onkeydown = e => { if (e.key === 'Enter') list.find(a => !a.hidden)?.click() }
}

document.addEventListener('click', e => {
  const t = e.target
  if (pop && !pop.el.contains(t) && !pop.trigger.contains(t)) closePop()
  const b = t.closest('button,a,[data-overlay]')
  if (!b) return
  if (b.matches('[data-overlay]')) { if (t === b) closeOverlay(b); return }
  if (b.matches('[data-close]')) return closeOverlay(b.closest('[data-overlay]'))
  if (b.matches('[data-menu],[data-popover]')) {
    if (pop?.trigger === b) return closePop()
    return openPop(b, b.nextElementSibling.content.cloneNode(true))
  }
  if (b.dataset.theme) { document.cookie = `theme=${b.dataset.theme};path=/;max-age=31536000;samesite=lax`; return location.reload() }
  if (b.dataset.copy !== undefined) { navigator.clipboard.writeText(b.dataset.copy).then(() => toast('Copied to clipboard')); return }
  const opener = pop?.el.contains(b) ? pop.trigger : b
  if (b.dataset.post) { b.disabled = true; return post(`${base}/_/action/${b.dataset.post}`).then(done, x => { b.disabled = false; toast(x.message, true) }) }
  if (b.dataset.reveal !== undefined) { const i = b.parentElement.querySelector('[data-secret]'), v = i.value; i.value = i.dataset.secret; i.dataset.secret = v; b.textContent = b.textContent.trim() === 'Reveal' ? 'Hide' : 'Reveal'; return }
  if (b.dataset.ctab) { const o = b.closest('[data-overlay]'); $$('[data-ctab]', o).forEach(x => x.setAttribute('aria-selected', x === b)); $$('[data-cpane]', o).forEach((x, i) => { x.hidden = i !== +b.dataset.ctab }); return }
  if (b.dataset.confirm) { closePop(); return confirmBox(b) }
  if (b.dataset.form) { closePop(); return openForm(b.dataset.form, opener) }
  if (b.dataset.action && actions[b.dataset.action]) return actions[b.dataset.action](b)
  if (b.matches('[role=switch]') && !b.disabled) return setSwitch(b, b.getAttribute('aria-checked') !== 'true')
  if (b.matches('[data-list-add]')) { b.before($('template', b.parentElement).content.cloneNode(true)); $$('input', b.parentElement).at(-1).focus() }
  if (b.matches('[data-list-remove]')) b.parentElement.remove()
  if (b.matches('[data-setnull]')) { const c = b.parentElement, f = $('[name^="v:"]', c); f.value = ''; $('input[type=hidden]', c).value = 'null'; if (f.placeholder !== undefined) f.placeholder = 'NULL' }
  if (b.matches('[data-delcol]')) b.closest('[data-colrow]').remove()
  if (b.matches('[data-addcol]')) {
    const box = b.closest('[data-columns]'), d = document.createElement('div')
    d.innerHTML = $('template', box).innerHTML.replaceAll('cN.', `c${++added}.`).replaceAll('value="N"', `value="${added}"`)
    const r = d.firstElementChild; $('template', box).before(r); $('input:not([type=hidden])', r).focus()
  }
})
document.addEventListener('change', e => { if (e.target.matches('form[data-autosubmit] select')) return e.target.form.requestSubmit(); const f = e.target.closest('form'); if (f) showIf(f) })
document.addEventListener('submit', async e => {
  if (e.target.closest('[data-assistant]')) return
  const f = e.target
  if (!f.closest('[data-overlay]')) return
  e.preventDefault()
  const ok = $('[type=submit]', f), err = $('[data-error]', f)
  ok.disabled = true; err.hidden = true
  try { done(await post(f.action, f.enctype === 'multipart/form-data' ? new FormData(f) : new URLSearchParams(new FormData(f)))) }
  catch (x) { ok.disabled = false; err.hidden = false; err.textContent = x.message }
})
document.addEventListener('keydown', e => {
  if (e.key === 'Escape') { if (pop) { const t = pop.trigger; closePop(); t.focus() } else { const o = $$('[data-overlay]').at(-1); if (o) closeOverlay(o) } }
  if ((e.metaKey || e.ctrlKey) && e.key === 'k') { e.preventDefault(); palette() }
  if (pop && (e.key === 'ArrowDown' || e.key === 'ArrowUp')) {
    const i = $$('[role=menuitem],a', pop.el).filter(x => !x.hidden); if (!i.length) return
    e.preventDefault(); const n = i.indexOf(document.activeElement) + (e.key === 'ArrowDown' ? 1 : -1); i[(n + i.length) % i.length].focus()
  }
  const o = $$('[data-overlay]').at(-1)
  if (o && e.key === 'Tab') {
    const f = $$('button,input:not([type=hidden]),select,textarea,a[href]', o).filter(x => !x.disabled && x.offsetParent); if (!f.length) return
    if (e.shiftKey && document.activeElement === f[0]) { e.preventDefault(); f.at(-1).focus() }
    else if (!e.shiftKey && document.activeElement === f.at(-1)) { e.preventDefault(); f[0].focus() }
  }
})
document.addEventListener('scroll', e => { if (pop && !pop.el.contains(e.target) && Math.abs(pop.trigger.getBoundingClientRect().top - pop.top) > 4) closePop() }, true)

const filters = {}
let query = '', activeOnly = false
function applyFilters() {
  for (const r of $$('[data-row]')) {
    r.hidden = !r.dataset.row.toLowerCase().includes(query) || (activeOnly && r.dataset.active === 'false') ||
      Object.entries(filters).some(([k, v]) => v.size && !v.has(r.dataset[k]))
  }
}
document.addEventListener('input', e => {
  const t = e.target, cell = t.closest('[data-cellfield]')
  if (cell) $('input[type=hidden]', cell).value = t.tagName === 'SELECT' && t.value === '' ? 'null' : 'value'
  if (t.matches('[data-filter-rows]')) { query = t.value.toLowerCase(); applyFilters() }
  if (t.matches('[data-filter-list]')) $$('a', t.closest('[data-popper]')).forEach(a => { a.hidden = !a.textContent.toLowerCase().includes(t.value.toLowerCase()) })
  const by = pop?.trigger.dataset.filterBy
  if (by && t.type === 'checkbox') {
    const set = filters[by] ??= new Set()
    t.checked ? set.add(t.value) : set.delete(t.value); applyFilters()
  }
})
document.addEventListener('click', e => {
  const d = e.target.closest('[data-dismiss]')
  if (d) { document.cookie = `hide-${d.dataset.dismiss}=1;path=/;max-age=31536000;samesite=lax`; d.closest('[data-notice]').remove() }
  const v = e.target.closest('[data-show]')
  if (v) { activeOnly = v.dataset.show === 'active'; $$('[data-show]', v.parentElement).forEach(x => x.setAttribute('aria-pressed', x === v)); applyFilters() }
})
for (const i of $$('[data-filter-rows]')) if (i.value) { query = i.value.toLowerCase(); applyFilters() }
