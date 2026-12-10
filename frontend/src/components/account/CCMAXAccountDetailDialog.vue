<template>
  <BaseDialog :show="!!account" :title="account ? `账号 ${account.no}` : '账号详情'" width="normal"
    :close-on-click-outside="true" @close="emit('close')">
    <div v-if="account" ref="body" class="space-y-6" data-test="ccmax-account-details">
      <dl class="grid grid-cols-2 gap-x-6 gap-y-4 text-sm">
        <div><dt class="mb-1 text-xs text-gray-500">邮箱</dt><dd>已隐藏</dd></div>
        <div><dt class="mb-1 text-xs text-gray-500">状态</dt>
          <dd><AccountStatusIndicator :read-only-status="status" /></dd>
        </div>
        <div><dt class="mb-1 text-xs text-gray-500">调度</dt><dd>{{ account.enabled === true ? '可用' : account.enabled === false ? '已关闭' : '未提供' }}</dd></div>
        <div><dt class="mb-1 text-xs text-gray-500">订阅 / 接入</dt>
          <dd><PlatformTypeBadge v-if="account.platform" :platform="account.platform" :type="account.type" :plan-type="account.plan" />
            <span v-else class="text-gray-500">未提供</span></dd>
        </div>
        <div class="col-span-2"><dt class="mb-1 text-xs text-gray-500">创建时间</dt><dd>{{ formatDate(account.created_at) }}</dd></div>
      </dl>
      <section aria-label="用量窗口">
        <div class="mb-3 flex flex-wrap items-center justify-between gap-2">
          <h4 class="font-semibold text-gray-900 dark:text-white">用量窗口</h4>
          <span class="text-xs text-gray-500">采样时间 {{ formatDate(sampledAt) }}</span>
        </div>
        <div class="space-y-3">
          <div v-for="window in windows" :key="window.key" class="rounded-xl bg-gray-50 p-4 dark:bg-dark-800">
            <div class="mb-2 flex items-center justify-between gap-3 text-sm">
              <span>{{ window.label }}</span><span>{{ percentage(account[window.key]) }}</span>
            </div>
            <div class="h-1.5 overflow-hidden rounded-full bg-gray-200 dark:bg-dark-700" role="progressbar"
              :aria-label="window.label" :aria-valuemin="0" :aria-valuemax="100"
              :aria-valuenow="hasValue(account[window.key]) ? width(account[window.key]) : undefined"
              :aria-valuetext="percentage(account[window.key])">
              <div class="h-full rounded-full bg-primary-500" :style="{ width: width(account[window.key]) + '%' }" />
            </div>
            <p class="mt-2 text-xs text-gray-500">{{ remaining(account[window.reset]) }}</p>
            <p v-if="validDate(account[window.reset])" class="mt-1 text-xs text-gray-500">重置时间 {{ formatDate(account[window.reset]) }}</p>
          </div>
        </div>
      </section>
    </div>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import PlatformTypeBadge from '@/components/common/PlatformTypeBadge.vue'
import AccountStatusIndicator from '@/components/account/AccountStatusIndicator.vue'
import type { CCMAXTraceAccount } from '@/types/ccmaxTrace'

const props = defineProps<{ account: CCMAXTraceAccount | null; sampledAt?: string }>()
const emit = defineEmits<{ (e: 'close'): void }>()
const body = ref<HTMLElement>()
const now = ref(Date.now())
let timer: ReturnType<typeof setInterval> | undefined
const windows = [
  { key: 'usage_5h', reset: 'reset_5h_at', label: '5 小时' },
  { key: 'usage_7d', reset: 'reset_7d_at', label: '7 天总量' },
  { key: 'fable_usage', reset: 'reset_fable_at', label: 'Fable 7 天' }
] as const
const status = computed(() => {
  const values: Record<string, {label: string; tone: 'success' | 'warning' | 'danger' | 'neutral'}> = {
    active: {label: '正常', tone: 'success'}, paused: {label: '自动暂停', tone: 'warning'},
    failed: {label: '已失效', tone: 'danger'}, off: {label: '已关调度', tone: 'neutral'}
  }
  return values[props.account?.status ?? ''] ?? {label: '未知', tone: 'neutral' as const}
})
const formatter = new Intl.DateTimeFormat('zh-CN', { timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23' })
const validDate = (s?: string) => !!s && Number.isFinite(Date.parse(s))
const formatDate = (s?: string) => validDate(s) ? formatter.format(new Date(s!)) : '未提供'
const hasValue = (v: number | null) => typeof v === 'number' && Number.isFinite(v) && v >= 0
const width = (v: number | null) => hasValue(v) ? Math.min(100, Math.max(0, v! * 100)) : 0
const percentage = (v: number | null) => hasValue(v) ? `${Number((v! * 100).toFixed(1))}%` : '未提供'
function remaining(s?: string) {
  if (!validDate(s)) return '重置时间未提供'
  const minutes = Math.ceil((Date.parse(s!) - now.value) / 60000)
  if (minutes <= 0) return '已到重置时间，等待下次采样'
  const days = Math.floor(minutes / 1440), hours = Math.floor(minutes % 1440 / 60), mins = minutes % 60
  return `${days ? `${days}天 ` : ''}${hours ? `${hours}小时 ` : ''}${mins ? `${mins}分钟` : ''}后重置`
}
// The only interactive control is the shared dialog's close button. Keep Tab
// inside this dialog without changing focus behavior of unrelated BaseDialogs.
function containFocus(event: KeyboardEvent) {
  if (!props.account || event.key !== 'Tab') return
  const dialog = body.value?.closest('[role="dialog"]')
  if (dialog?.contains(event.target as Node)) {
    event.preventDefault()
    dialog.querySelector<HTMLButtonElement>('button')?.focus()
  }
}
watch(() => !!props.account, open => {
  clearInterval(timer)
  now.value = Date.now()
  if (open) timer = setInterval(() => { now.value = Date.now() }, 30000)
}, { immediate: true })
onMounted(() => document.addEventListener('keydown', containFocus))
onBeforeUnmount(() => { clearInterval(timer); document.removeEventListener('keydown', containFocus) })
</script>
