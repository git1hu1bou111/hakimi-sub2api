import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import FingerprintTestModal from '../IntelligenceTestModal.vue'
import { intelligenceApi, supportsFingerprint, type IntelligenceOptions, type IntelligenceRun } from '@/api/intelligence'
import type { ApiKey } from '@/types'

const { saveAs, copyToClipboard } = vi.hoisted(() => ({ saveAs: vi.fn(), copyToClipboard: vi.fn() }))
vi.mock('file-saver', () => ({ saveAs }))
vi.mock('@/composables/useClipboard', () => ({ useClipboard: () => ({ copyToClipboard }) }))
vi.mock('@/api/client', () => ({ apiClient: {} }))
vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string, args?: { n: number }) => key + (args?.n ?? ''), locale: { value: 'zh-CN' } })
}))
vi.mock('@/api/intelligence', async (original) => ({
  ...await original<typeof import('@/api/intelligence')>(),
  intelligenceApi: { options: vi.fn(), history: vi.fn(), get: vi.fn(), start: vi.fn() }
}))

const key = { id: 12, group: { id: 159, platform: 'openai', name: 'Pro', status: 'active', rate_multiplier: 0.15 } } as ApiKey
const options: IntelligenceOptions = {
  kind: 'fingerprint', models: ['custom-model', 'gpt-6.2-sol', 'gpt-6.3'], timeout_seconds: 300, questions: [],
  unavailable_models: { 'custom-model': '缺少参考指纹' }
}
function job(): IntelligenceRun {
  return {
    id: 'run', model: 'gpt-6.3', kind: 'fingerprint', status: 'running',
    created_at: new Date().toISOString(), deadline_at: new Date(Date.now() + 300000).toISOString(), finished_at: null,
    result: { questions: [], input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_creation_tokens: 0 }
  }
}
async function openModal() {
  const view = mount(FingerprintTestModal, {
    props: { show: true, apiKey: key },
    global: { stubs: { BaseDialog: { props: ['title', 'show'], template: '<div v-if="show">{{ title }}<slot /></div>' } } }
  })
  await flushPromises()
  return view
}

beforeEach(() => {
  vi.useFakeTimers()
  vi.mocked(intelligenceApi.options).mockResolvedValue(options)
  vi.mocked(intelligenceApi.history).mockResolvedValue([])
})
afterEach(() => {
  vi.resetAllMocks()
  vi.useRealTimers()
})

describe('key fingerprint test', () => {
  it('allows active groups outside the old fixed ID list, across platforms', () => {
    for (const platform of ['openai', 'anthropic', 'gemini', 'antigravity']) {
      expect(supportsFingerprint({ group: { id: 159, platform, status: 'active' } } as ApiKey)).toBe(true)
    }
    expect(supportsFingerprint({ group: { status: 'inactive' } } as ApiKey)).toBe(false)
    expect(supportsFingerprint({} as ApiKey)).toBe(false)
  })

  it('lists all models from the key group, explains unsupported ones, and tests the selection only once', async () => {
    vi.mocked(intelligenceApi.start).mockResolvedValue(job())
    const result = job()
    result.status = 'completed'
    result.result = { ...result.result, rounds: 3, verdict: 'pass' }
    vi.mocked(intelligenceApi.get).mockResolvedValue(result)
    const view = await openModal()
    expect(view.text()).toContain('keys.fingerprint.title')
    expect(view.findAll('option').map(item => item.element.value)).toEqual(options.models)
    const select = view.get('select')
    expect(select.element.value).toBe('gpt-6.2-sol')
    await select.setValue('custom-model')
    expect(view.text()).toContain('缺少参考指纹')
    expect(view.get('button.btn').attributes('disabled')).toBeDefined()
    expect(intelligenceApi.start).not.toHaveBeenCalled()
    await select.setValue('gpt-6.3')
    await view.get('button.btn').trigger('click')
    await flushPromises()
    expect(intelligenceApi.start).toHaveBeenCalledWith(12, 'gpt-6.3')
    expect(select.attributes('disabled')).toBeDefined()
    await vi.advanceTimersByTimeAsync(2500)
    expect(view.get('section').text()).toContain('keys.fingerprint.pass')
    expect(view.get('section').classes()).toContain('bg-emerald-50')
    expect(view.get('section').text()).toContain('keys.fingerprint.rounds3')
    expect(intelligenceApi.start).toHaveBeenCalledTimes(1)
    await select.setValue('gpt-6.2-sol')
    expect(view.find('section').exists()).toBe(false)
    view.unmount()
  })

  it.each([
    ['completed', 'fail', 'fail'], ['completed', 'unknown', 'unknown'], ['failed', 'pass', 'unknown']
  ] as const)('treats %s / %s as yellow', async (status, verdict, label) => {
    const result = job()
    result.status = status
    result.result = { ...result.result, verdict, reason: '测试说明' }
    vi.mocked(intelligenceApi.start).mockResolvedValue(result)
    const view = await openModal()
    await view.get('button.btn').trigger('click')
    await flushPromises()
    expect(view.get('section').classes()).toContain('bg-amber-50')
    expect(view.get('section').text()).toContain('keys.fingerprint.' + label)
    expect(view.get('section').text()).toContain('测试说明')
    expect(intelligenceApi.get).not.toHaveBeenCalled()
    view.unmount()
  })

  it('shows every round, including earlier mismatches, and exports only the selected numeric samples', async () => {
    const report = job()
    report.status = 'completed'
    const sample = { text: '1 2 355', expected_count: 310 }
    const withPrivateFields = { ...sample, key: 'do-not-export', user: 'do-not-export' }
    const outputs = [withPrivateFields, sample, sample]
    report.result = {
      ...report.result, verdict: 'pass', rounds: 3,
      evidence: {
        sdk_version: 'v0.2.2', bank_built_at: report.created_at, bank_sha256: 'e'.repeat(64),
        reference_model: 'gpt-6.3-astra',
        rounds: [
          { round: 1, verdict: 'fail', reason: 'mismatch', prediction: 'gpt-6-luna', confidence: 0.856, outputs },
          { round: 2, verdict: 'unknown', reason: 'insufficient_samples', outputs: [sample] },
          { round: 3, verdict: 'pass', reason: 'match', prediction: 'gpt-6.3-astra', confidence: 0.99999, outputs }
        ]
      }
    }
    vi.mocked(intelligenceApi.history).mockResolvedValue([{ ...report, result: { ...report.result, evidence: undefined } }])
    vi.mocked(intelligenceApi.get).mockResolvedValue(report)
    const view = await openModal()
    expect(view.get('a').attributes('href')).toBe('https://lm.ikale.io/docs/cli/detect/')
    await view.get('details button').trigger('click')
    await flushPromises()
    expect(intelligenceApi.get).toHaveBeenCalledWith(12, 'run')
    expect(view.get('section').text()).toContain('keys.fingerprint.pass')
    const rows = view.findAll('ol li')
    expect(rows).toHaveLength(3)
    expect(rows[0].text()).toContain('gpt-6-luna')
    expect(rows[0].text()).toContain('85.6%')
    expect(rows[0].text()).toContain('keys.fingerprint.fail')
    expect(rows[1].text()).toContain('keys.fingerprint.incomplete')
    expect(rows[1].text()).toContain('keys.fingerprint.samples1')
    expect(rows[1].text()).not.toContain('keys.fingerprint.confidence')
    expect(rows[2].text()).toContain('gpt-6.3-astra')
    expect(rows[2].text()).toContain('>99.9%')
    expect(view.text()).toContain('v0.2.2')
    expect(view.text()).toContain('e'.repeat(64))
    expect(view.text()).not.toContain('do-not-export')
    expect(view.text()).toContain('keys.fingerprint.caveat')
    await rows[2].get('[aria-label="keys.fingerprint.downloadRound3"]').trigger('click')
    expect(saveAs).toHaveBeenCalledWith(expect.any(Blob), 'fingerprint-round-3.json')
    vi.useRealTimers()
    const data = await new Promise<string>((resolve, reject) => {
      const reader = new FileReader()
      reader.onload = () => resolve(String(reader.result))
      reader.onerror = reject
      reader.readAsText(saveAs.mock.calls[0][0])
    })
    expect(JSON.parse(data)).toEqual([sample, sample, sample])
    await rows[2].get('[aria-label="keys.fingerprint.copyRound3"]').trigger('click')
    expect(copyToClipboard).toHaveBeenCalledWith('npx lmfpd@latest --input fingerprint-round-3.json --json')
    expect(intelligenceApi.start).not.toHaveBeenCalled()
    view.unmount()
  })

  it('does not offer downloads or commands for missing or non-numeric evidence', async () => {
    const report = job()
    report.status = 'completed'
    report.result.evidence = {
      sdk_version: 'v0.2.2', bank_built_at: report.created_at, bank_sha256: 'e'.repeat(64),
      reference_model: 'reference',
      rounds: [
        { round: 1, verdict: 'unknown', reason: 'insufficient_samples', outputs: [] },
        { round: 2, verdict: 'unknown', reason: 'insufficient_samples', outputs: [{ text: 'private data', expected_count: 300 }] },
        { round: 3, verdict: 'unknown', reason: 'insufficient_samples', outputs: [{ text: '356', expected_count: 300 }] },
      ]
    }
    vi.mocked(intelligenceApi.start).mockResolvedValue(report)
    const view = await openModal()
    await view.get('button.btn').trigger('click')
    await flushPromises()
    expect(view.findAll('ol li')).toHaveLength(3)
    expect(view.find('ol button, code').exists()).toBe(false)
    expect(view.text()).not.toContain('private data')
    expect(saveAs).not.toHaveBeenCalled()
    view.unmount()
  })

  it('resumes a pending test without resubmitting, retries network errors and stops polling on close', async () => {
    vi.mocked(intelligenceApi.history).mockResolvedValue([job()])
    vi.mocked(intelligenceApi.get).mockResolvedValueOnce(job()).mockRejectedValueOnce({ status: 503, message: 'retry' }).mockResolvedValue(job())
    const view = await openModal()
    expect(view.get('select').element.value).toBe('gpt-6.3')
    await vi.advanceTimersByTimeAsync(2500)
    expect(view.get('[role=alert]').text()).toContain('retry')
    await vi.advanceTimersByTimeAsync(2500)
    expect(view.find('[role=alert]').exists()).toBe(false)
    await view.setProps({ show: false })
    await vi.advanceTimersByTimeAsync(5000)
    expect(intelligenceApi.get).toHaveBeenCalledTimes(3)
    expect(intelligenceApi.start).not.toHaveBeenCalled()
    view.unmount()
  })

  it('never runs old tests or executes generated HTML in a historical report', async () => {
    const legacy = job()
    legacy.kind = 'animation'
    legacy.status = 'completed'
    legacy.result.questions = [{ title: '旧任务', id: 'old', prompt: 'test', status: 'completed' }]
    legacy.result.html = '<script>alert(1)</script>'
    vi.mocked(intelligenceApi.options).mockResolvedValue({ ...options, kind: 'animation' })
    vi.mocked(intelligenceApi.history).mockResolvedValue([legacy])
    vi.mocked(intelligenceApi.get).mockResolvedValue(legacy)
    const view = await openModal()
    expect(view.find('button.btn').exists()).toBe(false)
    expect(view.text()).toContain('keys.fingerprint.upgrading')
    await view.get('details button').trigger('click')
    await flushPromises()
    expect(view.get('section').text()).toContain('keys.fingerprint.legacy')
    expect(view.get('pre').text()).toBe(legacy.result.html)
    expect(view.find('script,iframe').exists()).toBe(false)
    expect(intelligenceApi.start).not.toHaveBeenCalled()
    view.unmount()
  })

  it('ignores options returned for a previous key and guards an empty model list', async () => {
    let release!: (value: IntelligenceOptions) => void
    vi.mocked(intelligenceApi.options).mockReturnValueOnce(new Promise(resolve => { release = resolve }))
      .mockResolvedValueOnce({ ...options, models: [] })
    const view = await openModal()
    await view.setProps({ apiKey: { ...key, id: 55 } })
    await flushPromises()
    release(options)
    await flushPromises()
    expect(view.text()).toContain('keys.fingerprint.empty')
    expect(view.find('button.btn').exists()).toBe(false)
    view.unmount()
  })
})
