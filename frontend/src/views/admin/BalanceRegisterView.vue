<template>
  <AppLayout>
    <div class="roster">
      <UserManagementTabs />
      <header class="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 class="text-2xl font-semibold tracking-tight">{{ label('title') }}</h2>
          <div v-if="data" class="mt-1 flex flex-wrap items-baseline gap-x-2 gap-y-1">
            <p class="text-sm text-gray-500 dark:text-dark-300">{{ label('rule', { threshold: money(threshold) }) }}</p>
            <button type="button" class="text-action" aria-controls="balance-threshold-form" :aria-expanded="editingThreshold"
              :disabled="saving" @click="editThreshold">{{ label('editThreshold') }}</button>
          </div>
        </div>
        <button class="btn btn-primary" :aria-expanded="pickerOpen" aria-controls="balance-picker" @click="togglePicker">
          <Icon name="userPlus" size="md" />{{ label('registerUser') }}
        </button>
      </header>

      <form v-if="editingThreshold" id="balance-threshold-form" class="card space-y-2 p-4" novalidate
        @submit.prevent="saveThreshold" @keydown.esc="cancelThreshold">
        <label for="balance-threshold" class="block text-sm font-semibold">{{ label('thresholdLabel') }}</label>
        <div class="flex flex-wrap items-center gap-2">
          <input id="balance-threshold" ref="thresholdInput" v-model.trim="draftThreshold" type="text" inputmode="decimal"
            autocomplete="off" maxlength="24" class="input w-full sm:w-48" :disabled="saving" :aria-invalid="!!thresholdError"
            :aria-describedby="thresholdError ? 'balance-threshold-error' : 'balance-threshold-hint'" @input="thresholdError = ''" />
          <button type="submit" class="btn btn-primary btn-sm" :disabled="saving">{{ label(updatingThreshold ? 'thresholdSaving' : 'thresholdSave') }}</button>
          <button type="button" class="btn btn-secondary btn-sm" :disabled="saving" @click="cancelThreshold">{{ label('thresholdCancel') }}</button>
        </div>
        <p id="balance-threshold-hint" class="muted">{{ label('thresholdHint') }}</p>
        <p v-if="thresholdError" id="balance-threshold-error" class="load-error" role="alert">{{ thresholdError }}</p>
      </form>

      <section v-if="pickerOpen" id="balance-picker" class="card space-y-3 p-4" :aria-label="label('registerExisting')">
        <div class="flex items-center justify-between gap-2">
          <h3 class="font-semibold">{{ label('registerExisting') }}</h3>
          <button class="btn btn-ghost btn-sm" @click="togglePicker">{{ label('close') }}</button>
        </div>
        <input ref="pickerInput" v-model.trim="candidateQuery" class="input" type="search" maxlength="100"
          :placeholder="label('search')" :aria-label="label('search')" @keydown.esc="togglePicker" />
        <p v-if="!candidateQuery" class="muted">{{ label('pickerHint', { threshold: money(threshold) }) }}</p>
        <p v-if="pickerBusy" class="muted" role="status">{{ t('common.loading') }}</p>
        <div v-else-if="pickerError" class="load-error" role="alert">
          {{ label('failed') }} <button class="btn btn-secondary btn-sm" @click="loadCandidates">{{ label('retry') }}</button>
        </div>
        <p v-else-if="!candidates.length" class="muted">{{ label('empty') }}</p>
        <ul v-else class="max-h-72 overflow-y-auto divide-y divide-gray-100 dark:divide-dark-700">
          <li v-for="user in candidates" :key="user.user_id" class="flex flex-wrap items-center justify-between gap-2 py-3">
            <div class="min-w-0 grow break-all">
              <div class="font-medium">{{ user.username || user.email }}</div>
              <div class="muted">#{{ user.user_id }} · {{ user.email }} · {{ label(user.state === 'registered' ? 'registered' : user.state === 'removed' ? 'excluded' : 'available') }}</div>
            </div>
            <button class="btn btn-secondary btn-sm" :disabled="saving || user.state === 'registered'" @click="registerUser(user)">
              {{ label(user.state === 'registered' ? 'registered' : user.state === 'removed' ? 'reRegister' : 'register') }}
            </button>
          </li>
        </ul>
      </section>

      <div class="stats">
        <section v-for="stat in stats" :key="stat.key" class="card stat" :class="{ 'stat-checked': stat.key === 'checked' }">
          <div><div class="muted">{{ label(stat.label) }}</div><strong class="stat-number">{{ data ? data.summary[stat.key] : '–' }}</strong>
            <div class="muted">{{ label(stat.hint) }}</div></div>
          <span :class="['stat-icon', stat.color]"><Icon :name="stat.icon" size="lg" /></span>
        </section>
      </div>

      <section class="card overflow-hidden" :aria-label="label('list')">
        <div class="space-y-3 p-3 sm:p-4">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <h3 class="section-title">{{ label('list') }}</h3>
            <div class="relative w-full sm:w-72">
              <Icon name="search" size="sm" class="absolute left-3 top-1/2 -translate-y-1/2 text-gray-400" />
              <input v-model.trim="searchText" class="input pl-9" type="search" maxlength="100" :placeholder="label('search')" :aria-label="label('search')" />
            </div>
          </div>
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap gap-1">
              <button v-for="option in filters" :key="option" class="filter" :aria-pressed="filter === option"
                @click="setFilter(option)">{{ label(option === 'all' ? 'all' : option) }}</button>
            </div>
            <div class="flex items-center gap-2">
              <span class="muted hidden sm:inline">{{ label('sort') }}</span>
              <button class="btn btn-ghost btn-sm" :aria-label="label('refresh')" :title="label('refresh')" :disabled="loading" @click="load()">
                <Icon name="refresh" size="sm" />
              </button>
            </div>
          </div>
        </div>
        <div v-if="removed" class="notice" role="status">
          <span>{{ label('removeDone', { name: removed.name }) }}</span>
          <button class="text-action" :disabled="saving" @click="undoRemoval">{{ label('undoRemove') }}</button>
        </div>
        <div v-if="loadError" class="load-error px-4 py-3" role="alert">
          {{ label('failed') }} <button class="btn btn-secondary btn-sm" @click="load()">{{ label('retry') }}</button>
        </div>
        <p v-else-if="loading" class="muted px-4 py-4" role="status">{{ t('common.loading') }}</p>
        <p v-else-if="data?.syncing" class="muted px-4 py-3" role="status">{{ label('syncing') }}</p>
        <template v-if="data && !loadError && !loading">
          <p v-if="!data.items.length && !data.syncing" class="muted py-8 text-center">{{ label('empty') }}</p>
          <table v-if="data.items.length" class="roster-table">
            <caption class="sr-only">{{ label('list') }} · {{ label('sort') }}</caption>
            <thead><tr>
              <th>{{ label('customer') }}</th><th>{{ label('remaining') }}</th><th>{{ label('balance') }}</th>
              <th>{{ label('spend3d') }}</th>
              <th>{{ label('lastUse') }}</th><th>{{ label('actions') }}</th>
            </tr></thead>
            <tbody v-for="user in data.items" :key="user.user_id">
              <tr class="user-row">
                <td class="user"><div class="flex min-w-0 items-center gap-2">
                  <span class="avatar" aria-hidden="true">{{ (user.username || user.email || '#').slice(0, 1).toUpperCase() }}</span>
                  <div class="min-w-0"><div class="break-all font-medium">{{ user.username || user.email }}</div>
                    <div class="muted">#{{ user.user_id }} · {{ label(user.source) }}</div></div>
                </div></td>
                <td class="term"><span class="mobile-label">{{ label('remaining') }}</span>
                  <strong class="block tabular-nums">{{ hours(user.hours_remaining) }}</strong>
                  <span v-if="user.hours_remaining !== null && user.hours_remaining <= 24" class="low-badge">{{ label('low') }}</span>
                  <small v-if="user.checked_today" class="block text-emerald-700 dark:text-emerald-400">{{ label('checked') }}</small>
                </td>
                <td class="balance"><span class="mobile-label">{{ label('balance') }}</span><span class="font-semibold tabular-nums">{{ money(user.balance) }}</span></td>
                <td class="spend"><span class="mobile-label">{{ label('spend3d') }}</span>
                  <span class="font-medium tabular-nums">{{ money(threeDaySpend(user)) }}</span></td>
                <td class="last"><span class="mobile-label">{{ label('lastUse') }}</span><time v-if="user.last_used_at" :datetime="user.last_used_at">{{ timestamp(user.last_used_at) }}</time><span v-else>{{ label('noUsage') }}</span></td>
                <td class="row-actions"><div class="flex flex-wrap gap-x-3 gap-y-1">
                  <button class="text-action" :aria-expanded="selected === user.user_id" @click="selected = selected === user.user_id ? null : user.user_id">
                    {{ label(selected === user.user_id ? 'collapse' : 'inspect') }}</button>
                  <button class="remove-action" :disabled="saving" @click="removeUser(user)">{{ label('remove') }}</button>
                </div></td>
              </tr>
              <tr v-if="selected === user.user_id" class="detail-row">
                <td colspan="6">
                  <div class="detail-head"><strong>{{ user.username || user.email }} · {{ label('inspect') }}</strong></div>
                  <dl class="detail-grid">
                    <div><dt>{{ t('common.email') }}</dt><dd class="break-all">{{ user.email }}</dd></div>
                    <div><dt>{{ label('registerDate') }}</dt><dd>{{ timestamp(user.registered_at) }}</dd></div>
                    <div><dt>{{ label('reason') }}</dt><dd>{{ user.qualified_day && user.qualified_spend !== null && user.source === 'auto' ? label('qualified', { date: user.qualified_day, amount: money(user.qualified_spend) }) : label(user.source === 'auto' ? 'auto' : 'manualReason') }}</dd></div>
                    <div><dt>{{ label('spend24') }}</dt><dd>{{ money(user.spend_24h) }}</dd></div>
                    <div><dt>{{ label('lastCheck') }}</dt><dd>{{ user.checked_at ? timestamp(user.checked_at) : label('never') }}</dd></div>
                  </dl>
                  <button class="btn btn-secondary btn-sm mt-3" :disabled="saving" @click="toggleCheck(user)">
                    <Icon :name="user.checked_today ? 'refresh' : 'check'" size="sm" />{{ label(user.checked_today ? 'undoCheck' : 'check') }}
                  </button>
                </td>
              </tr>
            </tbody>
          </table>
        </template>
        <div class="footer">
          <span>{{ label('refreshCadence', { minutes: refreshMinutes }) }}</span>
          <button class="text-action" :aria-expanded="showRules" @click="showRules = !showRules">{{ label('ruleTitle') }}</button>
          <span v-if="data?.as_of">{{ label('asOf', { time: timestamp(data.as_of) }) }}</span>
        </div>
        <div v-if="showRules" class="rule"><p>{{ label('estimateRule') }}</p><p>{{ label('keepRule') }}</p></div>
      </section>
      <Pagination v-if="data && data.total > pageSize" :page="page" :page-size="pageSize" :show-page-size-selector="false"
        :total="data.total" @update:page="page = $event" />
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import AppLayout from '@/components/layout/AppLayout.vue'
import UserManagementTabs from '@/components/admin/UserManagementTabs.vue'
import Icon from '@/components/icons/Icon.vue'
import Pagination from '@/components/common/Pagination.vue'
import { useAppStore } from '@/stores/app'
import {
  balanceRegister,
  type BalanceRegisterCandidate,
  type BalanceRegisterPage,
  type BalanceRegisterRow,
  type RegisterFilter
} from '@/api/admin/balanceRegister'

const { t, locale } = useI18n()
const app = useAppStore()
const label = (key: string, values: Record<string, string | number> = {}) => t('admin.balanceRegister.' + key, values)
const stats = [
  { key: 'all', label: 'registered', hint: 'sourceHint', icon: 'users', color: 'mint' },
  { key: 'low', label: 'low', hint: 'lowHint', icon: 'creditCard', color: 'gold' },
  { key: 'checked', label: 'checked', hint: 'checkedHint', icon: 'clipboard', color: 'blue' }
] as const
const filters: RegisterFilter[] = ['all', 'low', 'checked']
const filter = ref<RegisterFilter>('all')
const page = ref(1)
const pageSize = 20
const searchText = ref('')
const search = ref('')
const data = ref<BalanceRegisterPage | null>(null)
const loading = ref(false)
const loadError = ref(false)
const selected = ref<number | null>(null)
const showRules = ref(false)
const removed = ref<{ userId: number; name: string; removedAt: string } | null>(null)
const saving = ref(false)
const threshold = ref(300)
const editingThreshold = ref(false)
const updatingThreshold = ref(false)
const draftThreshold = ref('')
const thresholdError = ref('')
const thresholdInput = ref<HTMLInputElement>()
const pickerOpen = ref(false)
const pickerInput = ref<HTMLInputElement>()
const candidateQuery = ref('')
const candidates = ref<BalanceRegisterCandidate[]>([])
const pickerError = ref(false)
const pickerBusy = ref(false)
let listRequest: AbortController | undefined
let candidateRequest: AbortController | undefined
let searchTimer: ReturnType<typeof setTimeout> | undefined
let candidateTimer: ReturnType<typeof setTimeout> | undefined
const refreshMinutes = 30
const refreshInterval = refreshMinutes * 60_000
let refreshTimer: ReturnType<typeof setTimeout> | undefined
let nextRefreshAt = Date.now() + refreshInterval
let disposed = false

const currency = computed(() => new Intl.NumberFormat(locale.value, { style: 'currency', currency: 'USD', currencyDisplay: 'narrowSymbol' }))
const stamp = computed(() => new Intl.DateTimeFormat(locale.value, { timeZone: 'Asia/Shanghai', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }))
const money = (value: number) => currency.value.format(value)
const threeDaySpend = (row: BalanceRegisterRow) => row.spend_3d ?? row.daily_spend.reduce((sum, spend) => sum + spend, 0)
const timestamp = (value: string) => stamp.value.format(new Date(value))
function hours(value: number | null) {
  if (value === null) return label('noEstimate')
  if (value > 0 && value < 0.1) return label('lessHour')
  return label('hours', { n: Math.round(value * 10) / 10 })
}

async function load(quiet = false) {
  clearTimeout(refreshTimer)
  listRequest?.abort()
  const request = new AbortController()
  listRequest = request
  if (!quiet) loading.value = true
  loadError.value = false
  try {
    const result = await balanceRegister.list({ page: page.value, page_size: pageSize, filter: filter.value, search: search.value }, request.signal)
    if (request.signal.aborted) return
    const lastPage = Math.max(1, Math.ceil(result.total / pageSize))
    if (page.value > lastPage) {
      page.value = lastPage
      return
    }
    data.value = result
    if (result.threshold !== undefined) threshold.value = result.threshold
    if (!result.items.some(row => row.user_id === selected.value)) selected.value = null
  } catch {
    if (!request.signal.aborted && (!quiet || !data.value)) loadError.value = true
  } finally {
    if (!request.signal.aborted) {
      listRequest = undefined
      loading.value = false
      nextRefreshAt = Date.now() + refreshInterval
      scheduleRefresh()
    }
  }
}
function setFilter(next: RegisterFilter) {
  filter.value = next
  page.value = 1
}
watch(searchText, value => {
  clearTimeout(searchTimer)
  searchTimer = setTimeout(() => { page.value = 1; search.value = value }, 240)
})
watch([filter, page, search], () => load(), { immediate: true })

function scheduleRefresh() {
  clearTimeout(refreshTimer)
  if (disposed || document.hidden || listRequest || saving.value) return
  refreshTimer = setTimeout(() => {
    if (!document.hidden && !saving.value) void load(!!data.value)
  }, Math.max(0, nextRefreshAt - Date.now()))
}
onMounted(() => document.addEventListener('visibilitychange', scheduleRefresh))

function togglePicker() {
  pickerOpen.value = !pickerOpen.value
  candidateQuery.value = ''
  candidates.value = []
  pickerError.value = false
  if (pickerOpen.value) nextTick(() => pickerInput.value?.focus())
}
async function loadCandidates() {
  candidateRequest?.abort()
  const request = new AbortController()
  candidateRequest = request
  if (!pickerOpen.value) return
  pickerBusy.value = true
  pickerError.value = false
  try {
    const result = await balanceRegister.candidates(candidateQuery.value, request.signal)
    if (!request.signal.aborted) candidates.value = result
  } catch {
    if (!request.signal.aborted) pickerError.value = true
  } finally {
    if (!request.signal.aborted) pickerBusy.value = false
  }
}
watch([candidateQuery, pickerOpen], ([query, open]) => {
  candidateRequest?.abort()
  clearTimeout(candidateTimer)
  candidates.value = []
  pickerError.value = false
  pickerBusy.value = open
  if (open) candidateTimer = setTimeout(loadCandidates, query ? 240 : 0)
}, { flush: 'sync' })

async function mutate(write: () => Promise<void>, onError?: (message: string) => void) {
  if (saving.value) return
  saving.value = true
  try {
    await write()
    if (!disposed) await load()
  } catch (error) {
    if (!disposed) {
      const message = (error as { message?: string })?.message || label('failedAction')
      if (onError) onError(message)
      else app.showError(message)
    }
  } finally {
    saving.value = false
    scheduleRefresh()
  }
}
function editThreshold() {
  if (!editingThreshold.value) {
    draftThreshold.value = String(threshold.value)
    thresholdError.value = ''
    editingThreshold.value = true
  }
  nextTick(() => thresholdInput.value?.focus())
}
function cancelThreshold() {
  if (saving.value) return
  editingThreshold.value = false
  thresholdError.value = ''
}
async function saveThreshold() {
  if (saving.value) return
  const raw = draftThreshold.value
  const amount = Number(raw)
  if (!/^(?:\d+(?:\.\d{0,2})?|\.\d{1,2})$/.test(raw) || amount < 0.01 || amount > 1_000_000_000) {
    thresholdError.value = label('thresholdInvalid')
    thresholdInput.value?.focus()
    return
  }
  thresholdError.value = ''
  updatingThreshold.value = true
  try {
    await mutate(async () => {
      await balanceRegister.updateThreshold(amount)
      threshold.value = amount
      editingThreshold.value = false
      app.showSuccess(label('thresholdSaved', { threshold: money(amount) }))
    }, message => { thresholdError.value = message })
  } finally {
    updatingThreshold.value = false
  }
}
function registerUser(user: BalanceRegisterCandidate) {
  return mutate(async () => {
    await balanceRegister.register(user.user_id)
    togglePicker()
    filter.value = 'all'
    page.value = 1
    searchText.value = String(user.user_id)
    search.value = searchText.value
    selected.value = user.user_id
    removed.value = null
    app.showSuccess(label('registeredDone', { name: user.username || user.email }))
  })
}
function removeUser(user: BalanceRegisterRow) {
  return mutate(async () => {
    const { removed_at } = await balanceRegister.remove(user.user_id)
    removed.value = { userId: user.user_id, name: user.username || user.email, removedAt: removed_at }
    if (selected.value === user.user_id) selected.value = null
    if (pickerOpen.value) void loadCandidates()
  })
}
function undoRemoval() {
  const item = removed.value
  if (!item) return
  return mutate(async () => {
    await balanceRegister.undoRemove(item.userId, item.removedAt)
    removed.value = null
    if (pickerOpen.value) void loadCandidates()
    app.showSuccess(label('restored'))
  })
}
function toggleCheck(user: BalanceRegisterRow) {
  return mutate(async () => {
    await balanceRegister.check(user.user_id, !user.checked_today)
    app.showSuccess(label(user.checked_today ? 'checkUndone' : 'checkedDone'))
  })
}
onBeforeUnmount(() => {
  disposed = true
  document.removeEventListener('visibilitychange', scheduleRefresh)
  clearTimeout(refreshTimer)
  listRequest?.abort()
  candidateRequest?.abort()
  clearTimeout(searchTimer)
  clearTimeout(candidateTimer)
})
</script>

<style scoped>
.roster { @apply space-y-4 text-gray-800 dark:text-dark-100; container-type: inline-size; }
.stats { @apply grid grid-cols-3 gap-3; }
.stat { @apply flex items-start justify-between gap-2 px-3 py-3 sm:px-4; }
.stat-number { @apply my-1 block text-2xl font-semibold leading-none tabular-nums sm:text-3xl; }
.stat-icon { @apply flex h-8 w-8 shrink-0 items-center justify-center rounded-lg; }
.mint { @apply bg-emerald-50 text-emerald-700 dark:bg-emerald-900/40 dark:text-emerald-300; }
.gold { @apply bg-amber-50 text-amber-700 dark:bg-amber-900/30 dark:text-amber-300; }
.blue { @apply bg-blue-50 text-blue-700 dark:bg-blue-900/40 dark:text-blue-300; }
.muted, .mobile-label, dt { @apply text-xs text-gray-500 dark:text-dark-300; }
.section-title { @apply border-l-4 border-primary-500 pl-2 font-semibold; }
.filter { @apply rounded-lg px-2.5 py-1.5 text-xs font-medium text-gray-600 hover:bg-gray-100 dark:text-dark-300 dark:hover:bg-dark-700; }
.filter[aria-pressed=true] { @apply bg-primary-50 text-primary-700 dark:bg-primary-900/40 dark:text-primary-300; }
.notice, .load-error { @apply flex flex-wrap items-center gap-2 text-sm; }
.notice { @apply border-y border-primary-200 bg-primary-50 px-4 py-2 dark:border-dark-600 dark:bg-dark-700; }
.load-error { @apply text-red-700 dark:text-red-300; }
.text-action { @apply text-sm font-medium text-primary-700 hover:underline disabled:opacity-50 dark:text-primary-300; }
.remove-action { @apply text-xs text-gray-500 hover:text-red-600 hover:underline disabled:opacity-50 dark:text-dark-300 dark:hover:text-red-300; }
.roster-table { @apply w-full table-fixed text-left text-sm; }
.roster-table th { @apply bg-gray-50 px-3 py-2 align-middle text-xs font-medium text-gray-500 dark:bg-dark-900 dark:text-dark-300; }
.roster-table th:nth-child(1) { width:25%; }
.roster-table th:nth-child(2) { width:14%; }
.roster-table th:nth-child(3) { width:14%; }
.roster-table th:nth-child(4) { width:16%; }
.roster-table th:nth-child(5) { width:16%; }
.roster-table th:nth-child(6) { width:15%; }
.roster-table tbody { @apply border-t border-gray-100 dark:border-dark-700; }
.user-row td { @apply px-3 py-3 align-middle; }
.avatar { @apply flex h-8 w-8 shrink-0 items-center justify-center rounded-lg bg-emerald-50 font-semibold text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300; }
.low-badge { @apply mt-0.5 inline-block rounded bg-amber-50 px-1.5 text-xs text-amber-700 dark:bg-amber-900/30 dark:text-amber-300; }
.mobile-label { display:none; }
.detail-row td { @apply bg-gray-50 px-4 py-3 dark:bg-dark-900/70; }
.detail-head { @apply mb-2; }
.detail-grid { @apply grid grid-cols-2 gap-3 text-sm md:grid-cols-3; }
.detail-grid dd { @apply mt-1; }
.footer, .rule { @apply flex flex-wrap items-center gap-x-4 gap-y-2 border-t border-gray-100 px-4 py-3 text-xs text-gray-500 dark:border-dark-700 dark:text-dark-300; }
.footer>span:last-child { @apply ml-auto; }
.footer .text-action { @apply text-xs; }
.rule { @apply block space-y-1; }
@container (max-width: 790px) {
  .roster-table, .roster-table tbody, .roster-table .detail-row, .detail-row td { display:block; }
  .roster-table thead { @apply sr-only; }
  .user-row { @apply grid gap-x-3 gap-y-2 px-3 py-3; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); grid-template-areas: "user actions" "term balance" "last spend"; }
  .user-row td { @apply p-0; min-width:0; }
  .user { grid-area:user; }
  .row-actions { grid-area:actions; align-self:center; }
  .row-actions>div { @apply justify-end; }
  .term { grid-area:term; }
  .balance { grid-area:balance; }
  .last { grid-area:last; }
  .spend { grid-area:spend; }
  .mobile-label { @apply mb-0.5 block; }
}
@container (max-width: 600px) {
  .stats { @apply grid-cols-2; }
  .stat-checked { display: none; }
}
@container (max-width: 420px) {
  .stat-icon { @apply h-5 w-5; }
  .stat-icon :deep(svg) { @apply h-4 w-4; }
  .detail-grid { @apply grid-cols-1; }
  .footer>span:last-child { @apply ml-0; }
}
</style>
