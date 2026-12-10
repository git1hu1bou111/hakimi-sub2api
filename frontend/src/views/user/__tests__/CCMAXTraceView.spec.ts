import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import DataTable from '@/components/common/DataTable.vue'
import Pagination from '@/components/common/Pagination.vue'
import TablePageLayout from '@/components/layout/TablePageLayout.vue'
import CCMAXTraceView from '../CCMAXTraceView.vue'

const { get, replace } = vi.hoisted(() => ({ get: vi.fn(), replace: vi.fn() }))
vi.mock('@/api/client', () => ({ default: { get } }))
vi.mock('vue-router', () => ({
  useRoute: () => ({ query: {} }),
  useRouter: () => ({ replace })
}))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
vi.mock('@/components/layout/AppLayout.vue', () => ({
  default: { template: '<main><slot /></main>' }
}))

const account = {
  no: 42, status: 'active', conc: 2, sess: 3, sess_max: 10,
  usage_5h: 0.3, usage_7d: 0.82, fable_usage: null,
  label: 'fixture-private-label', session_key: 'fixture-private-value'
}

describe('CCMAX trace accounts', () => {
  beforeEach(() => {
    Object.defineProperty(window, 'matchMedia', {
      configurable: true,
      value: vi.fn().mockImplementation((media: string) => ({
        media, matches: true, addEventListener: vi.fn(), removeEventListener: vi.fn()
      }))
    })
    get.mockReset()
    get.mockResolvedValue({ data: { items: [account], total: 60, truncated: false } })
    replace.mockReset()
    replace.mockResolvedValue(undefined)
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
    expect(table.findAll('button, input, [contenteditable=true]')).toHaveLength(0)
    expect(table.text()).toContain('#42')
    expect(table.text()).toContain('82%')
    expect(table.text()).not.toContain('fixture-private')
    await table.get('tbody tr').trigger('click')
    expect(table.emitted('rowClick')).toBeUndefined()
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
    expect(table.findAll('button, input, [contenteditable=true]')).toHaveLength(0)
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
})
