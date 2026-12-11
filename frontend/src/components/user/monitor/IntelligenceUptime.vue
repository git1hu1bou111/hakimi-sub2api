<template>
  <section :class="compact ? 'min-w-[160px] max-w-[240px]' : 'mt-4 border-t border-gray-200/70 pt-3 dark:border-dark-700/60'" :aria-label="t('channelMonitorV3.intelligence.title')">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <span class="text-xs font-semibold text-gray-700 dark:text-gray-200">{{ t('channelMonitorV3.intelligence.title') }}</span>
      <span class="inline-flex items-center gap-1.5 text-xs font-medium text-gray-600 dark:text-gray-300" role="status">
        <i class="h-2 w-2 rounded-full" :class="color(status)" aria-hidden="true" />
        {{ label(status) }}
      </span>
    </div>
    <div v-if="!compact" class="mt-1 text-[10px] text-gray-500 dark:text-gray-400">
      <template v-if="uptime">{{ uptime.model }} · <template v-if="uptime.reasoning_effort">{{ uptime.reasoning_effort }} · </template> </template>
      <template v-if="uptime?.source === 'account'">{{ t('channelMonitorV3.intelligence.accountSource', { minutes: Math.round(uptime.interval_seconds / 60) }) }} · </template>
      {{ t('channelMonitorV3.intelligence.window', { count: groupMinutes }) }}
    </div>
    <div v-if="bars.length" class="mt-2 grid h-5" :class="bars.length > 30 ? 'gap-px' : 'gap-[3px]'" :style="{ gridTemplateColumns: `repeat(${bars.length}, minmax(0, 1fr))` }">
      <span v-for="(bar, index) in bars" :key="bar.at"
        class="min-w-0 rounded-sm outline-offset-2 focus-visible:outline focus-visible:outline-2 focus-visible:outline-primary-500"
        :class="color(bar.state)" :tabindex="compact || index === focusedMinute ? 0 : -1" role="img"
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

type DisplayState = 'green' | 'yellow' | 'timeout' | 'unavailable' | 'unknown'
type Slot = { at: number; point?: IntelligencePoint }

function pointState(point?: IntelligencePoint): DisplayState {
  if (point?.status === 'green' || point?.status === 'yellow') return point.status
  if (point?.status === 'red') return point.detail === 'timeout' ? 'timeout' : 'unavailable'
  return 'unknown'
}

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
    const at = Date.parse(point.checked_at)
    const slot = result[Math.floor((at - first) / width)]
    if (slot && (!slot.point || at >= Date.parse(slot.point.checked_at))) slot.point = point
  }
  return result
})
const visible = computed(() => props.compact
  ? slots.value.filter(({ point }) => point?.status === 'green' || point?.status === 'yellow')
  : slots.value)
const status = computed<DisplayState>(() => {
  const latest = [...visible.value].reverse().find(slot => slot.point)?.point
  if (!latest || Date.now() - Date.parse(latest.checked_at) > Math.max(3 * minute, (props.uptime?.interval_seconds ?? 60) * 2000) || props.uptime?.status === 'stale') return 'unknown'
  if (props.uptime?.status === 'red' && (props.compact || latest.status !== 'red')) return 'unknown'
  return pointState(latest)
})
const formatDate = computed(() => new Intl.DateTimeFormat(locale.value || undefined, {
  month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit',
}))
const bars = computed(() => visible.value.map(({ at, point }) => {
  const state = pointState(point)
  const desc = point ? label(state) : t('channelMonitorV3.intelligence.noRecord')
  const clock = formatDate.value.format(at)
  const duration = point && point.latency_ms > 0 ? ` · ${(point.latency_ms / 1000).toFixed(1)}s` : ''
  return { at, state, title: `${clock} · ${desc}${duration}` }
}))
function navigateMinutes(event: KeyboardEvent) {
  if (props.compact || !(event.currentTarget instanceof HTMLElement)) return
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
function color(value: DisplayState) {
  if (value === 'green') return 'bg-emerald-500 dark:bg-emerald-400'
  if (value === 'yellow') return 'bg-amber-400'
  if (value === 'timeout' || value === 'unavailable') return 'bg-slate-400 dark:bg-slate-500'
  return 'bg-gray-200 dark:bg-dark-600'
}
function label(value: DisplayState) {
  return t(`channelMonitorV3.intelligence.${!props.compact && value === 'yellow' ? 'groupYellow' : value}`)
}
function time(value: string) {
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? '-' : new Intl.DateTimeFormat(locale.value || undefined, { hour: '2-digit', minute: '2-digit' }).format(date)
}
</script>
