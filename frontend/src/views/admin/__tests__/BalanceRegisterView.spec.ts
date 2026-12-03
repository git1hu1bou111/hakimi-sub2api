import { flushPromises, mount } from '@vue/test-utils'
import { ref } from 'vue'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import View from '../BalanceRegisterView.vue'
import type { BalanceRegisterPage, BalanceRegisterRow } from '@/api/admin/balanceRegister'

const { api, showError } = vi.hoisted(() => ({
  api: { list: vi.fn(), candidates: vi.fn(), register: vi.fn(), remove: vi.fn(), undoRemove: vi.fn(), check: vi.fn() },
  showError: vi.fn()
}))
vi.mock('@/api/admin/balanceRegister', () => ({ balanceRegister: api }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError, showSuccess: vi.fn() }) }))
vi.mock('@/components/layout/AppLayout.vue', () => ({ default: { template: '<main><slot/></main>' } }))
vi.mock('vue-i18n', async importOriginal => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key, locale: ref('zh') })
}))

const now = '2026-12-04T00:15:20+08:00'
const row: BalanceRegisterRow = {
  user_id: 12, username: 'A12', email: 't@example.invalid', balance: 300, source: 'auto', registered_at: now,
  qualified_day: '2026-12-02', qualified_spend: 300, daily_spend: [300, 50, 3.4], spend_24h: 10, hours_remaining: 720,
  last_used_at: now, checked_at: null, checked_today: false
}
let users: BalanceRegisterRow[] = []
const mountView = () => mount(View, { global: { stubs: { UserManagementTabs: true, Pagination: true, Icon: true } } })

describe('admin balance register', () => {
  beforeEach(() => {
    vi.resetAllMocks()
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
    users = [{ ...row }]
    api.list.mockImplementation(async () => ({
      items: users, page: 1, page_size: 20, total: users.length, summary: { all: users.length, low: 0, checked: 0 },
      dates: ['2026-12-02', '2026-12-03', '2026-12-04'], as_of: now, syncing: false
    } satisfies BalanceRegisterPage))
  })
  afterEach(() => vi.useRealTimers())

  it('uses the timestamp of the actual removal for undo and preserves a 300-dollar qualifying day', async () => {
    api.remove.mockImplementation(async () => { users = []; return { removed_at: now } })
    const view = mountView()
    await flushPromises()
    expect(view.find('.day.hit').text()).toBe('300')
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
