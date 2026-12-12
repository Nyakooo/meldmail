const test = require('node:test')
const assert = require('node:assert/strict')
const { readFileSync } = require('node:fs')
const { join } = require('node:path')
const { parse, compileScript } = require('vue/compiler-sfc')
const ts = require('typescript')

// Run the real setup function without mounting browser-only children or opening SSE.
const filename = join(__dirname, '../src/Inbox.vue')
const { descriptor } = parse(readFileSync(filename, 'utf8'), { filename })
const { content } = compileScript(descriptor, { id: 'inbox' })
const setup = new Function('require', 'exports', ts.transpile(content, {
 target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS,
}) + '\nreturn exports.default.setup')
function inbox(request) {
 const imports = {
  vue: { ...require('vue'), onMounted() {}, onBeforeUnmount() {} },
  './i18n': { t: value => value },
  './systemNotifications': { useSystemNotifications: () => ({}) },
  './http': { request, errorMessage: String },
 }
 return setup(name => imports[name] ?? {}, {})({}, { expose() {} })
}

const email = { id: 42, account_id: 1 }
test('failed filter clears previous rows and cursors, failed refresh keeps them', async () => {
 const ui = inbox(async () => { throw Error('offline') })
 ui.emails.value = [email]
 ui.cursor.value = 'old'
 ui.total.value = 1
 await ui.loadEmails()
 assert.equal(ui.emails.value.length, 1)
 ui.accountId.value = 2
 ui.filter()
 await new Promise(setImmediate)
 assert.match(ui.error.value, /offline/)
 assert.deepEqual(ui.emails.value, [])
 assert.equal(ui.cursor.value, '')
 assert.equal(ui.total.value, 0)
})

test('a late response cannot restore the previous inbox after a filter switch', async () => {
 let finish
 const pending = new Promise(resolve => { finish = resolve })
 const ui = inbox(async url => {
  if (url.includes('account_id=2')) return { emails: [], next_cursor: '' }
  return pending
 })
 const oldPage = ui.loadEmails()
 ui.accountId.value = 2
 ui.filter()
 await new Promise(setImmediate)
 finish({ emails: [email], next_cursor: 'old' })
 await oldPage
 assert.deepEqual(ui.emails.value, [])
 assert.equal(ui.cursor.value, '')
})

test('deletion closes the reader and clears selection even if refresh fails', async () => {
 const ui = inbox(async () => { throw Error('offline') })
 ui.accounts.value = [{ id: 1 }]
 ui.accountId.value = 1
 ui.selected.value = email
 ui.emails.value = [email]
 ui.selectedIds.value = [42]
 await ui.accountsChanged(1)
 assert.equal(ui.selected.value, null)
 assert.deepEqual(ui.selectedIds.value, [])
 assert.deepEqual(ui.emails.value, [])
 assert.equal(ui.accountId.value, 0)
})

test('failed workers continue to later accounts and wait for the last request', async () => {
 const ids = []
 const accounts = Array.from({ length: 6 }, (_, i) => ({ id: i + 1 }))
 let finish
 const last = new Promise(resolve => { finish = resolve })
 const ui = inbox(async path => {
  if (path === '/api/accounts') return accounts
  if (path === '/api/stats') return {}
  const id = Number(path.split('/')[3])
  ids.push(id)
  if (id <= 3) throw Error('offline')
  if (id === 6) await last
  return { synced: 0 }
 })
 ui.accounts.value = accounts
 const work = ui.sync()
 await new Promise(setImmediate)
 assert.deepEqual(ids, [1, 2, 3, 4, 5, 6])
 assert.equal(ui.syncing.value, true)
 finish()
 await work
 assert.equal(ui.syncing.value, false)
 assert.deepEqual(ui.syncingAccountIds.value, [])
 assert.equal(ui.notice.value, '3 个邮箱同步失败，共 6 个邮箱，新增 0 封邮件')
})

test('batch move reports queued and skipped rows and retains skipped selection', async () => {
 const ui = inbox(async path => path === '/api/emails/batch' ? {emails: [email]} : {})
 ui.emails.value = [email, {id: 43, account_id: 1}]
 ui.selectedIds.value = [42, 43]
 await ui.batchFlags({archive: true})
 assert.equal(ui.notice.value, '已排队 1 封，跳过 1 封。')
 assert.deepEqual(ui.selectedIds.value, [43])
})

test('partial purge reports only confirmed deletions and refreshes the trash', async t => {
 global.window = {confirm: () => true}
 t.after(() => { delete global.window })
 const ui = inbox(async path => {
  if (path === '/api/emails/purge') return {removed: [42], skipped: 1}
  if (path === '/api/stats') return {}
  return {emails:[{id:44}],next_cursor:''}
 })
 ui.folder.value = 'trash'
 ui.emails.value = [email,{id:43},{id:44}]
 ui.selectedIds.value = [42,43,44]
 await ui.batchPurge()
 await new Promise(setImmediate)
 assert.equal(ui.notice.value, '已永久删除 1 封，跳过 1 封，未确认 1 封。')
 assert.deepEqual(ui.emails.value.map(e=>e.id),[44])
})
