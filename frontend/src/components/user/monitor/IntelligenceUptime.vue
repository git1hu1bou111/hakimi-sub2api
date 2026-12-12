<template>
  <section :class="compact ? 'min-w-[160px] max-w-[240px]' : 'mt-4 border-t border-gray-200/70 pt-3 dark:border-dark-700/60'" :aria-label="t('channelMonitorV3.intelligence.title')">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <span class="text-xs font-semibold text-gray-700 dark:text-gray-200">{{ t('channelMonitorV3.intelligence.title') }}</span>
      <span class="inline-flex items-center gap-1.5 text-xs font-medium text-gray-600 dark:text-gray-300" role="status">
        <i class="h-2 w-2 rounded-full" :class="colors[latest.status]" aria-hidden="true" />
        {{ label(latest.status, latest.detail) }}
      </span>
    </div>
    <div v-if="!compact" class="mt-1 text-[10px] text-gray-500 dark:text-gray-400">
      <template v-if="uptime">{{ uptime.model }} · <template v-if="uptime.reasoning_effort">{{ uptime.reasoning_effort }} · </template> </template>
      <template v-if="uptime?.source === 'account'">{{ t('channelMonitorV3.intelligence.accountSource', { minutes: Math.round(uptime.interval_seconds / 60) }) }} · </template>
      {{ t('channelMonitorV3.intelligence.window', { count: groupMinutes }) }}
    </div>
    <div v-if="latest.counts" class="mt-1 text-[11px] text-gray-600 dark:text-gray-300">
      {{ t('channelMonitorV3.intelligence.coverage', latest.counts) }}
    </div>
    <div v-if="bars.length" class="mt-2 grid h-5" :class="bars.length > 30 ? 'gap-px' : 'gap-[3px]'" :style="{ gridTemplateColumns: `repeat(${bars.length}, minmax(0, 1fr))` }">
      <span v-for="(bar, index) in bars" :key="bar.at"
        class="min-w-0 rounded-sm outline-offset-2 focus-visible:outline focus-visible:outline-2 focus-visible:outline-primary-500"
        :class="colors[bar.state]" :tabindex="index === Math.min(focusedMinute, bars.length - 1) ? 0 : -1" role="img"
        @focus="focusedMinute = index" @keydown="navigateMinutes($event)"
        :title="bar.title" :aria-label="bar.title" />
    </div>
    <div v-else class="mt-2 flex h-5 items-center text-[10px] text-gray-400 dark:text-gray-500">
      {{ t('channelMonitorV3.intelligence.noData') }}
    </div>
    <div v-if="!compact" class="mt-1.5 flex justify-between gap-2 text-[10px] text-gray-500 dark:text-gray-400">
      <span>{{ t('channelMonitorV3.intelligence.groupLegend') }}</span>
      <time v-if="uptime?.checked_at" :datetime="uptime.checked_at" :title="t('channelMonitorV3.intelligence.lastCheck', { time: time(uptime.checked_at) })">{{ time(uptime.checked_at) }}</time>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import type { IntelligenceUptime, IntelligencePoint, MonitorCoverage } from '@/api/channelMonitorV2'
import {
  fingerprintColors as colors, fingerprintReason, fingerprintState, latestFingerprint,
  useFingerprintClock, type FingerprintState,
} from './fingerprintDisplay'

const props = withDefaults(defineProps<{
  uptime?: IntelligenceUptime
  coverage?: MonitorCoverage
  length?: number
  compact?: boolean
}>(), { length: 60 })
const { t, locale } = useI18n()
const groupMinutes = 60
const minute = 60_000
const focusedMinute = ref(groupMinutes - 1)

const now = useFingerprintClock()
type Slot = { at: number; point?: IntelligencePoint }

const slots = computed<Slot[]>(() => {
  const uptime = props.uptime
  const points = uptime?.points ?? []
  const count = props.compact ? uptime?.window_points ?? props.length : groupMinutes
  const start = Date.parse(uptime?.window_start ?? '')
  if (props.compact && !Number.isFinite(start)) {
    return points.slice(-count).map(point => ({ at: Date.parse(point.checked_at), point })).filter(slot => Number.isFinite(slot.at))
  }
  // Group checks always cover real minutes, independently of the passive metrics range.
  const first = Number.isFinite(start) ? start : (Math.floor(Date.now() / minute) - count + 1) * minute
  const width = props.compact ? (uptime?.bucket_seconds ?? 60) * 1000 : minute
  const result: Slot[] = Array.from({ length: count }, (_, i) => ({ at: first + i * width }))
  for (const point of points) {
    const scheduled = Date.parse(point.window_start ?? '')
    const at = scheduled > 0 ? scheduled : Date.parse(point.checked_at)
    const slot = result[Math.floor((at - first) / width)]
    if (slot && (!slot.point || Date.parse(point.checked_at) >= Date.parse(slot.point.checked_at))) slot.point = point
  }
  return result
})
const visible = computed(() => props.compact
  ? slots.value.filter(({ point }) => !!point)
  : slots.value)
const latest = computed(() => latestFingerprint(props.uptime, now.value, visible.value.flatMap(slot => slot.point ? [slot.point] : [])))
const formatDate = computed(() => new Intl.DateTimeFormat(locale.value || undefined, {
  month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit',
}))
const bars = computed(() => visible.value.map(({ at, point }) => {
  const state = point ? fingerprintState(point, point.status) : 'unknown'
  const desc = point ? label(state, point.detail) : t('channelMonitorV3.intelligence.noRecord')
  const clock = formatDate.value.format(at)
  const duration = point && point.latency_ms > 0 ? ` · ${(point.latency_ms / 1000).toFixed(1)}s` : ''
  return { at, state, title: `${clock} · ${desc}${duration}` }
}))
function navigateMinutes(event: KeyboardEvent) {
  if (!(event.currentTarget instanceof HTMLElement)) return
  const bar = event.currentTarget
  const neighbors: Partial<Record<string, Element | null>> = {
    ArrowLeft: bar.previousElementSibling,
    ArrowRight: bar.nextElementSibling,
    Home: bar.parentElement?.firstElementChild,
    End: bar.parentElement?.lastElementChild,
  }
  const target = neighbors[event.key]
  if (target instanceof HTMLElement) {
    event.preventDefault()
    target.focus()
  }
}
function label(value: FingerprintState, detail?: string) {
  const key = value === 'red' ? fingerprintReason(detail) : !props.compact && value === 'yellow' ? 'groupYellow' : value
  return t(`channelMonitorV3.intelligence.${key}`)
}
function time(value: string) {
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? '-' : new Intl.DateTimeFormat(locale.value || undefined, { hour: '2-digit', minute: '2-digit' }).format(date)
}
</script>
