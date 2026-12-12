const test = require('node:test')
const assert = require('node:assert/strict')
const { readFileSync } = require('node:fs')
const { join } = require('node:path')
const { parse, compileScript } = require('vue/compiler-sfc')
const ts = require('typescript')

const filename = join(__dirname, '../src/Composer.vue')
const { descriptor } = parse(readFileSync(filename, 'utf8'), { filename })
const { content } = compileScript(descriptor, { id: 'composer' })
const setup = new Function('require', 'exports', 'window', ts.transpile(content, {
 target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS,
}) + '\nreturn exports.default.setup')

function compose(action = 'send', subject = '') {
 const sent = []
 const imports = {
  vue: { ...require('vue'), onMounted() {}, onBeforeUnmount() {} },
  './i18n': { t: value => value },
  './http': { request: async (_, init) => sent.push(JSON.parse(init.body)), errorMessage: String },
 }
 const original = action === 'send' ? undefined : { id: 3, account_id: 1, from_addr: 'one@example.org', subject }
 const ui = setup(name => imports[name], {}, { confirm: () => false })(
  { accounts: [{ id: 1 }], action, original }, { expose() {}, emit() {} })
 return { ui, sent }
}

test('reply and forward preserve the longest whole UTF-8 subject with prefix', async () => {
 for (const [action, prefix] of [['reply', 'Re: '], ['forward', 'Fwd: ']]) {
  const { ui, sent } = compose(action, '信'.repeat(2730))
  ui.to.value = 'two@example.org'
  await ui.send()
  assert.equal(sent[0].subject, prefix + '信'.repeat(Math.floor((8192 - prefix.length) / 3)))
 }
})

test('oversized edits stay in the draft until corrected', async () => {
 const { ui, sent } = compose()
 ui.to.value = 'two@example.org'
 const full = '😀'.repeat(2048)
 ui.subject.value = full + '!'
 await ui.send()
 assert.match(ui.error.value, /8192/)
 assert.equal(ui.subject.value, full + '!')
 ui.subject.value = full
 ui.text.value = '😀'.repeat(5 * 1024 * 1024 / 4) + '!'
 await ui.send()
 assert.match(ui.error.value, /5 MiB/)
 assert.equal(sent.length, 0)
 ui.text.value = ui.text.value.slice(0, -1)
 await ui.send()
 assert.equal(sent.length, 1)
})

test('cancelled discard protects every changed field but not untouched or reverted defaults', () => {
 for (const field of ['accountId', 'to', 'cc', 'subject', 'text']) {
  const { ui } = compose('reply', 'Original')
  let closed = 0
  ui.dialog.value = { close() { closed++ } }
  const original = ui[field].value
  ui[field].value = field === 'accountId' ? 2 : 'updated'
  ui.close()
  assert.equal(closed, 0, field)
  ui[field].value = original
  ui.close()
  assert.equal(closed, 1, field)
 }
})
