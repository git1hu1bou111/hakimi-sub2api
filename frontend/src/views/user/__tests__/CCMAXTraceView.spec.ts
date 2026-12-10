import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import DataTable from '@/components/common/DataTable.vue'
import Pagination from '@/components/common/Pagination.vue'
import TablePageLayout from '@/components/layout/TablePageLayout.vue'
import PlatformTypeBadge from '@/components/common/PlatformTypeBadge.vue'
import AccountStatusIndicator from '@/components/account/AccountStatusIndicator.vue'
import UsageProgressBar from '@/components/account/UsageProgressBar.vue'
import Toggle from '@/components/common/Toggle.vue'
import CCMAXTraceView from '../CCMAXTraceView.vue'

const { get, replace } = vi.hoisted(() => ({ get: vi.fn(), replace: vi.fn() }))
vi.mock('@/api/client', () => ({ default: { get } }))
vi.mock('vue-router', () => ({
  useRoute: () => ({ query: {} }),
  useRouter: () => ({ replace })
}))
vi.mock('vue-i18n', async importOriginal => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key })
}))
vi.mock('@/components/layout/AppLayout.vue', () => ({
  default: { template: '<main><slot /></main>' }
}))

const account = {
  no: 42, status: 'active', conc: 2, sess: 3, sess_max: 10,
  usage_5h: 0.3, usage_7d: 0.82, fable_usage: null,
  enabled: true, platform: 'anthropic', plan: 'Claude Ultra',
  created_at: '2026-01-01T13:00:00Z', reset_7d_at: '2026-12-31T00:00:00Z',
  label: 'fixture-private-label', session_key: 'fixture-private-value'
}

describe('CCMAX trace accounts', () => {
  afterEach(() => vi.useRealTimers())
  beforeEach(() => {
    Object.defineProperty(window, 'matchMedia', {
      configurable: true,
      value: vi.fn().mockImplementation((media: string) => ({
        media, matches: true, addEventListener: vi.fn(), removeEventListener: vi.fn()
      }))
    })
    Object.defineProperty(document, 'visibilityState', {configurable: true, value: 'visible'})
    get.mockReset()
    get.mockResolvedValue({ data: { items: [account], total: 60, truncated: false } })
    replace.mockReset()
    replace.mockResolvedValue(undefined)
  })

  it('opens the account details without another API request or a usage-record entry', async () => {
    get.mockResolvedValue({ data: { items: [{ ...account, no: 842, plan: 'Claude Ultra 20x' }], total: 1,
      sync: { state: 'ready', accounts_synced_at: '2026-12-10T15:22:00Z' } } })
    const wrapper = mount(CCMAXTraceView, { attachTo: document.body })
    try {
      await flushPromises()
      const trigger = wrapper.get('[data-test="ccmax-account-details-trigger"]')
      ;(trigger.element as HTMLElement).focus()
      await trigger.trigger('click')
      await flushPromises()
      const dialog = document.querySelector('[role="dialog"]')!
      expect(dialog).not.toBeNull()
      expect(dialog.textContent).toContain('账号 842')
      expect(dialog.textContent).toContain('已隐藏')
      expect(dialog.textContent).toContain('Claude Ultra 20x')
      expect(dialog.textContent).toContain('2026/12/10 23:22:00')
      expect(dialog.textContent).toContain('30%')
      expect(dialog.textContent).toContain('重置时间未提供')
      expect(dialog.textContent).not.toContain('fixture-private')
      expect(dialog.textContent).not.toContain('OAuth')
      expect(dialog.textContent).not.toContain('查看此账号使用记录')
      expect(dialog.querySelectorAll('input,select,textarea,[contenteditable=true]')).toHaveLength(0)
      expect(dialog.querySelectorAll('button')).toHaveLength(1)
      const close = dialog.querySelector('button')!
      expect(document.activeElement).toBe(close)
      close.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', shiftKey: true, bubbles: true, cancelable: true }))
      expect(document.activeElement).toBe(close)
      document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
      await flushPromises()
      await vi.waitFor(() => expect(document.querySelector('[role="dialog"]')).toBeNull())
      expect(document.activeElement).toBe(trigger.element)
      expect(get).toHaveBeenCalledTimes(1)
    } finally { wrapper.unmount() }
  })

  it('shows zero usage and missing metadata honestly, and closes using the shared close button', async () => {
    get.mockResolvedValue({ data: { items: [{ ...account, usage_5h: 0, usage_7d: null, fable_usage: 1.2,
      platform: undefined, plan: undefined, created_at: undefined, reset_5h_at: '2020-01-01T00:00:00Z' }], total: 1 } })
    const wrapper = mount(CCMAXTraceView, { attachTo: document.body })
    try {
      await flushPromises()
      await wrapper.get('[data-test="ccmax-account-details-trigger"]').trigger('click')
      await flushPromises()
      const dialog = document.querySelector('[role="dialog"]')!
      expect(dialog.textContent).toContain('0%')
      expect(dialog.textContent).toContain('120%')
      expect(dialog.textContent).toContain('采样时间 未提供')
      expect(dialog.textContent).toContain('已到重置时间，等待下次采样')
      expect(dialog.querySelectorAll('[role="progressbar"]')[0].getAttribute('aria-valuenow')).toBe('0')
      expect(dialog.querySelectorAll('[role="progressbar"]')[1].getAttribute('aria-valuenow')).toBeNull()
      expect(dialog.querySelectorAll('[role="progressbar"]')[2].getAttribute('aria-valuenow')).toBe('100')
      ;(dialog.querySelector('button') as HTMLButtonElement).click()
      await vi.waitFor(() => expect(document.querySelector('[role="dialog"]')).toBeNull())
      expect(get).toHaveBeenCalledTimes(1)
    } finally { wrapper.unmount() }
  })

  it('renders the original layout and table without actions, selection, editing, or private fields', async () => {
    const wrapper = mount(CCMAXTraceView)
    await flushPromises()
    const table = wrapper.findComponent(DataTable)
    expect(wrapper.findComponent(TablePageLayout).exists()).toBe(true)
    expect(table.exists()).toBe(true)
    expect(table.props('rowKey')).toBe('no')
    expect(table.props('selectable')).toBe(false)
    expect(table.props('clickableRows')).toBe(false)
    expect(table.props('columns').map((col: { key: string }) => col.key)).not.toContain('actions')
    expect(table.props('columns').map((col: { label: string }) => col.label)).toEqual([
      '名称', '账号 ID', '平台/类型', '状态', '调度', '用量窗口', '创建时间'
    ])
    expect(table.getComponent(PlatformTypeBadge).props('type')).toBeUndefined()
    expect(table.getComponent(PlatformTypeBadge).text()).not.toContain('OAuth')
    expect(table.getComponent(AccountStatusIndicator).props('readOnlyStatus')).toEqual({ label: '正常', tone: 'success' })
    const toggle = table.getComponent(Toggle)
    expect(toggle.props('readOnly')).toBe(true)
    await toggle.trigger('click')
    expect(toggle.emitted('update:modelValue')).toBeUndefined()
    expect(table.findAllComponents(UsageProgressBar).map(bar => bar.props('label'))).toEqual(['5h', '7d'])
    expect(table.findAllComponents(UsageProgressBar)[1].props('resetsAt')).toBe(account.reset_7d_at)
    expect(table.findAll('input, select, textarea, [contenteditable=true]')).toHaveLength(0)
    expect(table.findAll('button')).toHaveLength(1)
    expect(table.get('button').attributes('aria-haspopup')).toBe('dialog')
    expect(table.text()).toContain('#42')
    expect(table.text()).toContain('Claude Ultra')
    expect(table.text()).toContain('82%')
    expect(table.text()).not.toContain('fixture-private')
    await table.get('tbody tr').trigger('click')
    expect(table.emitted('rowClick')).toBeUndefined()
    expect(get).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('renders account 842 Ultra 20x using the original badge and keeps it read-only', async () => {
    get.mockResolvedValue({ data: { items: [{ ...account, no: 842, plan: 'Claude Ultra 20x' }], total: 1 } })
    const wrapper = mount(CCMAXTraceView)
    await flushPromises()
    const table = wrapper.getComponent(DataTable)
    const badge = table.getComponent(PlatformTypeBadge)
    expect(table.text()).toContain('#842')
    expect(badge.text()).toContain('Anthropic')
    expect(badge.text()).toContain('Claude Ultra 20x')
    expect(badge.props('type')).toBeUndefined()
    expect(badge.text()).not.toContain('OAuth')
    const toggle = table.getComponent(Toggle)
    expect(toggle.props('readOnly')).toBe(true)
    await toggle.trigger('click')
    expect(toggle.emitted('update:modelValue')).toBeUndefined()
    expect(table.findAll('input, select, textarea, [contenteditable=true]')).toHaveLength(0)
    expect(table.findAll('button')).toHaveLength(1)
    expect(table.get('button').attributes('aria-haspopup')).toBe('dialog')
    expect(get).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('uses the native paginator and preserves the applied filter across pages', async () => {
    const wrapper = mount(CCMAXTraceView)
    await flushPromises()
    await wrapper.get('input[placeholder="例如 #123"]').setValue('#42')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    const pagination = wrapper.findComponent(Pagination)
    expect(pagination.exists()).toBe(true)
    pagination.vm.$emit('update:page', 2)
    await flushPromises()
    expect(get).toHaveBeenLastCalledWith('/ccmax-trace/accounts', {
      params: { account: '#42', status: '', page: 2, page_size: 30 }
    })
    wrapper.unmount()
  })

  it('uses the shared mobile account cards without exposing controls or private fields', async () => {
    vi.mocked(window.matchMedia).mockImplementation((media: string) => ({
      matches: false, media, onchange: null, addEventListener: vi.fn(),
      removeEventListener: vi.fn(), addListener: vi.fn(), removeListener: vi.fn(),
      dispatchEvent: vi.fn()
    }))
    const wrapper = mount(CCMAXTraceView)
    await flushPromises()
    const table = wrapper.getComponent(DataTable)
    expect(table.find('table').exists()).toBe(false)
    expect(table.text()).toContain('#42')
    expect(table.text()).toContain('82%')
    expect(table.text()).not.toContain('fixture-private')
    expect(table.findAll('input, select, textarea, [contenteditable=true]')).toHaveLength(0)
    expect(table.findAll('button')).toHaveLength(1)
    expect(table.get('button').attributes('aria-haspopup')).toBe('dialog')
    wrapper.unmount()
  })

  it('returns to an existing page when the upstream account count shrinks', async () => {
    const wrapper = mount(CCMAXTraceView)
    await flushPromises()
    get.mockResolvedValueOnce({ data: { items: [], total: 1, truncated: false } })
    get.mockResolvedValueOnce({ data: { items: [account], total: 1, truncated: false } })
    wrapper.getComponent(Pagination).vm.$emit('update:page', 2)
    await flushPromises()
    expect(get).toHaveBeenLastCalledWith('/ccmax-trace/accounts', {
      params: { account: '', status: '', page: 1, page_size: 30 }
    })
    expect(wrapper.getComponent(Pagination).props('page')).toBe(1)
    expect(wrapper.getComponent(DataTable).text()).toContain('#42')
    wrapper.unmount()
  })

  it('leaves the recent tab on its existing request list', async () => {
    const wrapper = mount(CCMAXTraceView)
    await flushPromises()
    get.mockResolvedValueOnce({
      data: { items: [{
        request_id: 'fixture-request', account_no: 42, req_time: '2026-01-01T13:00:00Z',
        model: 'fixture-model', input: 0, output: 1, cache_create: 0, cache_read: 0
      }], total: 1, truncated: false }
    })
    await wrapper.findAll('nav[aria-label="溯源子页面"] button')[1].trigger('click')
    await flushPromises()
    expect(wrapper.findComponent(DataTable).exists()).toBe(false)
    expect(wrapper.text()).toContain('fixture-request')
    expect(get).toHaveBeenLastCalledWith('/ccmax-trace/recent', {
      params: { page: 1, page_size: 30 }
    })
    wrapper.unmount()
  })
  it('refreshes recent page one quietly every five seconds and stops on hidden tabs, pagination, and unmount', async () => {
    vi.useFakeTimers({toFake:['setInterval','clearInterval']})
    const wrapper=mount(CCMAXTraceView)
    await flushPromises()
    await vi.advanceTimersByTimeAsync(5000)
    expect(get).toHaveBeenCalledTimes(1) // account list is not polled
    const record=(id:string)=>({request_id:id,account_no:42,req_time:'2026-12-10T10:30:00Z',model:'fixture',input:1,output:2,cache_create:0,cache_read:0})
    get.mockResolvedValue({data:{items:[record('r1')],total:60,sync:{realtime:true,state:'ready',synced_at:null,latest_polled_at:'2026-12-10T10:30:02Z',history_state:'syncing'}}})
    await wrapper.findAll('nav[aria-label="溯源子页面"] button')[1].trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('最新记录同步')
    expect(wrapper.text()).toContain('历史记录后台补齐中')
    let resolve!: (v:unknown)=>void
    get.mockImplementationOnce(()=>new Promise(r=>{resolve=r}))
    await vi.advanceTimersByTimeAsync(5000)
    expect(get).toHaveBeenCalledTimes(3)
    expect(wrapper.text()).toContain('r1')
    expect(wrapper.text()).not.toContain('正在读取')
    await vi.advanceTimersByTimeAsync(5000)
    expect(get).toHaveBeenCalledTimes(3) // no overlapping quiet request
    resolve({data:{items:[record('r2')],total:60}})
    await flushPromises()
    expect(wrapper.text()).toContain('r2')
    Object.defineProperty(document,'visibilityState',{configurable:true,value:'hidden'})
    await vi.advanceTimersByTimeAsync(5000)
    expect(get).toHaveBeenCalledTimes(3)
    Object.defineProperty(document,'visibilityState',{configurable:true,value:'visible'})
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(get).toHaveBeenCalledTimes(4)
    await wrapper.findAll('button').find(b=>b.text()==='下一页')!.trigger('click')
    await flushPromises()
    expect(get).toHaveBeenCalledTimes(5)
    await vi.advanceTimersByTimeAsync(10000)
    expect(get).toHaveBeenCalledTimes(5)
    wrapper.unmount()
    await vi.advanceTimersByTimeAsync(10000)
    document.dispatchEvent(new Event('visibilitychange'))
    expect(get).toHaveBeenCalledTimes(5)
  })

  it('retains records after a quiet error and ignores a stale refresh after changing tabs', async () => {
    vi.useFakeTimers({toFake:['setInterval','clearInterval']})
    const wrapper=mount(CCMAXTraceView)
    await flushPromises()
    const row={request_id:'keep-row',account_no:42,req_time:'2026-12-10T10:30:00Z',model:'fixture',input:1,output:2,cache_create:0,cache_read:0}
    get.mockResolvedValue({data:{items:[row],total:1}})
    await wrapper.findAll('nav[aria-label="溯源子页面"] button')[1].trigger('click')
    await flushPromises()
    get.mockRejectedValueOnce(new Error('temporary error'))
    await vi.advanceTimersByTimeAsync(5000)
    await flushPromises()
    expect(wrapper.text()).toContain('keep-row')
    expect(wrapper.text()).toContain('temporary error')
    let resolve!: (v:unknown)=>void
    get.mockImplementationOnce(()=>new Promise(r=>{resolve=r}))
    await vi.advanceTimersByTimeAsync(5000)
    get.mockResolvedValueOnce({data:{items:[account],total:1}})
    await wrapper.findAll('nav[aria-label="溯源子页面"] button')[0].trigger('click')
    await flushPromises()
    resolve({data:{items:[row],total:1}})
    await flushPromises()
    expect(wrapper.getComponent(DataTable).text()).toContain('#42')
    expect(wrapper.text()).not.toContain('keep-row')
    wrapper.unmount()
  })

})
