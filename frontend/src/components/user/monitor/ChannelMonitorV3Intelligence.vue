<template>
  <section class="mt-4 border-t border-gray-200/70 pt-3 dark:border-dark-700/60" :aria-label="t('channelMonitorV3.intelligence.title')">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <span class="text-xs font-semibold text-gray-700 dark:text-gray-200">{{ t('channelMonitorV3.intelligence.title') }}</span>
      <span class="inline-flex items-center gap-1.5 text-xs font-medium text-gray-600 dark:text-gray-300" role="status">
        <i v-if="colors[latest.status]" class="h-2 w-2 rounded-full" :class="colors[latest.status]" aria-hidden="true" />
        {{ t(statusLabel) }}
      </span>
    </div>
    <p class="mt-1 text-[10px] text-gray-500 dark:text-gray-400">
      <template v-if="uptime">{{ uptime.model }} · <template v-if="uptime.reasoning_effort">{{ uptime.reasoning_effort }} · </template> </template>
      <template v-if="uptime?.source === 'account'">{{ t('channelMonitorV3.intelligence.accountSource', { minutes: Math.round(uptime.interval_seconds / 60) }) }} · </template>
      {{ slotDuration }}
    </p>
    <div class="v3-timeline-bars mt-2">
      <span v-for="(bar, index) in bars" :key="bar.start" role="img"
        class="v3-bar-slot rounded-[3px] outline-offset-2 focus-visible:outline focus-visible:outline-2 focus-visible:outline-primary-500"
        :class="colors[bar.status]"
        :tabindex="index === Math.min(focusedIndex, bars.length - 1) ? 0 : -1"
        :aria-label="bar.title" :title="bar.title"
        @focus="focusedIndex = index" @keydown="navigate($event)" />
    </div>
    <div class="mt-1.5 flex flex-wrap justify-between gap-x-2 text-[10px] text-gray-500 dark:text-gray-400">
      <span>{{ t('channelMonitorV3.intelligence.answerLegend') }}</span>
      <time v-if="latest.at !== undefined" :datetime="new Date(latest.at).toISOString()">
        {{ t('channelMonitorV3.intelligence.lastCheck', { time: dateTime.format(latest.at) }) }}
      </time>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import type { IntelligenceStatus, IntelligenceUptime } from '@/api/channelMonitorV2'
import { minuteMs, type PassiveTimelineWindow } from './passiveTimeline'

const props = defineProps<{ uptime?: IntelligenceUptime; window: PassiveTimelineWindow }>()
const { t, locale } = useI18n()
const focusedIndex = ref(Infinity)
const colors: Partial<Record<IntelligenceStatus, string>> = {
  green: 'bg-emerald-500 dark:bg-emerald-400',
  yellow: 'bg-amber-400',
}
const labels = {
  green: 'channelMonitorV3.intelligence.correct',
  yellow: 'channelMonitorV3.intelligence.incorrect',
  red: 'channelMonitorV3.intelligence.unavailable',
  unknown: 'channelMonitorV3.intelligence.unknown',
  stale: 'channelMonitorV3.intelligence.stale',
}
const dateTime = computed(() => new Intl.DateTimeFormat(locale.value || undefined, {
  month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit',
}))
const slotDuration = computed(() => {
  const minutes = props.window.step / minuteMs
  if (minutes < 60) return t('channelMonitorV3.intelligence.minutesPerSlot', { count: minutes })
  if (minutes < 1440) return t('channelMonitorV3.intelligence.hoursPerSlot', { count: minutes / 60 })
  return t('channelMonitorV3.intelligence.daysPerSlot', { count: minutes / 1440 })
})

const latest = computed<{ at?: number; status: IntelligenceStatus }>(() => {
  const uptime = props.uptime
  let at = Date.parse(uptime?.checked_at ?? '')
  let status = uptime?.status ?? 'unknown'
  // Older servers may only provide the minute points. Keep the timestamp of
  // the actual latest check, including an inconclusive one.
  if (!Number.isFinite(at)) {
    at = -Infinity
    for (const point of uptime?.points ?? []) {
      const time = Date.parse(point.checked_at)
      if (time > at) {
        at = time
        status = point.status
      }
    }
  }
  if (!Number.isFinite(at)) return { status: 'unknown' }
  return { at, status: uptime?.status === 'stale' || Date.now() - at > Math.max(3 * minuteMs, (uptime?.interval_seconds ?? 60) * 2000) ? 'stale' : status }
})

const statusLabel = computed(() => {
  const { at, status } = latest.value
  if (status === 'red' && props.uptime?.points.some(p =>
    p.status === 'red' && p.detail === 'timeout' && Date.parse(p.checked_at) === at,
  )) return 'channelMonitorV3.intelligence.timeout'
  return labels[status]
})

type AnswerState = 'green' | 'yellow' | 'unknown'

const bars = computed(() => {
  const { start, step, length } = props.window
  const uptime = props.uptime
  const answers = new Map<number, { status: AnswerState; counts?: string }>()
  if (uptime?.answer_buckets !== undefined) {
    for (const bucket of uptime.answer_buckets) {
      const time = Date.parse(bucket.bucket_start)
      if (bucket.failed > 0 || bucket.passed > 0) {
        answers.set(time, {
          status: bucket.failed > 0 ? 'yellow' : 'green',
          counts: t('channelMonitorV3.intelligence.answerCounts', { passed: bucket.passed, failed: bucket.failed }),
        })
      }
    }
  } else if (uptime && (uptime.bucket_seconds ?? 60) === 60) {
    // An older response covers only recent minutes. Keep every other slot blank.
    for (const point of uptime.points) {
      if (point.status !== 'green' && point.status !== 'yellow') continue
      const time = Date.parse(point.checked_at)
      const slot = start + Math.floor((time - start) / step) * step
      if (answers.get(slot)?.status !== 'yellow') answers.set(slot, { status: point.status })
    }
  }
  return Array.from({ length }, (_, index) => {
    const at = start + index * step
    const answer = answers.get(at)
    const status = answer?.status ?? 'unknown'
    const interval = `${dateTime.value.format(at)} – ${dateTime.value.format(at + step - 1)}`
    const outcome = answer?.counts ?? t(status === 'unknown' ? 'channelMonitorV3.intelligence.noAnswer' : labels[status])
    return { start: at, status, title: `${interval} · ${outcome}` }
  })
})

function navigate(event: KeyboardEvent) {
  const bar = event.currentTarget
  if (!(bar instanceof HTMLElement)) return
  const targets: Partial<Record<string, Element | null | undefined>> = {
    ArrowLeft: bar.previousElementSibling,
    ArrowRight: bar.nextElementSibling,
    Home: bar.parentElement?.firstElementChild,
    End: bar.parentElement?.lastElementChild,
  }
  const target = targets[event.key]
  if (target instanceof HTMLElement) {
    event.preventDefault()
    target.focus()
  }
}
</script>

<style scoped src="./timelineSlots.css"></style>
