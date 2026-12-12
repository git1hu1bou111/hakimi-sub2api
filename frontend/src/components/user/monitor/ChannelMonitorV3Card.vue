<template>
  <article class="group relative z-0 glass-card flex min-h-[286px] flex-col overflow-visible rounded-[24px] p-5 text-left hover:z-20">
    <header class="flex items-start gap-3">
      <span class="grid h-9 w-9 shrink-0 place-items-center rounded-xl ring-1 ring-black/5 dark:ring-white/10" :class="providerGradient(row.platform)">
        <ProviderIcon :provider="row.platform" :size="20" />
      </span>
      <div class="min-w-0 flex-1">
        <div class="truncate text-base font-semibold text-gray-900 dark:text-gray-100">{{ groupLabel }}</div>
        <div class="mt-1 flex min-w-0 flex-wrap items-center gap-1.5">
          <span class="rounded-md px-1.5 py-0.5 text-[10px] font-medium" :class="providerBadgeClass(row.platform)">{{ providerLabel(row.platform) }}</span>
          <span class="rounded-md bg-primary-50 px-1.5 py-0.5 font-mono text-[10px] font-medium text-primary-700 dark:bg-dark-700 dark:text-gray-300">{{ t('channelMonitorV3.userRate') }} {{ formattedUserRate }}</span>
        </div>
      </div>
      <span class="shrink-0 rounded-full px-2.5 py-1 text-xs font-semibold" :class="statusClass" :title="t('channelMonitorV3.healthHint')">{{ statusText }}</span>
    </header>

    <div class="mt-5 grid grid-cols-2 gap-2">
      <div class="rounded-2xl border border-slate-200/80 bg-slate-50/85 p-3 dark:border-dark-700/50 dark:bg-dark-900/40">
        <div class="text-[10px] font-semibold uppercase tracking-wider text-gray-400">{{ t('channelMonitorV3.cacheRate') }}</div>
        <div class="mt-1.5 font-mono text-lg font-bold tabular-nums text-gray-900 dark:text-gray-100">{{ cacheRate }}</div>
      </div>
      <div class="rounded-2xl border border-slate-200/80 bg-slate-50/85 p-3 dark:border-dark-700/50 dark:bg-dark-900/40">
        <div class="text-[10px] font-semibold uppercase tracking-wider text-gray-400">{{ t('channelMonitorV3.successRate') }}</div>
        <div class="mt-1.5 font-mono text-lg font-bold tabular-nums" :class="availabilityClass">{{ successRate }}</div>
      </div>
      <div class="rounded-2xl border border-slate-200/80 bg-slate-50/85 p-3 dark:border-dark-700/50 dark:bg-dark-900/40" :title="t('channelMonitorV3.avgTtftHint')">
        <div class="text-[10px] font-semibold uppercase tracking-wider text-gray-400">{{ t('channelMonitorV3.avgTtft') }}</div>
        <div class="mt-1.5 font-mono text-lg font-bold tabular-nums text-gray-900 dark:text-gray-100">{{ formatStreamingAvgTtft(speedBucket?.metrics.streaming_avg_ttft_ms) }}</div>
      </div>
      <div class="rounded-2xl border border-slate-200/80 bg-slate-50/85 p-3 dark:border-dark-700/50 dark:bg-dark-900/40" :title="t('channelMonitorV3.typicalTpsHint')">
        <div class="text-[10px] font-semibold uppercase tracking-wider text-gray-400">{{ t('channelMonitorV3.typicalTps') }}</div>
        <div class="mt-1.5 font-mono text-lg font-bold tabular-nums text-gray-900 dark:text-gray-100">{{ formatStreamingOutputTps(speedBucket?.metrics.streaming_output_tps_p50) }}</div>
      </div>
    </div>

    <p v-if="rawSuccess" class="mt-2 text-[11px] text-gray-500 dark:text-gray-400" :title="t('channelMonitorV3.availabilityHint')">
      {{ t('channelMonitorV3.sampleSuccess', { value: rawSuccess }) }}
    </p>
    <p v-if="olderMetricPoint" class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('channelMonitorV3.metricsPoint', { time: olderMetricPoint }) }}</p>
    <p v-if="!timelineWindow.trailing" class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ speedBucket ? t('channelMonitorV3.speedPoint', { time: formatPoint(speedBucket) }) : t('channelMonitorV3.noSpeedPoint') }}</p>

    <ChannelMonitorV3Timeline
      class="mt-auto"
      :buckets="row.buckets"
      :countdown-seconds="countdownSeconds"
      :window="timelineWindow"
      :cache-rate-display-cap="row.cache_rate_display_cap"
    />
    <template v-if="row.platform === 'openai'">
      <ChannelMonitorV3Intelligence v-for="view in fingerprintModels(row)" :key="view?.model ?? 'pending'" :uptime="view" :window="timelineWindow" />
    </template>
  </article>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { MonitorStatus } from '@/api/admin/channelMonitor'
import type { MonitorMatrixBucket, MonitorMatrixRow } from '@/api/channelMonitorV2'
import { availabilityTextClass, cacheRateForDisplay, formatMonitorPercent, formatStreamingAvgTtft, formatStreamingOutputTps } from '@/features/channel-monitor-v2/monitorFormat'
import { providerGradient, useChannelMonitorFormat } from '@/composables/useChannelMonitorFormat'
import ProviderIcon from './ProviderIcon.vue'
import ChannelMonitorV3Timeline from './ChannelMonitorV3Timeline.vue'
import { latestPassiveBucket, minuteMs, type PassiveTimelineWindow } from './passiveTimeline'
import ChannelMonitorV3Intelligence from './ChannelMonitorV3Intelligence.vue'
import { fingerprintModels } from './fingerprintDisplay'

const props = defineProps<{
  row: MonitorMatrixRow
  countdownSeconds: number
  timelineWindow: PassiveTimelineWindow
  recentSpeedBucket?: MonitorMatrixBucket
  userRateMultiplier?: number | null
}>()
const { t, locale } = useI18n()
const { statusLabel, statusBadgeClass, providerLabel, providerBadgeClass } = useChannelMonitorFormat()

const groupLabel = computed(() => props.row.group_name || t('channelMonitorV3.unknownGroup'))
const formattedUserRate = computed(() => {
  const value = props.userRateMultiplier
  return typeof value === 'number' && Number.isFinite(value) ? `${value.toFixed(2)}x` : '-'
})
const latestBucket = computed(() => latestPassiveBucket(props.row.buckets, props.timelineWindow))
const speedBucket = computed(() => props.timelineWindow.trailing ? latestBucket.value : props.recentSpeedBucket)
function formatPoint(bucket: MonitorMatrixBucket) {
  return new Intl.DateTimeFormat(locale.value || undefined, {
    month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit',
  }).format(Date.parse(bucket.bucket_start) + 4 * minuteMs)
}
const olderMetricPoint = computed(() => {
  const { start, step, length, trailing } = props.timelineWindow
  if (!trailing || !latestBucket.value) return ''
  const time = Date.parse(latestBucket.value.bucket_start)
  if (time === start + (length - 1) * step) return ''
  return formatPoint(latestBucket.value)
})
const latestMetrics = computed(() => latestBucket.value?.metrics ?? (props.timelineWindow.trailing ? undefined : props.row.metrics))
const latestHealth = computed(() => latestBucket.value?.health ?? (props.timelineWindow.trailing ? undefined : props.row.health))
// 缓存率展示优先用「排除冷启动」的复用率（cache_rate_warm，只统计至少命中过一次缓存的请求）；
// 老数据没有该字段时回退到原始口径 cache_rate。健康分/趋势图仍用原始口径。
const cacheRate = computed(() => {
  const metrics = latestMetrics.value
  if (!metrics) return '—'
  return formatMonitorPercent(cacheRateForDisplay(metrics.cache_rate_warm || metrics.cache_rate, props.row.cache_rate_display_cap))
})
const availabilityPercent = computed(() => latestMetrics.value ? (1 - latestMetrics.value.error_rate) * 100 : null)
const rawSuccess = computed(() => {
  const rate = latestMetrics.value?.success_rate
  return typeof rate === 'number' && Number.isFinite(rate) ? formatMonitorPercent(rate) : ''
})
const successRate = computed(() => availabilityPercent.value == null ? '—' : formatMonitorPercent(availabilityPercent.value / 100))
const availabilityClass = computed(() => availabilityTextClass(availabilityPercent.value))
const monitorStatus = computed<MonitorStatus | null>(() => {
  if (latestHealth.value?.overall === 'healthy') return 'operational'
  if (latestHealth.value?.overall === 'warning') return 'degraded'
  if (latestHealth.value?.overall === 'critical') return 'failed'
  return null
})
const statusText = computed(() => monitorStatus.value ? statusLabel(monitorStatus.value) : t('channelMonitorV3.unknown'))
const statusClass = computed(() => monitorStatus.value
  ? statusBadgeClass(monitorStatus.value)
  : 'bg-gray-100 text-gray-600 dark:bg-dark-700 dark:text-gray-300')
</script>
