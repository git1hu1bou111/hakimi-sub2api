import assert from 'node:assert/strict'
import fs from 'node:fs/promises'
import path from 'node:path'
import vm from 'node:vm'

// Exercise the real emitted runtime, without Vue mocks or string-code generation.
// An explicit .js file can also be supplied to diagnose a downloaded production chunk.
const target = path.resolve(process.argv[2] || '../backend/internal/web/dist')
let entry = target
if (!(await fs.stat(target)).isFile()) {
  const html = await fs.readFile(path.join(target, 'index.html'), 'utf8')
  const matches = [...html.matchAll(/(?:src|href)=["']\/?(assets\/vendor-i18n-[\w-]+\.js)["']/g)]
  const assets = [...new Set(matches.map(match => match[1]))]
  assert.equal(assets.length, 1, 'index.html must reference exactly one i18n runtime')
  entry = path.join(target, assets[0])
}
const assetDir = path.dirname(entry)
const context = vm.createContext({ console }, { codeGeneration: { strings: false, wasm: false } })
const modules = new Map()
async function load(filename) {
  filename = path.resolve(filename)
  assert.equal(path.dirname(filename), assetDir, 'runtime imports must remain in the emitted asset directory')
  if (!modules.has(filename)) {
    modules.set(filename, new vm.SourceTextModule(await fs.readFile(filename, 'utf8'), {
      identifier: filename,
      context,
    }))
  }
  return modules.get(filename)
}
const runtime = await load(entry)
await runtime.link((specifier, parent) => {
  assert.ok(specifier.startsWith('./'), `unexpected external runtime import: ${specifier}`)
  return load(path.resolve(path.dirname(parent.identifier), specifier))
})
await runtime.evaluate({ timeout: 10_000 })

// Construct options in the same realm: vue-i18n checks plain-object prototypes.
context.runtimeExports = runtime.namespace
vm.runInContext(`
  const messages = {
    zh: {
      history: '近 {n} 次记录', countdown: '{n}s 后刷新', point: '最近统计点 {time}',
      window: '近 {count} 分钟 · 每格 1 分钟',
      tooltip: '{time} · 可用率 {availability} · 缓存率 {cache} · 首字 P50 {ttft}',
    },
    en: {
      history: 'Last {n} records', countdown: 'Refresh in {n}s', point: 'Last point {time}',
      window: 'Last {count} minutes · 1 minute per slot',
      tooltip: '{time} · Availability {availability} · Cache {cache} · First token P50 {ttft}',
    },
  };
  const factories = [];
  for (const candidate of Object.values(runtimeExports)) {
    if (typeof candidate !== 'function') continue;
    try {
      const value = candidate({ legacy: false, locale: 'zh', fallbackLocale: false, messages });
      if (value?.global && typeof value.global.t === 'function' && typeof value.install === 'function') {
        factories.push(value);
      }
    } catch {}
  }
  if (factories.length !== 1) throw new Error('Cannot uniquely identify the emitted createI18n export');
  const translator = factories[0].global;
  const values = { n: 18, count: 60, time: '12/02 12:50', availability: '100.0%', cache: '87.5%', ttft: '2.06s' };
  globalThis.translationResults = {};
  for (const locale of ['zh', 'en']) {
    translator.locale.value = locale;
    translationResults[locale] = Object.fromEntries(
      Object.keys(messages[locale]).map(key => [key, translator.t(key, values)]),
    );
  }
`, context, { timeout: 10_000 })
const actual = JSON.parse(JSON.stringify(context.translationResults))
assert.deepEqual(actual, {
  zh: {
    history: '近 18 次记录', countdown: '18s 后刷新', point: '最近统计点 12/02 12:50',
    window: '近 60 分钟 · 每格 1 分钟',
    tooltip: '12/02 12:50 · 可用率 100.0% · 缓存率 87.5% · 首字 P50 2.06s',
  },
  en: {
    history: 'Last 18 records', countdown: 'Refresh in 18s', point: 'Last point 12/02 12:50',
    window: 'Last 60 minutes · 1 minute per slot',
    tooltip: '12/02 12:50 · Availability 100.0% · Cache 87.5% · First token P50 2.06s',
  },
}, 'production i18n bundle must interpolate named values without unsafe-eval')
console.log(`i18n production bundle verified: ${path.basename(entry)} (10 Chinese/English cases, eval disabled)`)
