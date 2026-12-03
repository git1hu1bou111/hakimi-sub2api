import { apiClient } from '../client'

export type RegisterFilter = 'all' | 'low' | 'checked'

export interface BalanceRegisterRow {
  user_id: number
  username: string
  email: string
  balance: number
  source: 'auto' | 'manual'
  registered_at: string
  qualified_day: string | null
  qualified_spend: number | null
  daily_spend: number[]
  spend_3d?: number
  spend_24h: number
  hours_remaining: number | null
  last_used_at: string | null
  checked_at: string | null
  checked_today: boolean
}

export interface BalanceRegisterPage {
  items: BalanceRegisterRow[]
  total: number
  page: number
  page_size: number
  threshold?: number
  summary: Record<RegisterFilter, number>
  dates: string[]
  syncing: boolean
  as_of: string
}

export interface BalanceRegisterCandidate {
  user_id: number
  username: string
  email: string
  state: 'available' | 'registered' | 'removed'
}

const base = '/admin/balance-register'

export const balanceRegister = {
  async list(params: { page: number; page_size: number; search: string; filter: RegisterFilter }, signal?: AbortSignal) {
    return (await apiClient.get<BalanceRegisterPage>(base, { params, signal })).data
  },
  async updateThreshold(threshold: number) {
    await apiClient.put(base + '/settings', { threshold })
  },
  async candidates(search: string, signal?: AbortSignal) {
    return (await apiClient.get<{ items: BalanceRegisterCandidate[] }>(base + '/candidates', { params: { search }, signal })).data.items
  },
  async register(id: number) {
    await apiClient.put(base + '/' + id)
  },
  async remove(id: number) {
    return (await apiClient.delete<{ removed_at: string }>(base + '/' + id)).data
  },
  async undoRemove(id: number, removedAt: string) {
    await apiClient.put(base + '/' + id + '/restore', { removed_at: removedAt })
  },
  async check(id: number, checked: boolean) {
    await apiClient.put(base + '/' + id + '/check', { checked })
  }
}
