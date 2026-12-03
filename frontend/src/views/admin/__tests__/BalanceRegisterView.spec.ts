import { flushPromises, mount } from '@vue/test-utils'
import { ref } from 'vue'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import View from '../BalanceRegisterView.vue'
import type { BalanceRegisterPage, BalanceRegisterRow } from '@/api/admin/balanceRegister'

const { api, showError } = vi.hoisted(() => ({
  api: { list: vi.fn(), updateThreshold: vi.fn(), candidates: vi.fn(), register: vi.fn(), remove: vi.fn(), undoRemove: vi.fn(), check: vi.fn() },
  showError: vi.fn()
}))
vi.mock('@/api/admin/balanceRegister', () => ({ balanceRegister: api }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError, showSuccess: vi.fn() }) }))
vi.mock('@/components/layout/AppLayout.vue', () => ({ default: { template: '<main><slot/></main>' } }))
vi.mock('vue-i18n', async importOriginal => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string, vars?: { threshold?: string }) => vars?.threshold ? key + ' ' + vars.threshold : key, locale: ref('zh') })
}))

const now = '2026-12-04T00:15:20+08:00'
const row: BalanceRegisterRow = {
  user_id: 12, username: 'A12', email: 't@example.invalid', balance: 300, source: 'auto', registered_at: now,
  qualified_day: '2026-12-02', qualified_spend: 300, daily_spend: [300, 50, 3.4], spend_24h: 10, hours_remaining: 720,
  last_used_at: now, checked_at: null, checked_today: false
}
let users: BalanceRegisterRow[] = []
let threshold: number | undefined
const mountView = () => mount(View, { global: { stubs: { UserManagementTabs: true, Pagination: true, Icon: true } } })

describe('admin balance register', () => {
  beforeEach(() => {
    vi.resetAllMocks()
    vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
    vi.setSystemTime(new Date(now))
    users = [{ ...row }]
    threshold = undefined
    api.list.mockImplementation(async () => ({
      items: users, page: 1, page_size: 20, total: users.length, summary: { all: users.length, low: 0, checked: 0 },
      threshold, dates: ['2026-12-02', '2026-12-03', '2026-12-04'], as_of: now, syncing: false
    } satisfies BalanceRegisterPage))
  })
  afterEach(() => { vi.restoreAllMocks(); vi.useRealTimers() })

  it('shows the persisted threshold in both the rule and picker, permits cancellation and validates USD cents', async () => {
    threshold = 450.25
    const view = mountView()
    await flushPromises()
    expect(view.get('header').text()).toContain('$450.25')
    await view.get('[aria-controls="balance-picker"]').trigger('click')
    expect(view.get('#balance-picker').text()).toContain('$450.25')
    await view.get('[aria-controls="balance-threshold-form"]').trigger('click')
    const field = view.get<HTMLInputElement>('#balance-threshold')
    expect(field.element.value).toBe('450.25')
    for (const invalid of ['', '0', '-3', '0.001', '301.125', '1e3', '1000000000.01']) {
      await field.setValue(invalid)
      await view.get('#balance-threshold-form').trigger('submit')
      expect(view.get('#balance-threshold-error').isVisible()).toBe(true)
    }
    await field.setValue('12.50')
    await view.get('#balance-threshold-form button[type="button"]').trigger('click')
    expect(api.updateThreshold).not.toHaveBeenCalled()
    expect(view.get('header').text()).toContain('$450.25')
    expect(view.find('#balance-threshold-form').exists()).toBe(false)
    view.unmount()
  })

  it('falls back to $300, keeps a failed edit for retry, then immediately reloads the saved threshold', async () => {
    const view = mountView()
    await flushPromises()
    expect(view.get('header').text()).toContain('$300.00')
    await view.get('[aria-controls="balance-threshold-form"]').trigger('click')
    await view.get('#balance-threshold').setValue('0.01')
    api.updateThreshold.mockRejectedValueOnce(new Error('temporarily unavailable'))
    await view.get('#balance-threshold-form').trigger('submit')
    await flushPromises()
    expect(view.get('#balance-threshold-error').text()).toBe('temporarily unavailable')
    expect(view.get('header').text()).toContain('$300.00')
    api.updateThreshold.mockImplementation(async (value: number) => { threshold = value })
    await view.get('#balance-threshold-form').trigger('submit')
    await flushPromises()
    expect(api.updateThreshold).toHaveBeenLastCalledWith(0.01)
    expect(api.list).toHaveBeenCalledTimes(2)
    expect(view.get('header').text()).toContain('$0.01')
    expect(view.find('#balance-threshold-form').exists()).toBe(false)
    await view.get('[aria-controls="balance-threshold-form"]').trigger('click')
    await view.get('#balance-threshold').setValue('1000000000')
    await view.get('#balance-threshold-form').trigger('submit')
    await flushPromises()
    expect(api.updateThreshold).toHaveBeenLastCalledWith(1000000000)
    view.unmount()
  })

  it('shows one currency amount and prefers the server total, including zero, over legacy daily data', async () => {
    users = [
      { ...row, spend_3d: 1208.45 },
      { ...row, user_id: 13, spend_3d: 0 },
      { ...row, user_id: 14 }
    ]
    const view = mountView()
    await flushPromises()
    expect(view.findAll('.spend .tabular-nums').map(cell => cell.text())).toEqual(['$1,208.45', '$0.00', '$353.40'])
    expect(view.get('thead').text()).toContain('admin.balanceRegister.spend3d')
    expect(view.get('thead').text()).not.toContain('12/02')
    expect(view.find('.day').exists()).toBe(false)
    expect(view.get('.footer').text()).toContain('admin.balanceRegister.refreshCadence')
    expect(view.get('.footer').text()).toContain('admin.balanceRegister.asOf')
    view.unmount()
  })

  it('refreshes immediately on demand and starts a full 30-minute wait after that load', async () => {
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    const view = mountView()
    await flushPromises()
    await vi.advanceTimersByTimeAsync(29 * 60_000)
    expect(api.list).toHaveBeenCalledTimes(1)
    await view.get('[aria-label="admin.balanceRegister.refresh"]').trigger('click')
    await flushPromises()
    expect(api.list).toHaveBeenCalledTimes(2)
    await vi.advanceTimersByTimeAsync(30 * 60_000 - 1)
    expect(api.list).toHaveBeenCalledTimes(2)
    await vi.advanceTimersByTimeAsync(1)
    expect(api.list).toHaveBeenCalledTimes(3)
    view.unmount()
  })

  it('pauses hidden-tab polling, resumes once if overdue and keeps the remaining wait if fresh', async () => {
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    const view = mountView()
    await flushPromises()
    const setHidden = (value: boolean) => {
      hidden.mockReturnValue(value)
      document.dispatchEvent(new Event('visibilitychange'))
    }
    setHidden(true)
    await vi.advanceTimersByTimeAsync(35 * 60_000)
    expect(api.list).toHaveBeenCalledTimes(1)
    setHidden(false)
    await vi.advanceTimersByTimeAsync(1)
    expect(api.list).toHaveBeenCalledTimes(2)
    setHidden(true)
    await vi.advanceTimersByTimeAsync(10 * 60_000)
    setHidden(false)
    await vi.advanceTimersByTimeAsync(19 * 60_000)
    expect(api.list).toHaveBeenCalledTimes(2)
    await vi.advanceTimersByTimeAsync(60_000)
    expect(api.list).toHaveBeenCalledTimes(3)
    view.unmount()
    await vi.advanceTimersByTimeAsync(31 * 60_000)
    expect(api.list).toHaveBeenCalledTimes(3)
  })

  it('uses the timestamp of the actual removal for undo', async () => {
    api.remove.mockImplementation(async () => { users = []; return { removed_at: now } })
    const view = mountView()
    await flushPromises()
    await view.get('.remove-action').trigger('click')
    await flushPromises()
    expect(api.remove).toHaveBeenCalledWith(12)
    expect(view.findAll('.user-row')).toHaveLength(0)
    await view.get('.notice button').trigger('click')
    await flushPromises()
    expect(api.undoRemove).toHaveBeenCalledWith(12, now)
    expect(api.register).not.toHaveBeenCalled()
    view.unmount()
  })

  it('applies the current filter and sends manual inspection changes only after a click', async () => {
    const view = mountView()
    await flushPromises()
    await view.get('.row-actions .text-action').trigger('click')
    expect(api.check).not.toHaveBeenCalled()
    await view.get('.detail-row button').trigger('click')
    await flushPromises()
    expect(api.check).toHaveBeenCalledWith(12, true)
    expect(api.list).toHaveBeenCalledTimes(2)
    await view.findAll('.filter')[1].trigger('click')
    await flushPromises()
    expect(api.list.mock.lastCall?.[0].filter).toBe('low')
    view.unmount()
  })

  it('prevents duplicate manual registration and reopens a previously excluded user', async () => {
    api.candidates.mockResolvedValue([
      { user_id: 12, username: 'A12', email: 'a@example.invalid', state: 'registered' },
      { user_id: 19, username: 'A19', email: 'b@example.invalid', state: 'removed' }
    ])
    const view = mountView()
    await flushPromises()
    await view.get('[aria-controls="balance-picker"]').trigger('click')
    await vi.advanceTimersByTimeAsync(1)
    await flushPromises()
    expect(api.candidates.mock.lastCall?.[0]).toBe('')
    await view.get('#balance-picker input').setValue('A')
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()
    const buttons = view.findAll('#balance-picker li button')
    expect(buttons[0].attributes('disabled')).toBeDefined()
    await buttons[1].trigger('click')
    await flushPromises()
    expect(api.register).toHaveBeenCalledWith(19)
    expect(view.find('#balance-picker').exists()).toBe(false)
    expect(api.list.mock.lastCall?.[0].search).toBe('19')
    view.unmount()
  })
})
