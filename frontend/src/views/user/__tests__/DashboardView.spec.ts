import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import DashboardView from '../DashboardView.vue'
import UserDashboardCharts from '@/components/user/dashboard/UserDashboardCharts.vue'
import { formatDateLocalInput } from '@/utils/format'

const { get, refreshUser } = vi.hoisted(() => ({ get: vi.fn(), refreshUser: vi.fn() }))
vi.mock('vue-chartjs', () => ({ Doughnut: { template: '<div />' }, Line: { template: '<div />' } }))
vi.mock('@/api/client', () => ({ apiClient: { get } }))
vi.mock('@/api/user', () => ({ getMyPlatformQuotas: async () => ({ platform_quotas: [] }) }))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ refreshUser, user: { balance: 10 }, isSimpleMode: false }) }))
vi.mock('vue-i18n', async importOriginal => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key })
}))
vi.mock('@/components/layout/AppLayout.vue', () => ({ default: { template: '<main><slot /></main>' } }))
vi.mock('@/components/user/dashboard/UserDashboardQuickActions.vue', () => ({ default: { template: '<div />' } }))

const stats = '/usage/dashboard/stats'
const models = '/usage/dashboard/models'
const trend = '/usage/dashboard/trend'
const usage = '/usage'
const modelRow = { model: 'current', requests: 1, cost: 1, actual_cost: 1, total_tokens: 200 }

const mountPage = () => mount(DashboardView, {
  global: {
    stubs: {
      UserDashboardStats: { props: ['stats'], template: '<div>stats {{ stats.today_requests }}</div>' },
      UserDashboardRecentUsage: { props: ['data'], template: '<div>recent {{ data.length }}</div>' },
      TokenUsageTrend: {
        props: ['trendData', 'loading'],
        template: '<div v-if="!loading">trend {{ trendData[0]?.date }}</div>'
      },
      DateRangePicker: true, Select: true, LoadingSpinner: true
    }
  }
})

function deferred() {
  let resolve!: (value: unknown) => void
  let reject!: (reason: Error) => void
  const promise = new Promise((ok, fail) => { resolve = ok; reject = fail })
  return { promise, resolve, reject }
}

function calls(path: string) {
  return get.mock.calls.filter(([url]) => url === path).map(([, options]) => options)
}

enableAutoUnmount(afterEach)

describe('user dashboard requests', () => {
  let responses: Record<string, unknown>
  beforeEach(() => {
    responses = {
      [stats]: { today_requests: 14 },
      [models]: { models: [modelRow] },
      [trend]: { trend: [{ date: 'today' }] },
      [usage]: { items: Array.from({ length: 5 }, (_, id) => ({ id })) }
    }
    get.mockReset().mockImplementation(async (path: string) => ({ data: await responses[path] }))
    refreshUser.mockReset().mockResolvedValue({})
  })

  it('requests just the latest five entries and renders ready sections without waiting for stats, user or models', async () => {
    refreshUser.mockReturnValueOnce(deferred().promise)
    const slowStats = deferred()
    const slowModels = deferred()
    responses[stats] = slowStats.promise
    responses[models] = slowModels.promise
    const wrapper = mountPage()
    await flushPromises()

    expect(calls(usage)).toHaveLength(1)
    expect(calls(usage)[0].params).toEqual({
      start_date: formatDateLocalInput(new Date(Date.now() - 6 * 86400000)),
      end_date: formatDateLocalInput(new Date()), page: 1, page_size: 5
    })
    expect(calls(stats)).toHaveLength(1)
    expect(wrapper.text()).toContain('trend today')
    expect(wrapper.text()).toContain('recent 5')
    expect(wrapper.text()).not.toContain('stats 14')

    slowStats.resolve({ today_requests: 14 })
    slowModels.reject(new Error('timeout'))
    await flushPromises()
    expect(wrapper.text()).toContain('stats 14')
    expect(wrapper.text()).toContain('trend today')
    expect(wrapper.findAll('[role="alert"]')).toHaveLength(1)
    expect(wrapper.get('button').attributes('disabled')).toBeUndefined()
  })

  it('retains model data when trend and stats fail, and retries on manual refresh', async () => {
    const failure = deferred()
    responses[stats] = responses[trend] = failure.promise
    const wrapper = mountPage()
    failure.reject(new Error('timeout'))
    await flushPromises()
    expect(wrapper.text()).toContain('current')
    expect(wrapper.findAll('[role="alert"]')).toHaveLength(2)
    responses[stats] = { today_requests: 20 }
    responses[trend] = { trend: [{ date: 'new' }] }
    await wrapper.get('button').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('stats 20')
    expect(wrapper.text()).toContain('trend new')
    expect(wrapper.findAll('[role="alert"]')).toHaveLength(0)
  })

  it('cancels superseded chart requests, ignores late results and reloads only trend for granularity', async () => {
    const oldModels = deferred()
    const oldTrend = deferred()
    responses[models] = oldModels.promise
    responses[trend] = oldTrend.promise
    const wrapper = mountPage()
    const charts = wrapper.getComponent(UserDashboardCharts)
    await flushPromises()
    responses[models] = { models: [modelRow] }
    responses[trend] = { trend: [{ date: 'new' }] }
    charts.vm.$emit('update:startDate', '2025-01-01')
    charts.vm.$emit('update:endDate', '2025-01-02')
    await flushPromises()

    expect(calls(models)).toHaveLength(2)
    expect(calls(trend)).toHaveLength(2)
    expect(calls(models)[0].signal.aborted).toBe(true)
    expect(calls(trend)[0].signal.aborted).toBe(true)
    expect(calls(models)[1].params).toEqual({ start_date: '2025-01-01', end_date: '2025-01-02' })
    oldModels.resolve({ models: [{ ...modelRow, model: 'obsolete' }] })
    oldTrend.reject(new Error('old timeout'))
    await flushPromises()
    expect(wrapper.text()).toContain('current')
    expect(wrapper.text()).not.toContain('obsolete')
    expect(wrapper.text()).toContain('trend new')
    expect(wrapper.findAll('[role="alert"]')).toHaveLength(0)

    charts.vm.$emit('update:granularity', 'hour')
    await flushPromises()
    expect(calls(trend)).toHaveLength(3)
    expect(calls(trend)[2].params.granularity).toBe('hour')
    expect(calls(models)).toHaveLength(2)
    expect(calls(usage)).toHaveLength(1)
  })

  it('does not duplicate in-flight requests and cancels outstanding chart and list fetches on unmount', async () => {
    responses[models] = responses[trend] = responses[usage] = responses[stats] = deferred().promise
    const wrapper = mountPage()
    wrapper.getComponent(UserDashboardCharts).vm.$emit('refresh')
    await flushPromises()
    for (const path of [models, trend, usage, stats]) expect(calls(path)).toHaveLength(1)
    wrapper.unmount()
    for (const path of [models, trend, usage]) expect(calls(path)[0].signal.aborted).toBe(true)
  })
})
