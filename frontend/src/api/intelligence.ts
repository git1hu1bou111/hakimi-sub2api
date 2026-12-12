import { apiClient } from './client'
import type { ApiKey } from '@/types'

// Old reports are read-only. Only the fingerprint options can start a new test.
type TestKind = 'fingerprint' | 'questions' | 'animation'
interface LegacyQuestion {
  id: string
  title: string
  prompt: string
  status: string
  answer?: string
}

export interface IntelligenceOptions {
  kind: TestKind
  models: string[]
  unavailable_models?: Record<string, string>
  questions: LegacyQuestion[]
  timeout_seconds: number
}

export interface FingerprintRound {
  round: number
  verdict: 'pass' | 'fail' | 'unknown'
  reason: string
  prediction?: string
  confidence?: number
  outputs: { text: string; expected_count: number }[]
}

export interface FingerprintEvidence {
  sdk_version: string
  bank_built_at: string
  bank_sha256: string
  reference_model: string
  rounds: FingerprintRound[]
}

export interface IntelligenceRun {
  id: string
  model: string
  kind: TestKind
  status: 'running' | 'completed' | 'failed'
  created_at: string
  deadline_at: string
  finished_at: string | null
  result: {
    verdict?: 'pass' | 'fail' | 'unknown'
    reason?: string
    rounds?: number
    evidence?: FingerprintEvidence
    error?: string
    questions: LegacyQuestion[]
    html?: string
    input_tokens: number
    output_tokens: number
    cache_read_tokens: number
    cache_creation_tokens: number
    actual_cost?: number
  }
}

export function supportsFingerprint(key: ApiKey): boolean {
  return key.group?.status === 'active'
}

export const intelligenceApi = {
  async options(key: number) {
    return (await apiClient.get<IntelligenceOptions>(`/keys/${key}/intelligence/options`)).data
  },
  async start(key: number, model: string) {
    return (await apiClient.post<IntelligenceRun>(`/keys/${key}/intelligence`, { model })).data
  },
  async get(key: number, run: string) {
    return (await apiClient.get<IntelligenceRun>(`/keys/${key}/intelligence/${run}`)).data
  },
  async history(key: number) {
    return (await apiClient.get<IntelligenceRun[]>(`/keys/${key}/intelligence`)).data
  }
}
