import { createSharedComposable, useTimestamp } from '@vueuse/core'
import type { FingerprintCounts, IntelligencePoint, IntelligenceUptime, MonitorMatrixRow } from '@/api/channelMonitorV2'
import { minuteMs } from './passiveTimeline'

// One clock for all rows. A failed refresh must not keep a previous match green indefinitely.
export const useFingerprintClock = createSharedComposable(() => useTimestamp({ interval: 15_000 }))

export function fingerprintModels(row: MonitorMatrixRow) {
  // Scope the 6.3 preference to public cards. Account rows keep every configured model.
  const models = row.intelligence_models?.length ? row.intelligence_models : [row.intelligence]
  const preferred = models.find(view => view?.model === 'gpt-6.3-astra')
  return preferred ? [preferred] : models
}

// Never interpolate a raw diagnostic, model prediction, or provider message in the public UI.
const reasonKeys: Record<string, string> = {
  no_members: 'noMembers', missing: 'missing',
  timeout: 'timeout', queue_timeout: 'queueTimeout', timeout_or_read_error: 'readError', network_error: 'readError',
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

export type FingerprintState = IntelligencePoint['status']

// A match wins in both current observations and older mixed/partial summaries.
// Preserve technical failures for their explanatory text, but use the same yellow as mismatches.
export function fingerprintState(item: FingerprintCounts, fallback: FingerprintState): FingerprintState {
  if ((item.passed ?? 0) > 0) return 'green'
  if ((item.failed ?? 0) > 0) return 'yellow'
  if (item.unavailable || item.expected) return 'red'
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
  const counts = uptime?.expected != null || uptime?.passed || uptime?.failed || uptime?.unavailable
    ? uptime
    : hasTimestamp || uptime?.status !== 'red' ? latest : undefined
  const expired = uptime?.status === 'stale' || now - at > Math.max(3 * minuteMs, (uptime?.interval_seconds ?? 60) * 2000)
  let status: FingerprintState = 'unknown'
  if (Number.isFinite(at)) {
    // Legacy account history omitted inconclusive points. Do not let the
    // previous valid point override an explicit error on that response.
    const actual = hasTimestamp || uptime?.status === 'red' ? uptime?.status : latest?.status
    status = expired ? 'stale' : fingerprintState(counts ?? {}, actual ?? 'unknown')
  }
  return { at: Number.isFinite(at) ? at : undefined, status, detail }
}

export const fingerprintColors: Record<FingerprintState, string> = {
  green: 'bg-emerald-500 dark:bg-emerald-400',
  yellow: 'bg-amber-400',
  red: 'bg-amber-400',
  stale: 'bg-gray-200 dark:bg-dark-600',
  unknown: 'bg-gray-200 dark:bg-dark-600',
}
