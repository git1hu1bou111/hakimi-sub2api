import { createSharedComposable, useTimestamp } from '@vueuse/core'
import type { FingerprintCounts, IntelligencePoint, IntelligenceUptime, MonitorMatrixRow } from '@/api/channelMonitorV2'
import { minuteMs } from './passiveTimeline'

// One clock for all rows. A failed refresh must not keep a previous match green indefinitely.
export const useFingerprintClock = createSharedComposable(() => useTimestamp({ interval: 15_000 }))

export function fingerprintModels(row: MonitorMatrixRow) {
  // Keep one empty section when data has not arrived, and avoid duplicating the legacy primary model.
  return row.intelligence_models?.length ? row.intelligence_models : [row.intelligence]
}

// Never interpolate a raw diagnostic, model prediction, or provider message in the public UI.
const reasonKeys: Record<string, string> = {
  mixed: 'mixed', no_members: 'noMembers', missing: 'missing',
  timeout: 'timeout', timeout_or_read_error: 'readError', network_error: 'readError',
  invalid_response: 'invalidResponse', empty_response: 'invalidResponse',
  response_error: 'responseError', request_error: 'responseError', response_too_large: 'tooLarge',
  stream_incomplete: 'streamIncomplete', capacity_busy: 'busy', challenge_error: 'challengeError',
  no_reference: 'noReference', not_model: 'noPrediction', unscorable: 'noPrediction',
  insufficient_answers: 'insufficient', insufficient_samples: 'insufficient',
  unconfirmed: 'unconfirmed', unconfirmed_mismatch: 'unconfirmed',
  conflicting_predictions: 'conflicting', budget_exhausted: 'budgetExhausted',
}

export function fingerprintReason(detail?: string) {
  const code = detail?.split(':', 1)[0].replace(/_after_retry_\d+$/, '') ?? ''
  if (/^http_\d{3}$/.test(code)) return 'responseError'
  return Object.prototype.hasOwnProperty.call(reasonKeys, code) ? reasonKeys[code] : 'unavailable'
}

export function coverageOf(item?: FingerprintCounts) {
  if (!item?.expected || item.expected < 0) return undefined
  const { expected, passed = 0, failed = 0 } = item
  const valid = passed + failed
  return { expected, passed, failed, valid, unavailable: Math.max(0, item.unavailable ?? 0, expected - valid) }
}

export type FingerprintState = IntelligencePoint['status'] | 'partial' | 'mixed'

export function fingerprintState(item: FingerprintCounts, fallback: FingerprintState): FingerprintState {
  const counts = coverageOf(item)
  if ((counts && !counts.valid) || (item.unavailable && !item.passed && !item.failed)) return 'red'
  if (item.detail === 'mixed' || (counts?.passed && counts.failed)) return 'mixed'
  if (item.detail === 'partial' || (counts?.valid && counts.unavailable) || item.unavailable) return 'partial'
  return fallback
}

export function latestFingerprint(uptime: IntelligenceUptime | undefined, now: number, points = uptime?.points ?? []) {
  let at = Date.parse(uptime?.checked_at ?? '')
  const hasTimestamp = Number.isFinite(at)
  let latest: IntelligencePoint | undefined
  for (const point of points) {
    const time = Date.parse(point.checked_at)
    if (hasTimestamp ? time === at : Number.isFinite(time) && (!Number.isFinite(at) || time > at)) {
      latest = point
      at = time
    }
  }
  const detail = uptime?.detail ?? latest?.detail
  const counts = uptime?.expected != null ? uptime : latest
  const expired = uptime?.status === 'stale' || now - at > Math.max(3 * minuteMs, (uptime?.interval_seconds ?? 60) * 2000)
  let status: FingerprintState = 'unknown'
  if (Number.isFinite(at)) {
    // Legacy account history omitted inconclusive points. Do not let the
    // previous valid point override an explicit error on that response.
    const actual = hasTimestamp || uptime?.status === 'red' ? uptime?.status : latest?.status
    status = expired ? 'stale' : fingerprintState({ ...counts, detail }, actual ?? 'unknown')
  }
  return { at: Number.isFinite(at) ? at : undefined, status, detail, counts: coverageOf(counts) }
}

export const fingerprintColors: Record<FingerprintState, string> = {
  green: 'bg-emerald-500 dark:bg-emerald-400',
  yellow: 'bg-amber-400',
  mixed: 'bg-amber-400 ring-1 ring-inset ring-amber-700/50',
  partial: 'bg-sky-400 dark:bg-sky-500',
  red: 'bg-slate-400 dark:bg-slate-500',
  stale: 'bg-gray-200 dark:bg-dark-600',
  unknown: 'bg-gray-200 dark:bg-dark-600',
}
