<template>
  <section class="mt-4 border-t border-gray-200/70 pt-3 dark:border-dark-700/60" :aria-label="t('channelMonitorV3.intelligence.title')">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <span class="text-xs font-semibold text-gray-700 dark:text-gray-200">{{ t('channelMonitorV3.intelligence.title') }}</span>
      <span class="inline-flex items-center gap-1.5 text-xs font-medium text-gray-600 dark:text-gray-300" role="status">
        <i v-if="!['red', 'unknown', 'stale'].includes(latest.status)" class="h-2 w-2 rounded-full" :class="colors[latest.status]" aria-hidden="true" />
        {{ statusLabel }}
      </span>
    </div>
    <p class="mt-1 text-[10px] text-gray-500 dark:text-gray-400">
      <template v-if="uptime">{{ uptime.model }} · <template v-if="uptime.reasoning_effort">{{ uptime.reasoning_effort }} · </template> </template>
      <template v-if="uptime?.source === 'account'">{{ t('channelMonitorV3.intelligence.accountSource', { minutes: Math.round(uptime.interval_seconds / 60) }) }} · </template>
      {{ slotDuration }}
    </p>
    <p v-if="latest.counts" class="mt-1 text-[11px] tabular-nums text-gray-600 dark:text-gray-300">
      {{ t('channelMonitorV3.intelligence.coverage', latest.counts) }}
    </p>
    <div class="v3-timeline-bars mt-2">
      <span v-for="(bar, index) in bars" :key="bar.start" role="img"
        class="v3-bar-slot rounded-[3px] outline-offset-2 focus-visible:outline focus-visible:outline-2 focus-visible:outline-primary-500"
        :class="colors[bar.status]"
        :tabindex="index === Math.min(focusedIndex, bars.length - 1) ? 0 : -1"
        :aria-label="bar.title" :title="bar.title"
        @focus="focusedIndex = index; activeIndex = index" @blur="activeIndex = null"
        @mouseenter="activeIndex = index" @mouseleave="activeIndex = null"
        @click="activeIndex = index" @keydown="navigate($event)" />
    </div>
    <p v-if="!historyAvailable" class="mt-1.5 text-[11px] text-gray-500 dark:text-gray-400">
      {{ t('channelMonitorV3.intelligence.historyUnavailable') }}
    </p>
    <div class="mt-1.5 flex flex-wrap justify-between gap-x-2 text-[10px] text-gray-500 dark:text-gray-400">
      <span>{{ activeIndex == null || !bars[activeIndex] ? t('channelMonitorV3.intelligence.answerLegend') : bars[activeIndex].title }}</span>
      <time v-if="latest.at !== undefined" :datetime="new Date(latest.at).toISOString()">
        {{ t('channelMonitorV3.intelligence.lastCheck', { time: dateTime.format(latest.at) }) }}
      </time>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import type { IntelligenceAnswerBucket, IntelligenceUptime } from '@/api/channelMonitorV2'
import {
  coverageOf, fingerprintColors as colors, fingerprintReason, fingerprintState,
  latestFingerprint, useFingerprintClock, type FingerprintState,
} from './fingerprintDisplay'
import { minuteMs, type PassiveTimelineWindow } from './passiveTimeline'

const props = defineProps<{ uptime?: IntelligenceUptime; window: PassiveTimelineWindow }>()
const { t, locale } = useI18n()
const focusedIndex = ref(Infinity)
const activeIndex = ref<number | null>(null)
const now = useFingerprintClock()
const dateTime = computed(() => new Intl.DateTimeFormat(locale.value || undefined, {
  month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit',
}))
const slotDuration = computed(() => {
  const minutes = props.window.step / minuteMs
  if (minutes < 60) return t('channelMonitorV3.intelligence.minutesPerSlot', { count: minutes })
  if (minutes < 1440) return t('channelMonitorV3.intelligence.hoursPerSlot', { count: minutes / 60 })
  return t('channelMonitorV3.intelligence.daysPerSlot', { count: minutes / 1440 })
})

const latest = computed(() => latestFingerprint(props.uptime, now.value))
const historyAvailable = computed(() => Array.isArray(props.uptime?.answer_buckets))
const statusLabel = computed(() => label(latest.value.status, latest.value.detail))

function label(state: FingerprintState, detail?: string) {
  const key = state === 'red' ? fingerprintReason(detail) :
    state === 'green' ? 'correct' : state === 'yellow' ? 'incorrect' : state
  return t(`channelMonitorV3.intelligence.${key}`)
}

const bars = computed(() => {
  const { start, step, length } = props.window
  // Completion timestamps in points may fall in the following slot. Only the server
  // knows which launch window and which members produced each aggregated answer.
  const answers = new Map<number, IntelligenceAnswerBucket>()
  for (const bucket of props.uptime?.answer_buckets ?? []) answers.set(Date.parse(bucket.bucket_start), bucket)
  return Array.from({ length }, (_, index) => {
    const at = start + index * step
    const answer = answers.get(at)
    const interval = `${dateTime.value.format(at)} – ${dateTime.value.format(at + step - 1)}`
    let status: FingerprintState = 'unknown'
    let outcome = t(historyAvailable.value ? 'channelMonitorV3.intelligence.noAnswer' : 'channelMonitorV3.intelligence.historyUnavailable')
    if (answer) {
      const counts = coverageOf(answer)
      const base = answer.failed > 0 ? 'yellow' : answer.passed > 0 ? 'green' : answer.detail ? 'red' : 'unknown'
      status = fingerprintState(answer, base)
      if (counts) {
        const reason = status === 'partial' && answer.detail && answer.detail !== 'partial' ? ' · ' + label('red', answer.detail) : ''
        outcome = label(status, answer.detail) + reason + ' · ' + t('channelMonitorV3.intelligence.coverage', counts)
      } else if (status === 'red') {
        outcome = label(status, answer.detail)
      } else if (status !== 'unknown') {
        outcome = t('channelMonitorV3.intelligence.answerCounts', { passed: answer.passed, failed: answer.failed })
      }
    }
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
