import { mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import IntelligenceUptime from '../IntelligenceUptime.vue'
import ChannelMonitorV3Card from '../ChannelMonitorV3Card.vue'
import ChannelMonitorV3Intelligence from '../ChannelMonitorV3Intelligence.vue'
import { passiveTimelineWindow } from '../passiveTimeline'
import type { IntelligencePoint, IntelligenceUptime as Uptime, MonitorMatrixRow } from '@/api/channelMonitorV2'

vi.mock('vue-i18n', async importOriginal => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key, locale: { value: 'zh-CN' } }),
}))

const start = Date.parse('2026-09-25T00:00:00Z')
function sample(offset: number, status: IntelligencePoint['status'], detail?: string): IntelligencePoint {
  return { checked_at: new Date(start + offset * 60_000 + 10_000).toISOString(), status, detail, latency_ms: 1200 }
}
function history(points: IntelligencePoint[] = []): Uptime {
  return { model: 'gpt-6-astra', reasoning_effort: 'medium', interval_seconds: 60, timeout_seconds: 90,
    status: 'green', window_start: new Date(start).toISOString(), bucket_seconds: 60, window_points: 60, points }
}

describe('Intelligence uptime', () => {
  beforeEach(() => { vi.spyOn(Date, 'now').mockReturnValue(start + 59 * 60_000 + 30_000) })
  afterEach(() => vi.restoreAllMocks())

  it.each([false, true])('uses group failure wording only for group cards (compact=%s)', compact => {
    const wrapper = mount(IntelligenceUptime, { props: { compact, uptime: history([sample(59, 'yellow')]) } })
    expect(wrapper.get('[role="status"]').text()).toContain(compact ? 'intelligence.yellow' : 'intelligence.groupYellow')
    expect(wrapper.text().includes('intelligence.legend')).toBe(!compact)
  })

  it('shows 60 chronological minutes with distinct timings for gaps and checks', () => {
    const uptime = history([sample(59, 'green'), sample(2, 'yellow'), sample(11, 'red', 'timeout'),
      sample(13, 'red', 'unavailable'), sample(14, 'red'), sample(-1, 'green'), sample(60, 'yellow')])
    const wrapper = mount(IntelligenceUptime, { props: { uptime } })
    const bars = wrapper.findAll('[role="img"]')
    expect(bars).toHaveLength(60)
    expect(wrapper.get('.grid').attributes('style')).toContain('repeat(60, minmax(0, 1fr))')
    expect(wrapper.get('.grid').classes()).toContain('gap-px')
    expect(bars[2].classes()).toContain('bg-amber-400')
    expect(bars[59].classes()).toContain('bg-emerald-500')
    expect(bars[11].attributes('title')).toContain('intelligence.timeout')
    expect(bars[13].attributes('title')).toContain('intelligence.unavailable')
    expect(bars[14].attributes('title')).toContain('intelligence.unavailable')
    expect(bars[1].attributes('title')).toContain('intelligence.noRecord')
    expect(bars[0].attributes('aria-label')).not.toBe(bars[1].attributes('aria-label'))
    expect(bars[11].attributes('aria-label')).toBe(bars[11].attributes('title'))
    expect(bars.filter(bar => bar.classes().includes('bg-gray-200'))).toHaveLength(55)
  })

  it('lets keyboard users explore the minute grid with one tab stop per group', async () => {
    const wrapper = mount(IntelligenceUptime, { props: { uptime: history() }, attachTo: document.body })
    try {
      const bars = wrapper.findAll('[role="img"]')
      expect(wrapper.findAll('[tabindex="0"]')).toHaveLength(1)
      const last = bars[59].element as HTMLElement
      last.focus()
      await bars[59].trigger('keydown', { key: 'ArrowLeft' })
      expect(document.activeElement).toBe(bars[58].element)
      await bars[58].trigger('keydown', { key: 'Home' })
      expect(document.activeElement).toBe(bars[0].element)
      expect(bars[0].attributes('tabindex')).toBe('0')
    } finally {
      wrapper.unmount()
    }
  })

  it('gives older responses without a group window their own minute grid', () => {
    const wrapper = mount(IntelligenceUptime, { props: { length: 3,
      coverage: { requested_start: '2026-08-25T00:00:00Z', bucket_seconds: 86400 } as never,
      uptime: { ...history([sample(20, 'green')]), window_start: undefined, window_points: undefined },
    } })
    const bars = wrapper.findAll('[role="img"]')
    expect(bars).toHaveLength(60)
    expect(bars[20].classes()).toContain('bg-emerald-500')
  })

  it('keeps technical errors visible in compact account rows, using their actual launch slots', () => {
    const wrapper = mount(IntelligenceUptime, { props: { compact: true,
      uptime: { ...history([{ ...sample(59, 'red', 'timeout_after_retry_2'), window_start: sample(58, 'red').checked_at },
        sample(12, 'yellow'), sample(1, 'green')]), status: 'red' },
    } })
    const bars = wrapper.findAll('[role="img"]')
    expect(bars).toHaveLength(3)
    expect(bars[0].classes()).toContain('bg-emerald-500')
    expect(bars[1].classes()).toContain('bg-amber-400')
    expect(bars[2].classes()).toContain('bg-amber-400')
    expect(bars[2].attributes('title')).toContain('intelligence.timeout')
    expect(bars[2].attributes('title')).toContain(':58')
    expect(wrapper.get('[role="status"]').text()).toContain('intelligence.timeout')
    expect(wrapper.findAll('[tabindex="0"]')).toHaveLength(1)
  })

  it('takes the most recent recorded outcome and expires old judgments', async () => {
    const wrapper = mount(IntelligenceUptime, { props: { uptime: history([sample(35, 'green')]) } })
    expect(wrapper.get('[role="status"]').text()).toContain('stale')
    await wrapper.setProps({ uptime: { ...history([sample(57, 'green'), sample(59, 'red', 'timeout')]), status: 'red' } })
    expect(wrapper.get('[role="status"]').text()).toContain('timeout')
    expect(wrapper.get('[role="status"] i').classes()).toContain('bg-amber-400')
    await wrapper.setProps({ uptime: history([]) })
    expect(wrapper.findAll('[role="img"]')).toHaveLength(60)
    expect(wrapper.get('[role="status"]').text()).toContain('unknown')
  })

  it('does not display a previous successful check for omitted or inconclusive account data', async () => {
    const uptime = { ...history([sample(59, 'green')]), status: 'red' as const }
    const wrapper = mount(IntelligenceUptime, { props: { compact: true, uptime } })
    expect(wrapper.get('[role="status"]').text()).toContain('unavailable')
    await wrapper.setProps({ uptime: { ...history(), checked_at: undefined } })
    expect(wrapper.get('[role="status"]').text()).toContain('unknown')
    expect(wrapper.findAll('[role="img"]')).toHaveLength(0)
    await wrapper.setProps({ uptime: { ...uptime, checked_at: sample(59, 'red').checked_at,
      expected: 2, passed: 0, failed: 0, unavailable: 2, detail: 'partial' } })
    expect(wrapper.get('[role="status"]').text()).toContain('unavailable')
  })

  it('uses the same any-match policy on legacy group cards without displaying coverage', async () => {
    const observation = { ...sample(59, 'red', 'partial'), expected: 2, passed: 1, unavailable: 1 }
    const uptime = { ...history([observation]), ...observation }
    const wrapper = mount(IntelligenceUptime, { props: { uptime } })
    expect(wrapper.get('[role="status"] i').classes()).toContain('bg-emerald-500')
    expect(wrapper.findAll('[role="img"]')[59].classes()).toContain('bg-emerald-500')
    expect(wrapper.html()).not.toContain('intelligence.coverage')
    const failed = { ...observation, passed: 0, unavailable: 2 }
    await wrapper.setProps({ uptime: { ...history([failed]), ...failed } })
    expect(wrapper.get('[role="status"] i').classes()).toContain('bg-amber-400')
    expect(wrapper.findAll('[role="img"]')[59].classes()).toContain('bg-amber-400')
  })

  it('moves an observation to its correct minute after refresh and drops expired ones', async () => {
    const uptime = history([sample(0, 'green'), sample(58, 'yellow')])
    const wrapper = mount(IntelligenceUptime, { props: { uptime } })
    await wrapper.setProps({ uptime: { ...uptime, window_start: new Date(start + 60_000).toISOString() } })
    const bars = wrapper.findAll('[role="img"]')
    expect(bars).toHaveLength(60)
    expect(bars.every(bar => !bar.classes().includes('bg-emerald-500'))).toBe(true)
    expect(bars[57].classes()).toContain('bg-amber-400')
    expect(bars[59].attributes('title')).toContain('intelligence.noRecord')
  })

  it('prefers 6.3 alone on channel cards while retaining the earlier configuration when absent', async () => {
    const primary = history([sample(59, 'green')])
    const secondary = { ...history([sample(59, 'red', 'capacity_busy')]), model: 'gpt-6.2-sol' }
    const row = { platform: 'openai', buckets: [], intelligence: primary, intelligence_models: [primary, secondary] } as unknown as MonitorMatrixRow
    const wrapper = mount(ChannelMonitorV3Card, { props: { row, countdownSeconds: 60, timelineWindow: passiveTimelineWindow('90m', undefined, Date.now()) },
      global: { stubs: { ProviderIcon: true, ChannelMonitorV3Timeline: true } } })
    expect(wrapper.findAllComponents(ChannelMonitorV3Intelligence).map(c => c.props('uptime').model)).toEqual([primary.model, secondary.model])
    expect(wrapper.findAll('[role="status"]').map(c => c.text())).toEqual(['channelMonitorV3.intelligence.correct', 'channelMonitorV3.intelligence.busy'])
    const latest = { ...primary, model: 'gpt-6.3-astra' }
    await wrapper.setProps({ row: { ...row, intelligence_models: [primary, secondary, latest] } })
    expect(wrapper.findAllComponents(ChannelMonitorV3Intelligence).map(c => c.props('uptime').model)).toEqual([latest.model])
    expect(wrapper.text()).not.toContain(secondary.model)
    await wrapper.setProps({ row: { ...row, intelligence_models: undefined } })
    expect(wrapper.findAllComponents(ChannelMonitorV3Intelligence)).toHaveLength(1)
    expect(wrapper.text()).not.toContain(secondary.model)
  })

  it.each(['openai', 'anthropic', 'grok', 'gemini'])('only adds the aligned answer timeline to OpenAI cards (%s)', platform => {
    const row = { platform, group_id: 7, group_name: 'Example', metrics: { cache_rate: 0, error_rate: 0, ttft: { p50_ms: null } }, health: { overall: 'unknown' }, buckets: [] } as unknown as MonitorMatrixRow
    const wrapper = mount(ChannelMonitorV3Card, { props: { row, countdownSeconds: 60, timelineWindow: passiveTimelineWindow('90m', undefined, Date.now()) },
      global: { stubs: { ProviderIcon: true, ChannelMonitorV3Timeline: true } } })
    expect(wrapper.findComponent(ChannelMonitorV3Intelligence).exists()).toBe(platform === 'openai')
    if (platform === 'openai') expect(wrapper.getComponent(ChannelMonitorV3Intelligence).findAll('[role="img"]')).toHaveLength(18)
  })
})
