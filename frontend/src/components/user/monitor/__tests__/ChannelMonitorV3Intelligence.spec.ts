import { mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { IntelligencePoint, IntelligenceUptime } from '@/api/channelMonitorV2'
import messages from '@/i18n/locales/zh/channelMonitorV3'
import ChannelMonitorV3Intelligence from '../ChannelMonitorV3Intelligence.vue'
import { minuteMs } from '../passiveTimeline'

vi.mock('vue-i18n', async importOriginal => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({
    locale: { value: 'zh-CN' },
    t: (key: string, params?: Record<string, unknown>) => {
      const labels = messages.channelMonitorV3.intelligence
      return labels[key.split('.').at(-1) as keyof typeof labels]
        .replace(/\{(\w+)\}/g, (_, name: string) => String(params?.[name]))
    },
  }),
}))

const start = Date.parse('2026-12-10T00:01:00Z')
const window = { start, step: 5 * minuteMs, length: 18 }
const stamp = (minutes: number) => new Date(start + minutes * minuteMs).toISOString()
const dateTime = new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
const point = (minutes: number, status: IntelligencePoint['status']): IntelligencePoint =>
  ({ checked_at: stamp(minutes), status, latency_ms: 1200 })
const history = (points: IntelligencePoint[] = []): IntelligenceUptime => ({
  source: 'account', model: 'gpt-6.2-sol', reasoning_effort: 'medium', interval_seconds: 60,
  timeout_seconds: 90, status: 'unknown', points, bucket_seconds: 60,
})

describe('V3 group answer buckets', () => {
  beforeEach(() => vi.spyOn(Date, 'now').mockReturnValue(Date.parse(stamp(89))))
  afterEach(() => vi.restoreAllMocks())

  it('uses aligned legacy counts, and marks missing periods separately from inconclusive checks', () => {
    const uptime = { ...history([point(12, 'green'), point(30, 'yellow')]), answer_buckets: [
      { bucket_start: stamp(0), passed: 3, failed: 0 },
      { bucket_start: stamp(5), passed: 4, failed: 1 },
      { bucket_start: stamp(15), passed: 0, failed: 0 },
      { bucket_start: stamp(29), passed: 2, failed: 0 }, // off grid
    ] }
    const wrapper = mount(ChannelMonitorV3Intelligence, { props: { uptime, window } })
    const slots = wrapper.findAll('[role="img"]')
    expect(slots).toHaveLength(18)
    expect(slots[0].classes()).toContain('bg-emerald-500')
    expect(slots[1].classes()).toContain('bg-emerald-500')
    expect(slots[1].attributes('title')).toBe(`${dateTime.format(start + 5 * minuteMs)} – ${dateTime.format(start + 10 * minuteMs - 1)} · 匹配`)
    expect(slots[3].classes()).toContain('bg-amber-400')
    expect(slots[3].attributes('title')).toContain('检测无结果')
    for (const slot of [slots[2], ...slots.slice(4)]) {
      expect(slot.classes()).toContain('bg-gray-200')
      expect(slot.attributes('title')).toContain('无有效指纹')
      expect(slot.attributes('aria-label')).toBe(slot.attributes('title'))
    }
    expect(slots[2].attributes('title')).not.toBe(slots[3].attributes('title'))
    expect(wrapper.text()).toContain('gpt-6.2-sol')
    expect(wrapper.text()).toContain('来自账号检测')
    expect(wrapper.text()).toContain('每格 5 分钟')
  })

  it('colors the latest timeout yellow but does not invent an absent launch bucket', async () => {
    const timedOut = { ...point(88, 'red'), detail: 'timeout' }
    const uptime = { ...history([timedOut]), checked_at: timedOut.checked_at, status: timedOut.status, answer_buckets: [] }
    const wrapper = mount(ChannelMonitorV3Intelligence, { props: { uptime, window } })
    expect(wrapper.get('[role="status"]').text()).toBe('检测超时')
    expect(wrapper.get('[role="status"] i').classes()).toContain('bg-amber-400')
    const bars = wrapper.findAll('[role="img"]')
    expect(bars).toHaveLength(18)
    expect(bars.every(bar => bar.attributes('title')?.includes('无有效指纹'))).toBe(true)

    await wrapper.setProps({ uptime: { ...uptime, source: undefined, model: 'gpt-6-astra' } })
    expect(wrapper.text()).not.toContain('来自账号检测')
    await wrapper.setProps({ uptime: undefined })
    expect(wrapper.get('[role="status"]').text()).toBe('暂无检测')
  })

  it('does not plot minute completion timestamps as launch buckets when a history query fails', async () => {
    const uptime = history([point(-0.1, 'green'), point(65, 'yellow'), point(69.9, 'green'), point(70, 'green'),
      point(76, 'red'), point(80, 'unknown'), point(90, 'yellow')])
    const wrapper = mount(ChannelMonitorV3Intelligence, { props: { uptime, window } })
    const colored = () => wrapper.findAll('[role="img"]').filter(slot => !slot.classes().includes('bg-gray-200'))
    expect(colored()).toEqual([])
    expect(wrapper.text()).toContain('指纹历史暂不可用')
    expect(wrapper.findAll('[role="img"]')[13].attributes('title')).toContain('指纹历史暂不可用')
    await wrapper.setProps({ window: { ...window, start: start + 5 * minuteMs } })
    expect(colored()).toEqual([])
    await wrapper.setProps({ uptime: { ...uptime, answer_buckets: [] } })
    expect(wrapper.text()).not.toContain('指纹历史暂不可用')
    expect(colored()).toEqual([])
    await wrapper.setProps({ uptime: { ...uptime, bucket_seconds: 300 } })
    expect(colored()).toEqual([])
  })

  it('uses green for any match, yellow for failures and leaves missing buckets empty', async () => {
    const uptime: IntelligenceUptime = {
      ...history(), status: 'red', checked_at: stamp(88), expected: 2, passed: 1, failed: 1, detail: 'mixed',
      answer_buckets: [
        { bucket_start: stamp(0), expected: 2, passed: 1, failed: 1, detail: 'mixed' },
        { bucket_start: stamp(5), expected: 2, passed: 1, failed: 0, unavailable: 1, detail: 'partial' },
        { bucket_start: stamp(10), expected: 2, passed: 0, failed: 0, detail: 'timeout' },
        { bucket_start: stamp(15), expected: 3, passed: 3, failed: 0 },
        { bucket_start: stamp(20), expected: 0, passed: 0, failed: 0, detail: 'no_members' },
        { bucket_start: stamp(30), expected: 3, passed: 0, failed: 1, unavailable: 2, detail: 'partial' },
      ],
    }
    const wrapper = mount(ChannelMonitorV3Intelligence, { props: { uptime, window } })
    expect(wrapper.get('[role="status"]').text()).toBe('匹配')
    expect(wrapper.get('[role="status"] i').classes()).toContain('bg-emerald-500')
    expect(wrapper.text()).toContain('绿色通过 · 黄色未通过')
    const slots = wrapper.findAll('[role="img"]')
    for (const i of [0, 1, 3]) {
      expect(slots[i].classes()).toContain('bg-emerald-500')
      expect(slots[i].attributes('title')).toMatch(/ · 匹配$/)
    }
    for (const i of [2, 4, 6]) expect(slots[i].classes()).toContain('bg-amber-400')
    expect(slots[2].attributes('title')).toContain('检测超时')
    expect(slots[4].attributes('title')).toContain('无符合条件的账号')
    expect(slots[5].classes()).toContain('bg-gray-200')
    expect(slots[6].attributes('title')).toContain('不匹配')
    await slots[2].trigger('click')
    expect(wrapper.text()).toContain('检测超时')
    expect(wrapper.html()).not.toMatch(/可判定|未判定|部分判定|部分不匹配|匹配 [0-9]|bg-sky-400|bg-slate-400/)
    await wrapper.setProps({ uptime: { ...uptime, detail: 'partial', passed: 0, failed: 1, unavailable: 1 } })
    expect(wrapper.get('[role="status"] i').classes()).toContain('bg-amber-400')
  })

  it.each([
    ['not_model', '无法识别有效模型答案'],
    ['invalid_response_after_retry_2', '响应格式异常'],
    ['response_error_after_retry_2', '检测请求出错'],
    ['timeout_after_retry_2', '检测超时'],
    ['capacity_busy', '未取得检测槽位'],
    ['insufficient_samples', '有效答案不足'],
    ['unconfirmed_mismatch', '初判不匹配，复核无结论'],
    ['conflicting_predictions', '多轮结果不一致'],
    ['missing', '缺少检测记录'],
    ['__proto__', '检测无结果'],
  ])('explains %s without exposing raw diagnostic text', (code, expected) => {
    const detail = code + ':sensitive diagnostic'
    const uptime: IntelligenceUptime = {
      ...history(), status: 'red', checked_at: stamp(88), detail, expected: 1,
      answer_buckets: [{ bucket_start: stamp(85), passed: 0, failed: 0, expected: 1, detail }],
    }
    const wrapper = mount(ChannelMonitorV3Intelligence, { props: { uptime, window } })
    expect(wrapper.get('[role="status"]').text()).toBe(expected)
    expect(wrapper.get('[role="status"] i').classes()).toContain('bg-amber-400')
    expect(wrapper.findAll('[role="img"]')[17].classes()).toContain('bg-amber-400')
    expect(wrapper.findAll('[role="img"]')[17].attributes('title')).toContain(expected)
    expect(wrapper.html()).not.toContain('sensitive diagnostic')
  })

  it('shows the most recent actual check, including inconclusive attempts, and expires stale status', async () => {
    const uptime = history([point(85, 'green')])
    const wrapper = mount(ChannelMonitorV3Intelligence, { props: { uptime: { ...uptime, status: 'red', checked_at: stamp(88) }, window } })
    const status = () => wrapper.get('[role="status"]')
    expect(status().text()).toBe('检测无结果')
    expect(status().get('i').classes()).toContain('bg-amber-400')
    expect(wrapper.get('time').attributes('datetime')).toBe(stamp(88))
    await wrapper.setProps({ uptime })
    expect(status().text()).toBe('检测已过期')
    expect(status().find('i').exists()).toBe(false)
    expect(wrapper.get('time').attributes('datetime')).toBe(stamp(85))
    await wrapper.setProps({ uptime: history([point(88, 'yellow')]) })
    expect(status().text()).toBe('不匹配')
    expect(status().get('i').classes()).toContain('bg-amber-400')
    await wrapper.setProps({ uptime: undefined })
    expect(status().text()).toBe('暂无检测')
    expect(wrapper.find('time').exists()).toBe(false)
  })

  it('keeps every blank slot reachable from one tab stop, including after a range change', async () => {
    const wrapper = mount(ChannelMonitorV3Intelligence, { props: { window }, attachTo: document.body })
    try {
      const bars = wrapper.findAll('[role="img"]')
      expect(wrapper.findAll('[tabindex="0"]')).toHaveLength(1)
      const last = bars[17].element as HTMLElement
      last.focus()
      await bars[17].trigger('keydown', { key: 'ArrowLeft' })
      expect(document.activeElement).toBe(bars[16].element)
      await wrapper.setProps({ window: { start, step: 12 * 60 * minuteMs, length: 14 } })
      expect(wrapper.findAll('[tabindex="0"]')).toHaveLength(1)
      expect(wrapper.findAll('[role="img"]')[13].attributes('tabindex')).toBe('0')
      expect(wrapper.text()).toContain('每格 12 小时')
    } finally {
      wrapper.unmount()
    }
  })
})
