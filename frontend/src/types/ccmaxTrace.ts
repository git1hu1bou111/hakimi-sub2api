import type { AccountPlatform, AccountType } from '@/types'

export interface CCMAXTraceAccount {
  no: number
  status: string
  enabled?: boolean
  created_at?: string
  platform?: AccountPlatform
  type?: AccountType
  plan?: string
  usage_5h: number | null
  usage_7d: number | null
  fable_usage: number | null
  reset_5h_at?: string
  reset_7d_at?: string
  reset_fable_at?: string
}
