import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import FingerprintTestModal from '../IntelligenceTestModal.vue'
import { intelligenceApi, supportsFingerprint, type IntelligenceOptions, type IntelligenceRun } from '@/api/intelligence'
import type { ApiKey } from '@/types'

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
