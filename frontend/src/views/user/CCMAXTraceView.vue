<template>
  <AppLayout>
    <div class="space-y-4">
      <nav class="flex flex-wrap gap-2" aria-label="溯源子页面">
        <button v-for="tab in tabs" :key="tab.key" type="button" class="btn" :class="active === tab.key ? 'btn-primary' : 'btn-secondary'" :aria-pressed="active === tab.key" @click="select(tab.key)">{{ tab.label }}</button>
      </nav>
      <TablePageLayout v-if="active === 'accounts'" class="ccmax-accounts-layout">
        <template #filters>
          <form class="flex flex-wrap items-center justify-between gap-3" @submit.prevent="search">
            <div class="flex min-w-0 flex-wrap items-center gap-3">
              <label class="relative block min-w-0">
                <span class="sr-only">搜索账号 ID</span>
                <Icon name="search" size="sm" class="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-gray-400" />
                <input v-model.trim="account" type="search" class="input w-48 pl-9" placeholder="例如 #123">
              </label>
              <Select class="w-40" :model-value="status" :options="statusOptions" aria-label="账号状态" @update:model-value="changeStatus" />
              <span class="rounded-full bg-gray-100 px-2.5 py-1 text-xs font-medium text-gray-600 dark:bg-dark-700 dark:text-gray-300">只读</span>
            </div>
            <button type="submit" class="btn btn-secondary" :disabled="loading">
              <Icon name="refresh" size="sm" :class="{ 'animate-spin': loading }" />
              刷新列表
            </button>
          </form>
          <p v-if="syncNote" class="mt-3 text-sm text-gray-500" role="status">{{ syncNote }}</p>
          <p v-if="error" class="mt-3 text-sm text-red-600" role="alert">{{ error }}</p>
        </template>
        <template #table>
          <div class="flex flex-wrap items-center justify-between gap-2 bg-primary-50 px-4 py-3 text-sm font-medium text-primary-700 dark:bg-primary-900/25 dark:text-primary-300">
            <span>账号列表 · 共 {{ total }} 个</span>
            <span>正常优先 · 同状态 ID 倒序</span>
          </div>
          <DataTable
            :columns="accountColumns"
            :data="accounts"
            :loading="loading"
            row-key="no"
            :selectable="false"
            :clickable-rows="false"
            :sticky-actions-column="false"
            :expandable-actions="false"
          >
            <template #cell-name="{ row }">
              <button type="button" data-test="ccmax-account-details-trigger" aria-haspopup="dialog"
                :aria-label="`查看账号 ${row.no} 详情`"
                class="min-h-11 rounded px-1 text-left font-medium text-primary-700 hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary-500 dark:text-primary-300"
                @click.stop="openAccountDetails(row)">账号 {{ row.no }}</button>
            </template>
            <template #cell-no="{ value }">
              <span class="font-mono text-xs text-gray-500 dark:text-gray-400">#{{ value }}</span>
            </template>
            <template #cell-platform_type="{ row }">
              <PlatformTypeBadge v-if="row.platform" :platform="row.platform" :type="row.type" :plan-type="row.plan" />
              <span v-else class="text-gray-400">—</span>
            </template>
            <template #cell-status="{ value }">
              <AccountStatusIndicator :read-only-status="{ label: statuses[value] ?? '未知', tone: statusTones[value] ?? 'neutral' }" />
            </template>
            <template #cell-schedulable="{ row }">
              <Toggle v-if="typeof row.enabled === 'boolean'" read-only :model-value="row.enabled"
                :label="row.enabled ? '调度已启用（只读）' : '调度已关闭（只读）'" />
              <span v-else class="text-gray-400">—</span>
            </template>
            <template #cell-usage="{ row }">
              <div v-if="hasUsage(row)" class="min-w-36 space-y-1">
                <template v-for="window in usageWindows" :key="window.key">
                  <UsageProgressBar
                    v-if="typeof row[window.key] === 'number'"
                    :label="window.label"
                    :color="window.color"
                    :utilization="row[window.key] * 100"
                    :resets-at="row[window.reset]"
                  />
                </template>
              </div>
              <span v-else class="text-gray-400">—</span>
            </template>
            <template #cell-created_at="{ value }">
              <span class="whitespace-nowrap text-gray-500 dark:text-gray-400">
                {{ value ? formatDate(value) : '—' }}
              </span>
            </template>
            <template #empty>{{ error ? '账号列表读取失败' : '暂无匹配账号' }}</template>
          </DataTable>
        </template>
        <template #pagination>
          <div v-if="total > 0" :inert="loading">
            <Pagination :page="page" :total="total" :page-size="size" :show-page-size-selector="false" @update:page="goToAccountPage" />
          </div>
        </template>
      </TablePageLayout>
      <template v-else>
        <form v-if="active === 'lookup'" class="card space-y-4 p-5" @submit.prevent="search">
          <div class="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
            <label v-for="field in fields" :key="field.key" class="block text-sm">
              {{ field.label }}
              <input v-model="filters[field.key]" :type="field.type" :step="field.type === 'datetime-local' ? 1 : undefined" :min="field.type === 'number' ? 0 : undefined" :placeholder="field.placeholder" class="input mt-1 w-full">
            </label>
            <fieldset v-for="range in ranges" :key="range.key" class="min-w-0 text-sm">
              <legend>{{ range.label }}</legend>
              <div class="mt-1 grid grid-cols-2 gap-2">
                <input v-model="filters[range.key + '_min']" type="number" min="0" aria-label="最小值" placeholder="最小值" class="input min-w-0">
                <input v-model="filters[range.key + '_max']" type="number" min="0" aria-label="最大值" placeholder="最大值" class="input min-w-0">
              </div>
            </fieldset>
          </div>
          <div class="flex flex-wrap items-center justify-between gap-3">
            <span class="text-sm text-gray-500">查询本地已同步记录，最多保留 36 小时。时间按北京时间，缓存区间包含边界。</span>
            <div class="flex gap-2"><button type="button" class="btn btn-secondary" @click="reset">重置</button><button class="btn btn-primary" :disabled="loading">查询记录</button></div>
          </div>
        </form>
        <div v-else class="flex items-center justify-between gap-3">
          <p class="text-sm text-gray-500">数据源最近 2 小时的记录 · {{ page === 1 ? '第一页每 5 秒自动刷新' : '翻页时暂停自动刷新' }}</p>
          <button class="btn btn-secondary" :disabled="loading" @click="search">刷新</button>
        </div>
        <p v-if="syncNote" class="text-sm text-gray-500" role="status">{{ syncNote }}</p>
        <p v-if="error" class="text-sm text-red-600" role="alert">{{ error }}</p>
        <div class="card overflow-x-auto">
          <table class="min-w-full divide-y divide-gray-200 text-left text-sm dark:divide-gray-700">
            <thead class="bg-gray-50 dark:bg-dark-800">
              <tr><th v-for="heading in headings" :key="heading" scope="col" class="whitespace-nowrap px-4 py-3 font-medium">{{ heading }}</th></tr>
            </thead>
            <tbody class="divide-y divide-gray-100 dark:divide-gray-700">
              <tr v-if="loading || !items.length"><td :colspan="headings.length" class="px-4 py-10 text-center text-gray-500">{{ loading ? '正在读取…' : '暂无匹配结果' }}</td></tr>
              <template v-else>
                <tr v-for="(row, index) in records" :key="row.request_id + index" class="hover:bg-gray-50 dark:hover:bg-dark-800">
                  <td class="px-4 py-4"><div>{{ formatDate(row.req_time) }}</div><div class="mt-1 break-all font-mono text-xs text-gray-500">{{ row.request_id }}</div></td>
                  <td class="px-4 py-4">#{{ row.account_no }}</td><td class="px-4 py-4">{{ row.model || '—' }}</td>
                  <td class="whitespace-nowrap px-4 py-4">{{ num(row.input) }} / {{ num(row.output) }}</td>
                  <td class="whitespace-nowrap px-4 py-4">{{ num(row.cache_create) }} / {{ num(row.cache_read) }}</td>
                </tr>
              </template>
            </tbody>
          </table>
        </div>
        <div class="flex flex-wrap items-center justify-end gap-3 text-sm">
          <span>共 {{ total }} 条 · 第 {{ page }} / {{ pages }} 页</span>
          <button class="btn btn-secondary" :disabled="loading || page <= 1" @click="move(-1)">上一页</button>
          <button class="btn btn-secondary" :disabled="loading || page >= pages" @click="move(1)">下一页</button>
        </div>
      </template>
    </div>
    <CCMAXAccountDetailDialog :account="selectedAccount" :sampled-at="selectedSampledAt" @close="selectedAccount = null" />
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import TablePageLayout from '@/components/layout/TablePageLayout.vue'
import DataTable from '@/components/common/DataTable.vue'
import Pagination from '@/components/common/Pagination.vue'
import Select from '@/components/common/Select.vue'
import type { Column } from '@/components/common/types'
import Icon from '@/components/icons/Icon.vue'
import PlatformTypeBadge from '@/components/common/PlatformTypeBadge.vue'
import AccountStatusIndicator from '@/components/account/AccountStatusIndicator.vue'
import UsageProgressBar from '@/components/account/UsageProgressBar.vue'
import Toggle from '@/components/common/Toggle.vue'
import CCMAXAccountDetailDialog from '@/components/account/CCMAXAccountDetailDialog.vue'
import type { CCMAXTraceAccount as AccountRow } from '@/types/ccmaxTrace'
import api from '@/api/client'

type Tab = 'accounts' | 'recent' | 'lookup'
type RecordRow = { request_id: string; account_no: number; req_time: string; model: string; input: number; output: number; cache_create: number; cache_read: number }
const usageWindows = [
  { key: 'usage_5h', label: '5h', reset: 'reset_5h_at', color: 'emerald' },
  { key: 'usage_7d', label: '7d', reset: 'reset_7d_at', color: 'emerald' },
  { key: 'fable_usage', label: 'F', reset: 'reset_fable_at', color: 'amber' }
] as const
const hasUsage = (row: AccountRow) => usageWindows.some(window => typeof row[window.key] === 'number')
const accountColumns: Column[] = [
  { key: 'name', label: '名称', class: 'min-w-48' },
  { key: 'no', label: '账号 ID' },
  { key: 'platform_type', label: '平台/类型', class: 'min-w-36' },
  { key: 'status', label: '状态' },
  { key: 'schedulable', label: '调度' },
  { key: 'usage', label: '用量窗口', class: 'min-w-48' },
  { key: 'created_at', label: '创建时间' }
]
const tabs: { key: Tab; label: string }[] = [{ key:'accounts',label:'账号列表' },{ key:'recent',label:'最近记录' },{ key:'lookup',label:'请求查询' }]
const statuses: Record<string,string> = { active:'正常', paused:'自动暂停', off:'已关调度', failed:'已失效', unknown:'未知' }
const statusOptions = [{ value: '', label: '全部状态' }, ...Object.entries(statuses).map(([value, label]) => ({ value, label }))]
const statusTones: Record<string, 'success' | 'warning' | 'danger' | 'neutral'> = {
  active: 'success', paused: 'warning', failed: 'danger', off: 'neutral'
}
const fields = [
  { key:'request_id',label:'请求编号',type:'text',placeholder:'输入完整编号' },
  { key:'time',label:'精确时间（到秒）',type:'datetime-local' },
  { key:'start',label:'开始时间',type:'datetime-local' },
  { key:'end',label:'结束时间',type:'datetime-local' },
  { key:'model',label:'模型',type:'text',placeholder:'如 sonnet、opus 或完整模型名' },
  { key:'input',label:'输入 Token',type:'number',placeholder:'精确值，留空不限' },
  { key:'output',label:'输出 Token',type:'number',placeholder:'精确值，留空不限' },
]
const ranges = [{ key:'write',label:'缓存写入 Token' },{ key:'read',label:'缓存读取 Token' }]
const route = useRoute(), router = useRouter()
const active = ref<Tab>(tabs.find(t => t.key === route.query.tab)?.key ?? 'accounts')
const account = ref(''), status = ref(''), filters = reactive<Record<string,string | number>>({})
type SyncStatus = {
  state: 'pending' | 'syncing' | 'ready' | 'stale'; synced_at: string | null
  realtime?: boolean; latest_polled_at?: string; latest_record_at?: string
  history_synced_at?: string; history_state?: 'pending' | 'syncing' | 'ready' | 'stale'
  accounts_synced_at?: string
}
const items = ref<(AccountRow | RecordRow)[]>([]), loading = ref(false), error = ref('')
const sync = ref<SyncStatus>()
const selectedAccount = ref<AccountRow | null>(null)
const selectedSampledAt = ref<string>()
function openAccountDetails(row: AccountRow) {
  selectedAccount.value = { ...row }
  selectedSampledAt.value = sync.value?.accounts_synced_at
}
const refreshing = ref(false)
const page = ref(1), total = ref(0), size = 30
const pages = computed(() => Math.max(1, Math.ceil(total.value / size)))
const accounts = computed(() => items.value as AccountRow[])
const records = computed(() => items.value as RecordRow[])
const headings = ['时间 / 请求编号','账号','模型','输入 / 输出 Token','缓存写 / 读 Token']
const formatter = new Intl.DateTimeFormat('zh-CN', {timeZone:'Asia/Shanghai',year:'numeric',month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit',second:'2-digit',hourCycle:'h23'})
const formatDate = (s:string) => formatter.format(new Date(s))
const syncNote = computed(() => {
  if (!sync.value) return ''
  if (sync.value.realtime) {
    const live = sync.value.latest_polled_at ? formatDate(sync.value.latest_polled_at) : '等待首次同步'
    const latest = sync.value.latest_record_at ? '；最新记录时间：' + formatDate(sync.value.latest_record_at) : ''
    const status = sync.value.state === 'stale' ? '最新记录同步暂有延迟，保留已入库结果。' : ''
    const history = sync.value.history_synced_at ?? sync.value.synced_at
    const historyNote = sync.value.history_state === 'ready' ? '历史扫描已完成' : sync.value.history_state === 'stale' ? '历史补齐重试中' : '历史记录后台补齐中'
    return status + '最新记录同步：' + live + latest + '。' + historyNote + (history ? '（上次完成：' + formatDate(history) + '）' : '') + '。'
  }
  const { state, synced_at } = sync.value
  const last = synced_at ? '上次完整同步：' + formatDate(synced_at) : '尚未完成首次同步'
  if (state === 'pending') return '等待后台首次同步。'
  if (state === 'syncing') return '后台正在同步，当前显示已入库记录。' + last + '。'
  if (state === 'stale') return '后台同步暂未完成，当前显示已有记录。' + last + '。'
  return last
})
const num = (n:number) => n.toLocaleString('zh-CN')
let sequence = 0
let disposed = false
let refreshTimer: ReturnType<typeof setInterval> | undefined
let applied: Record<string, unknown> = {}
async function load(quiet = false) {
  if (disposed || (quiet && (loading.value || refreshing.value))) return
  const current = ++sequence
  loading.value = !quiet
  refreshing.value = quiet
  if (!quiet) {
    error.value = ''
    items.value = []
  }
  try {
    const { data } = await api.get('/ccmax-trace/' + active.value, {params: {...applied,page:page.value,page_size:size}})
    if (disposed || current !== sequence) return
    if (page.value > Math.max(1, Math.ceil(data.total / size))) {
      page.value = Math.max(1, Math.ceil(data.total / size))
      return await load()
    }
    error.value = ''
    items.value = data.items
    total.value = data.total
    sync.value = data.sync
  } catch (e) {
    if (current === sequence) {
      error.value = (e as { message?: string })?.message || '读取溯源数据失败'
      if (!quiet) { total.value = 0; sync.value = undefined }
    }
  } finally { if (current === sequence) { loading.value = false; refreshing.value = false } }
}
function search() {
  page.value = 1
  applied = active.value === 'accounts' ? { account:account.value,status:status.value } : active.value === 'lookup' ? {...filters} : {}
  void load()
}
function reset() { for (const key of Object.keys(filters)) delete filters[key]; search() }
function changeStatus(value: string | number | boolean | null | undefined) {
  status.value = typeof value === 'string' ? value : ''
  search()
}
function goToAccountPage(nextPage: number) {
  if (!loading.value && active.value === 'accounts' && nextPage !== page.value && nextPage >= 1 && nextPage <= pages.value) {
    page.value = nextPage
    void load()
  }
}
function move(offset:number) { page.value += offset; void load() }
function select(tab:Tab) { active.value = tab; void router.replace({query:{tab}}); search() }
function refreshRecent() {
  if (!disposed && document.visibilityState === 'visible' && active.value === 'recent' && page.value === 1) {
    void load(true)
  }
}
onMounted(() => {
  search()
  refreshTimer = setInterval(refreshRecent, 5000)
  document.addEventListener('visibilitychange', refreshRecent)
})
onBeforeUnmount(() => {
  disposed = true
  sequence++
  clearInterval(refreshTimer)
  document.removeEventListener('visibilitychange', refreshRecent)
})
</script>

<style scoped>
.ccmax-accounts-layout {
  height: auto;
}

@media (min-width: 1024px) {
  .ccmax-accounts-layout {
    /* The trace tabs sit above the shared layout rather than in its filter slot. */
    height: max(20rem, calc(100vh - 64px - 4rem - 3.5rem));
  }
}
</style>
