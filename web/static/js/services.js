import { toast, post, done, mount, openPop, confirmThen } from 'studio'
const base = '/project/default', $ = (s, r = document) => r.querySelector(s), $$ = (s, r = document) => [...r.querySelectorAll(s)]
const size = n => { let i = 0; for (; n >= 1024 && i < 4; i++) n /= 1024; return `${+n.toFixed(2)} ${['bytes', 'KB', 'MB', 'GB', 'TB'][i]}` }
const files = $('#files'), fn = $('#fn'), inspector = $('#inspector')
if (files) explorer(); if (fn) editor(); if (inspector) inspect()

// ask opens a small dialog with one text field; run may throw, which keeps it open.
function ask(title, label, value, button, run) {
  const el = confirmThen(title, '', button, async () => { const v = i.value.trim(); if (!v) throw new Error('Write a value first.'); await run(v) })
  const i = document.createElement('input'); i.value = value; i.setAttribute('aria-label', label); i.placeholder = label
  i.className = 'flex w-full rounded-md border border-control bg-field text-sm px-3 py-2 h-[34px]'
  $('[data-body]', el).append(i); i.focus(); i.select()
  i.onkeydown = e => { if (e.key === 'Enter') { e.preventDefault(); $('[data-ok]', el).click() } }
}

function explorer() {
  const bucket = files.dataset.bucket, list = $('[data-list]'), tpl = $('[data-row-template]'), keep = '.emptyFolderPlaceholder'
  let path = decodeURIComponent(location.hash.slice(1)), items = [], picked = new Set(), run = 0
  const enc = p => p.split('/').map(encodeURIComponent).join('/'), full = n => path ? `${path}/${n}` : n
  const api = async (method, url, body, json = true) => {
    const r = await fetch(`${base}/_/api/storage${url}`, { method, body: json && body ? JSON.stringify(body) : body, headers: json && body ? { 'content-type': 'application/json' } : body?.type ? { 'content-type': body.type } : {} })
    const j = await r.json().catch(() => ({})); if (!r.ok) throw new Error(j.message || r.statusText); return j
  }
  const ls = (prefix, offset = 0, search = '') => api('POST', '/object/list/' + encodeURIComponent(bucket), { prefix, limit: 200, offset, search, sortBy: { column: 'name', order: 'asc' } })
  // Every object below a folder, since a folder is only a part of the names.
  const below = async p => { const out = []; for (let o = 0; ; o += 200) { const l = await ls(p, o); for (const x of l) x.id ? out.push(`${p}/${x.name}`) : out.push(...await below(`${p}/${x.name}`)); if (l.length < 200) return out } }
  const names = async x => x.id ? [full(x.name)] : below(full(x.name))
  const remove = async xs => { const all = (await Promise.all(xs.map(names))).flat(); for (let i = 0; i < all.length; i += 500) await api('DELETE', '/object/' + encodeURIComponent(bucket), { prefixes: all.slice(i, i + 500) }) }
  const move = async (x, to) => { const from = full(x.name); for (const n of await names(x)) await api('POST', '/object/move', { bucketId: bucket, sourceKey: n, destinationKey: to + n.slice(from.length) }) }

  async function load(more) {
    const me = ++run
    try {
      const l = await ls(path, more ? items.length : 0, $('[data-find]').value.trim())
      if (me !== run) return
      items = more ? items.concat(l) : l
      if (!more) { picked.clear(); list.replaceChildren(); preview() }
      for (const x of l) if (x.name !== keep) list.append(line(x))
      $('[data-morefiles]').hidden = l.length < 200
      $('[data-empty]').hidden = !!list.children.length
      crumbs(); selection()
    } catch (e) { toast(e.message, true) }
  }
  function line(x) {
    const r = tpl.content.cloneNode(true).firstElementChild, m = x.metadata || {}; r.item = x
    $(x.id ? '[data-folder]' : '[data-file]', r).remove(); $('[data-name]', r).textContent = x.name
    if (x.id) { $('[data-size]', r).textContent = size(m.size || 0); $('[data-type]', r).textContent = m.mimetype || '-'; $('[data-time]', r).textContent = new Date(x.updated_at).toLocaleString() }
    $('input', r).setAttribute('aria-label', 'Select ' + x.name); $('[data-filemenu]', r).setAttribute('aria-label', `File ${x.name} actions`)
    return r
  }
  function crumbs() {
    const parts = path ? path.split('/') : [], nav = $('[data-path]'); nav.replaceChildren()
    ;[bucket, ...parts].forEach((n, i) => { if (i) nav.append('/'); const b = document.createElement('button'); b.type = 'button'; b.textContent = n; b.className = 'truncate text-foreground-light hover:text-foreground'; b.onclick = () => go(parts.slice(0, i).join('/')); nav.append(b) })
  }
  const go = p => { path = p; $('[data-find]').value = ''; history.replaceState(null, '', p ? '#' + encodeURIComponent(p) : location.pathname); load() }
  const selection = () => { $('[data-selection]').hidden = !picked.size; $('[data-count]').textContent = `${picked.size} selected`; $$('tr', list).forEach(r => { $('input', r).checked = picked.has(r.item) }); $('[data-all]').checked = !!picked.size && picked.size === list.children.length }
  const src = x => `${base}/_/api/storage/object/authenticated/${encodeURIComponent(bucket)}/${enc(full(x.name))}`
  function preview(x) {
    const a = $('[data-preview]'); a.hidden = !x; a.replaceChildren(); if (!x) return
    const m = x.metadata || {}, kind = (m.mimetype || '').split('/')[0], tag = { image: 'img', video: 'video', audio: 'audio' }[kind]
    if (tag) { const e = document.createElement(tag); e.src = src(x); e.className = 'w-full rounded border'; if (tag === 'img') e.alt = x.name; else e.controls = true; a.append(e) }
    const p = t => { const d = document.createElement('p'); d.textContent = t; d.className = 'break-all'; a.append(d); return d }
    p(x.name); p(`${m.mimetype || 'Unknown type'} - ${size(m.size || 0)}`).className = 'text-foreground-light'
    p('Added on ' + new Date(x.created_at).toLocaleString()).className = 'text-foreground-lighter'; p('Last modified ' + new Date(x.updated_at).toLocaleString()).className = 'text-foreground-lighter'
  }
  async function upload(fs) {
    let ok = 0; toast(`Uploading ${fs.length} file${fs.length === 1 ? '' : 's'}...`)
    for (const { file, name } of fs) {
      try { await api('POST', `/object/${encodeURIComponent(bucket)}/${enc(full(name))}`, file.type ? file : new Blob([file], { type: 'application/octet-stream' }), false); ok++ } catch (e) { toast(`${name}: ${e.message}`, true) }
    }
    if (ok) { toast(`Successfully uploaded ${ok} file${ok === 1 ? '' : 's'}`); load() }
  }
  const acts = {
    async url(x) {
      let u = files.dataset.url + '/' + enc(full(x.name))
      if (files.dataset.public !== 'true') { const j = await api('POST', `/object/sign/${encodeURIComponent(bucket)}/${enc(full(x.name))}`, { expiresIn: 604800 }); u = files.dataset.url.replace(/\/object\/public\/[^/]*$/, '') + j.signedURL }
      await navigator.clipboard.writeText(u); toast(files.dataset.public === 'true' ? 'Copied URL to clipboard' : 'Copied a URL that works for one week')
    },
    rename: x => ask('Rename ' + x.name, 'New name', x.name, 'Rename', async v => { if (v.includes('/')) throw new Error('A name cannot contain /.'); if (v !== x.name) await move(x, full(v)); load() }),
    move: x => mover([x]),
    download: x => { const a = document.createElement('a'); a.href = src(x); a.download = x.name; a.click() },
    delete: x => dropper([x]),
  }
  const mover = xs => ask(`Move ${xs.length === 1 ? xs[0].name : xs.length + ' items'}`, 'Folder (/ for the top)', path || '/', 'Move', async v => { const to = v.replace(/^\/+|\/+$/g, ''); for (const x of xs) if (to !== path) await move(x, to ? `${to}/${x.name}` : x.name); load() })
  const dropper = xs => confirmThen(`Delete ${xs.length === 1 ? xs[0].name : xs.length + ' items'}`, 'This cannot be undone.', 'Delete', async () => { await remove(xs); toast('Deleted'); load() })

  list.addEventListener('click', e => {
    const r = e.target.closest('tr'); if (!r) return; const x = r.item
    if (e.target.matches('input')) { e.target.checked ? picked.add(x) : picked.delete(x); return selection() }
    if (e.target.closest('[data-open]')) return x.id ? preview(x) : go(full(x.name))
    const b = e.target.closest('[data-filemenu]'); if (!b) return
    const m = $('[data-menu-template]').content.cloneNode(true); if (!x.id) for (const k of ['url', 'download']) $(`[data-do=${k}]`, m).remove()
    b.setAttribute('data-menu', ''); const { el, close } = openPop(b, m); b.removeAttribute('data-menu')
    el.onclick = async e => { const d = e.target.closest('[data-do]')?.dataset.do; if (!d) return; close(); try { await acts[d](x) } catch (e) { toast(e.message, true) } }
  })
  $('[data-all]').onchange = e => { picked = new Set(e.target.checked ? $$('tr', list).map(r => r.item) : []); selection() }
  $('[data-clear]').onclick = () => { picked.clear(); selection() }
  $('[data-delete]').onclick = () => dropper([...picked]); $('[data-move]').onclick = () => mover([...picked])
  $('[data-reload]').onclick = () => load(); $('[data-morefiles]').onclick = () => load(true)
  let wait; $('[data-find]').oninput = () => { clearTimeout(wait); wait = setTimeout(load, 250) }
  $('[data-newfolder]').onclick = () => ask('Create folder', 'Folder name', '', 'Create', async v => { if (v.includes('/')) throw new Error('A name cannot contain /.'); await api('POST', `/object/${encodeURIComponent(bucket)}/${enc(full(v))}/${keep}`, new Blob([''], { type: 'application/octet-stream' }), false); load() })
  $('[data-upload]').onchange = e => { upload([...e.target.files].map(file => ({ file, name: file.name }))); e.target.value = '' }
  const drop = $('[data-drop]'); drop.ondragover = e => e.preventDefault()
  drop.ondrop = async e => {
    e.preventDefault(); const out = []
    const walk = async (en, p) => { if (en.isFile) return out.push({ file: await new Promise((a, b) => en.file(a, b)), name: p + en.name }); const rd = en.createReader(); for (;;) { const l = await new Promise((a, b) => rd.readEntries(a, b)); if (!l.length) break; for (const x of l) await walk(x, p + en.name + '/') } }
    for (const en of [...e.dataTransfer.items].map(i => i.webkitGetAsEntry()).filter(Boolean)) await walk(en, '')
    if (out.length) upload(out)
  }
  load()
}

function editor() {
  const isNew = fn.dataset.new === 'true', source = JSON.parse($('[data-source]').textContent) || []
  let docs = isNew ? [{ name: 'index.ts', content: source[0].Content }] : source.map(f => ({ name: f.name, content: f.content }))
  let cur = Math.max(0, docs.findIndex(d => /^index\./.test(d.name))), ed
  const lang = n => /\.tsx?$/.test(n) ? 'ts-text' : /\.m?js$/.test(n) ? 'js-text' : 'plaintext'
  const tabs = () => $('[data-files]').replaceChildren(...docs.map((d, i) => { const b = document.createElement('button'); b.type = 'button'; b.textContent = d.name; b.setAttribute('aria-current', i === cur); b.className = 'block w-full text-left truncate px-6 py-1.5 text-sm ' + (i === cur ? 'bg-selection text-foreground' : 'text-foreground-light hover:bg-surface-300'); b.onclick = () => { cur = i; ed.setModel(docs[i].model); tabs() }; return b }))
  const add = d => { d.model = monaco.editor.createModel(d.content, lang(d.name)) }
  require.config({ paths: { vs: '/static/monaco/vs' } })
  const failed = e => toast('The editor could not be loaded: ' + e, true)
  require(['vs/editor/editor.main'], () => require(['vs/basic-languages/typescript/typescript', 'vs/basic-languages/javascript/javascript'], (ts, js) => {
    for (const [id, m] of [['ts-text', ts], ['js-text', js]]) { monaco.languages.register({ id }); monaco.languages.setMonarchTokensProvider(id, m.language); monaco.languages.setLanguageConfiguration(id, m.conf) }
    docs.forEach(add)
    ed = monaco.editor.create($('[data-editor]'), { model: docs[cur].model, theme: document.documentElement.dataset.theme === 'dark' ? 'vs-dark' : 'vs', automaticLayout: true, fontSize: 13, minimap: { enabled: false }, scrollBeyondLastLine: false, padding: { top: 16 } })
    window.fnEditor = ed; tabs()
  }, failed), failed)
  document.addEventListener('click', e => { const t = e.target.closest('[data-template]'); if (t) { docs[0].model.setValue(source[t.dataset.template].Content); cur = 0; ed.setModel(docs[0].model); tabs(); $('#fn-name').value = source[t.dataset.template].Value } })
  $('[data-addfile]').onclick = () => ask('Add a file', 'File name', 'lib.ts', 'Add', async v => { if (docs.some(d => d.name === v)) throw new Error('The file exists already.'); const d = { name: v, content: '' }; add(d); docs.push(d); cur = docs.length - 1; ed.setModel(d.model); tabs() })
  $('[data-deploy]').onclick = async e => {
    if (!ed) return; e.target.disabled = true
    try { done(await post(base + '/_/deploy', JSON.stringify({ name: isNew ? $('#fn-name').value.trim() : fn.dataset.name, new: isNew, files: docs.map(d => ({ name: d.name, content: d.model.getValue() })) }))) }
    catch (x) { toast(x.message, true); e.target.disabled = false }
  }
  if (isNew) return
  $('[data-test]').onclick = () => { const p = $('[data-testpane]'); p.hidden = !p.hidden }
  $('[data-send]').onclick = async () => {
    const m = $('[data-method]').value, out = $('[data-response]'), { key } = JSON.parse($('[data-target]').textContent); out.textContent = '...'
    try { const r = await fetch('/functions/v1/' + fn.dataset.name, { method: m, headers: { 'content-type': 'application/json', authorization: 'Bearer ' + key, apikey: key }, body: m === 'GET' ? undefined : $('#fn-body').value }); out.textContent = `${r.status} ${r.statusText}\n\n${await r.text()}` } catch (x) { out.textContent = x.message }
  }
}

// The inspector speaks the same Phoenix protocol as the client library.
function inspect() {
  const keys = JSON.parse($('[data-keys]').textContent), form = $('[data-join]'), state = $('[data-state]', form), list = $('[data-messages]')
  const opt = { presence: true, broadcast: true, postgres: false, schema: 'public', table: '*', filter: '' }
  let ws, ref = 0, beat, topic, count = 0
  document.addEventListener('change', e => { const t = e.target; if (t.dataset.listen) opt[t.dataset.listen] = t.checked; for (const k of ['schema', 'table', 'filter']) if (t.dataset[k] !== undefined && t.closest('[data-popper]')) opt[k] = t.value.trim() })
  document.addEventListener('click', () => { const p = $('[data-popper]'); if (p && !p.ready) { p.ready = true; $$('[data-listen]', p).forEach(c => { c.checked = opt[c.dataset.listen] }); for (const k of ['schema', 'table', 'filter']) { const i = $(`[data-${k}]`, p); if (i) i.value = opt[k] } } })
  const send = (event, payload, t = topic) => ws.send(JSON.stringify({ topic: t, event, payload, ref: String(++ref), join_ref: '1' }))
  function add(kind, data) {
    $('[data-intro]').hidden = true; const b = document.createElement('button'); b.type = 'button'; b.className = 'flex gap-4 w-full text-left px-4 py-2 border-b text-xs font-mono hover:bg-surface-200'
    const t = document.createElement('span'); t.textContent = new Date().toLocaleTimeString(); t.className = 'text-foreground-lighter shrink-0'; const k = document.createElement('span'); k.textContent = kind; k.className = 'text-brand-600 shrink-0'; const d = document.createElement('span'); d.textContent = JSON.stringify(data); d.className = 'truncate'
    b.append(t, k, d); b.onclick = () => { $('[data-nodetail]').hidden = true; const p = $('[data-detail]'); p.hidden = false; p.textContent = JSON.stringify(data, null, 2) }
    list.prepend(b); if (++count > 500) list.lastChild.remove()
  }
  const button = on => { $('span', $('[data-start]')).textContent = on ? 'Stop listening' : 'Start listening'; $('[data-broadcast]').disabled = !on }
  function stop() { clearInterval(beat); const w = ws; ws = null; w?.close(); button(false); state.textContent = '' }
  form.onsubmit = e => {
    e.preventDefault(); if (ws) return stop()
    const key = keys[form.role.value]; topic = 'realtime:' + form.channel.value.trim(); state.textContent = 'Connecting...'
    const w = ws = new WebSocket(`${location.origin.replace(/^http/, 'ws')}/realtime/v1/websocket?apikey=${encodeURIComponent(key)}&vsn=1.0.0`)
    w.onopen = () => { button(true); send('phx_join', { config: { broadcast: { ack: false, self: true }, presence: { key: '', enabled: opt.presence }, private: form.private.checked, postgres_changes: opt.postgres ? [{ event: '*', schema: opt.schema || 'public', table: opt.table || '*', ...(opt.filter && { filter: opt.filter }) }] : [] }, access_token: key }); beat = setInterval(() => send('heartbeat', {}, 'phoenix'), 25000) }
    w.onmessage = m => {
      const { event, payload, topic: t } = JSON.parse(m.data); if (t !== topic) return
      if (event === 'phx_reply') { if (payload.status === 'ok') state.textContent = 'Listening to ' + form.channel.value; else { toast(payload.response?.reason || 'The channel could not be joined.', true); stop() } return }
      if (event === 'system') { if (payload.status === 'error') toast(payload.message, true); return add('SYSTEM', payload) }
      if (event === 'broadcast' && opt.broadcast) add('BROADCAST', payload); else if (event.startsWith('presence') && opt.presence) add('PRESENCE', payload); else if (event === 'postgres_changes') add('POSTGRES', payload.data ?? payload); else if (event === 'phx_error' || event === 'phx_close') stop()
    }
    w.onerror = () => { if (ws === w) toast('The connection to Realtime failed.', true) }
    w.onclose = () => { if (ws === w) stop() }
  }
  $('[data-broadcast]').onclick = () => ask('Broadcast a message to all clients', 'JSON payload', '{ "message": "Hello World" }', 'Confirm', async v => { let p; try { p = JSON.parse(v) } catch { throw new Error('The message is not valid JSON.') } send('broadcast', { type: 'broadcast', event: 'test', payload: p }) })
}
