// Runs the same scenarios with the real supabase-js against the official
// server and GoatBase and compares what the client sees.
//
//   npm install @supabase/supabase-js     (in some directory)
//   SBJS=<that directory> node compat/realtime/supabasejs.mjs
import { createRequire } from 'node:module'
import { createHmac } from 'node:crypto'
import { execFileSync } from 'node:child_process'
import { readFileSync } from 'node:fs'

const require = createRequire((process.env.SBJS ?? process.cwd()) + '/x.js')
const { createClient } = require('@supabase/supabase-js')
const env = Object.fromEntries(
  readFileSync(new URL('../../.env', import.meta.url), 'utf8').split('\n').filter((l) => /^\w+=/.test(l))
    .map((l) => [l.slice(0, l.indexOf('=')), l.slice(l.indexOf('=') + 1).replace(/^["']|["']$/g, '')])
)
const targets = [
  { name: 'official', url: process.env.OFFICIAL_URL ?? 'http://localhost:8100', db: 'supabase-db' },
  { name: 'goatbase', url: process.env.GOATBASE_URL ?? 'http://localhost:8013', db: 'goatbase-db' },
]
const alice = '11111111-1111-4111-8111-111111111111'
const bob = '22222222-2222-4222-8222-222222222222'
const b64 = (s) => Buffer.from(s).toString('base64url')
function token(sub) {
  const s = b64('{"alg":"HS256","typ":"JWT"}') + '.' + b64(JSON.stringify({ role: 'authenticated', sub, exp: Math.floor(Date.now() / 1000) + 3600 }))
  return s + '.' + createHmac('sha256', env.JWT_SECRET).update(s).digest('base64url')
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
const sql = (t, q) => execFileSync('docker', ['exec', '-i', t.db, 'psql', '-U', 'postgres', '-qAt', '-v', 'ON_ERROR_STOP=1'], { input: q }).toString().trim()

const setup = `set client_min_messages = error;
drop table if exists rl_js; create table rl_js (id int primary key, owner uuid, note text);
alter table rl_js enable row level security;
create policy rl_js_own on rl_js for select to authenticated using (owner = auth.uid());
grant all on rl_js to anon, authenticated, service_role;
alter publication supabase_realtime add table rl_js;
drop policy if exists rl_js_read on realtime.messages; drop policy if exists rl_js_write on realtime.messages;
create policy rl_js_read on realtime.messages for select to authenticated using (realtime.topic() = 'rl_js_' || auth.uid());
create policy rl_js_write on realtime.messages for insert to authenticated with check (realtime.topic() = 'rl_js_' || auth.uid());`
const teardown = `set client_min_messages = error; drop table if exists rl_js;
drop policy if exists rl_js_read on realtime.messages; drop policy if exists rl_js_write on realtime.messages;
delete from realtime.messages where topic like 'rl\\_%';`

const clients = []
async function client(t, user) {
  const c = createClient(t.url, env.ANON_KEY, { auth: { persistSession: false } })
  if (user) await c.realtime.setAuth(token(user))
  clients.push(c)
  return c
}
const subscribe = (ch, log, name) => new Promise((done) => ch.subscribe((status, err) => {
  log(`${name} ${status} ${err ? err.message : ''}`)
  done(status)
}))
const sorted = (x) => (x && typeof x === 'object' && !Array.isArray(x) ? Object.fromEntries(Object.entries(x).sort()) : x)
const clean = (v) => JSON.parse(JSON.stringify(v, (k, x) =>
  k === 'presence_ref' || k === 'phx_ref' ? '<ref>' : k === 'commit_timestamp' ? '<time>' : k === 'id' && typeof x === 'string' ? '<id>' : sorted(x)))

const scenarios = {
  async broadcast(t, log) {
    const [a, b] = [await client(t), await client(t)]
    const A = a.channel('rl_js_b', { config: { broadcast: { ack: true, self: true } } })
    const B = b.channel('rl_js_b')
    A.on('broadcast', { event: '*' }, (m) => log('a', clean(m)))
    B.on('broadcast', { event: 'x' }, (m) => log('b', clean(m)))
    await subscribe(A, log, 'a'); await subscribe(B, log, 'b')
    log('send', await A.send({ type: 'broadcast', event: 'x', payload: { n: 1, s: 'ğ' } }))
    await sleep(200)
    log('send', await B.send({ type: 'broadcast', event: 'y', payload: { n: 2 } }))
    await sleep(200)
    log('binary', await A.send({ type: 'broadcast', event: 'x', payload: new Uint8Array([1, 2, 255]).buffer }))
    await sleep(200)
    const C = (await client(t)).channel('rl_js_b')
    log('httpSend', await C.httpSend('x', { n: 3 }))
    await sleep(200)
    log('unsubscribe', await A.unsubscribe())
  },
  async presence(t, log) {
    const [a, b] = [await client(t), await client(t)]
    const cfg = (key) => ({ config: { presence: { key } } })
    const A = a.channel('rl_js_p', cfg('a')), B = b.channel('rl_js_p', cfg('b'))
    for (const [n, ch] of [['a', A], ['b', B]]) {
      ch.on('presence', { event: 'join' }, (m) => log(n, 'join', clean(m)))
      ch.on('presence', { event: 'leave' }, (m) => log(n, 'leave', clean(m)))
      ch.on('presence', { event: 'sync' }, () => log(n, 'sync', clean(ch.presenceState())))
      await subscribe(ch, log, n)
      await sleep(200)
    }
    log(await A.track({ v: 1 })); await sleep(200)
    log(await B.track({ v: 2 })); await sleep(200)
    log(await A.track({ v: 3 })); await sleep(200)
    log(await A.untrack()); await sleep(200)
    await b.removeAllChannels(); await sleep(300)
    log(clean(A.presenceState()))
  },
  async postgres_changes(t, log) {
    const users = { alice, bob }
    for (const [n, id] of Object.entries(users)) {
      const ch = (await client(t, id)).channel('rl_js_c')
      const ready = new Promise((r) => ch.on('system', {}, (m) => { log(n, clean(m)); r() }))
      ch.on('postgres_changes', { event: '*', schema: 'public', table: 'rl_js' }, (m) => log(n, clean(m)))
      ch.on('postgres_changes', { event: 'INSERT', schema: 'public', table: 'rl_js', filter: 'id=eq.2' }, (m) => log(n, 'filtered', clean(m)))
      await subscribe(ch, log, n)
      await ready
    }
    // The official server misses changes for a while after its first subscription.
    let warm = false
    const w = (await client(t)).channel('rl_js_warm')
    w.on('postgres_changes', { event: 'DELETE', schema: 'public', table: 'rl_js' }, () => (warm = true)).subscribe()
    for (let i = 0; i < 60 && !warm; i++) {
      await sleep(1000)
      sql(t, 'insert into rl_js values (99); delete from rl_js;')
    }
    await w.unsubscribe()
    await sleep(1500)
    log.reset() // forget what the warm-up showed
    // A row must still exist when it is polled, or RLS hides it.
    for (const q of [`insert into rl_js values (1,'${alice}','a'),(2,'${bob}','b')`, `update rl_js set note = 'c' where id = 1`, 'delete from rl_js']) {
      await sleep(1000)
      sql(t, q)
    }
    await sleep(1500)
  },
  async private_channels(t, log) {
    const own = 'rl_js_' + alice
    const a = await client(t, alice), b = await client(t, bob)
    const cfg = { config: { private: true, broadcast: { ack: true } } }
    const A = a.channel(own, cfg), A2 = (await client(t, alice)).channel(own, cfg), B = b.channel(own, cfg)
    A2.on('broadcast', { event: '*' }, (m) => log('a2', clean(m)))
    await subscribe(A, log, 'a'); await subscribe(A2, log, 'a2')
    log(await A.send({ type: 'broadcast', event: 'x', payload: { n: 1 } }))
    sql(t, `select realtime.send('{"from":"db"}', 'db', '${own}')`)
    await sleep(500)
    await subscribe(B, log, 'b')
  },
}

let failed = 0
for (const t of targets) sql(t, setup)
try {
  for (const [name, run] of Object.entries(scenarios)) {
    const logs = await Promise.all(targets.map(async (t) => {
      // Users' lines are compared separately: two sockets have no common order.
      const log = []
      const add = (...a) => log.push(a.map((x) => (typeof x === 'string' ? x : JSON.stringify(x))).join(' '))
      add.reset = () => (log.length = 0)
      await run(t, add)
      return log.sort()
    }))
    const same = JSON.stringify(logs[0]) === JSON.stringify(logs[1])
    console.log(same ? 'PASS' : 'FAIL', name, `(${logs[0].length} observations)`)
    if (!same) {
      failed++
      logs[0].forEach((l, i) => l !== logs[1][i] && console.log(`  official: ${l}\n  goatbase: ${logs[1][i]}`))
      logs[1].slice(logs[0].length).forEach((l) => console.log(`  goatbase only: ${l}`))
    }
    if (process.env.SHOW) console.log(logs[0].join('\n'))
  }
} finally {
  await Promise.all(clients.map((c) => c.removeAllChannels()))
  for (const t of targets) sql(t, teardown)
}
process.exit(failed ? 1 : 0)
