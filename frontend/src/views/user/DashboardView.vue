<template>
  <AppLayout>
    <div class="space-y-6">
      <div v-if="stats.loading" class="flex items-center justify-center py-12"><LoadingSpinner /></div>
      <p v-else-if="stats.failed" role="alert" class="card p-4 text-sm text-red-500">{{ t('usage.failedToLoad') }}</p>
      <UserDashboardStats
        v-else-if="stats.data"
        :stats="stats.data"
        :balance="authStore.user?.balance || 0"
        :is-simple="authStore.isSimpleMode"
        :platform-quotas="quotas.data"
      />

      <UserDashboardCharts
        v-model:startDate="startDate"
        v-model:endDate="endDate"
        v-model:granularity="granularity"
        :loading-trend="trend.loading"
        :loading-models="models.loading"
        :trend-failed="trend.failed"
        :models-failed="models.failed"
        :trend="trend.data"
        :models="models.data"
        @refresh="refreshAll()"
      />
      <div class="grid grid-cols-1 gap-6 lg:grid-cols-3">
        <div class="lg:col-span-2">
          <p v-if="recent.failed" role="alert" class="card p-4 text-sm text-red-500">{{ t('usage.failedToLoad') }}</p>
          <UserDashboardRecentUsage v-else :data="recent.data" :loading="recent.loading" />
        </div>
        <div class="lg:col-span-1"><UserDashboardQuickActions /></div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, shallowReactive, watch, type WatchSource } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAuthStore } from '@/stores/auth'
import { usageAPI, type UserDashboardStats as UserStatsType } from '@/api/usage'
import { getMyPlatformQuotas } from '@/api/user'
import AppLayout from '@/components/layout/AppLayout.vue'
import LoadingSpinner from '@/components/common/LoadingSpinner.vue'
import UserDashboardStats from '@/components/user/dashboard/UserDashboardStats.vue'
import UserDashboardCharts from '@/components/user/dashboard/UserDashboardCharts.vue'
import UserDashboardRecentUsage from '@/components/user/dashboard/UserDashboardRecentUsage.vue'
import UserDashboardQuickActions from '@/components/user/dashboard/UserDashboardQuickActions.vue'
import type { UsageLog, TrendDataPoint, ModelStat, PlatformQuotaItem } from '@/types'
import { formatDateLocalInput } from '@/utils/format'

const authStore = useAuthStore()
const { t } = useI18n()
const startDate = ref(formatDateLocalInput(new Date(Date.now() - 6 * 86400000)))
const endDate = ref(formatDateLocalInput(new Date()))
const granularity = ref<'day' | 'hour'>('day')
const dateRange = () => ({ start_date: startDate.value, end_date: endDate.value })

// Each section has its own request lifetime. A filter change replaces the old
// request, while a manual refresh reuses any identical request still in flight.
function usePanel<T>(initial: T, fetchData: (signal: AbortSignal) => Promise<T>, filters: WatchSource[] = []) {
  const panel = shallowReactive({ data: initial, loading: true, failed: false, load })
  let active: AbortController | undefined

  async function load() {
    if (active) return
    const request = new AbortController()
    active = request
    panel.loading = true
    panel.failed = false
    try {
      const data = await fetchData(request.signal)
      if (!request.signal.aborted) panel.data = data
    } catch {
      if (!request.signal.aborted) {
        panel.failed = true
        panel.data = initial
      }
    } finally {
      if (active === request) {
        active = undefined
        panel.loading = false
      }
    }
  }

  if (filters.length) {
    watch(filters, () => {
      active?.abort()
      active = undefined
      void load()
    })
  }
  onBeforeUnmount(() => active?.abort())
  return panel
}

const stats = usePanel<UserStatsType | null>(null, () => usageAPI.getDashboardStats())
const quotas = usePanel<PlatformQuotaItem[] | null>(null, async () => (await getMyPlatformQuotas()).platform_quotas ?? [])
const trend = usePanel<TrendDataPoint[]>([], async signal => {
  const result = await usageAPI.getDashboardTrend({ ...dateRange(), granularity: granularity.value }, { signal })
  return result.trend ?? []
}, [startDate, endDate, granularity])
const models = usePanel<ModelStat[]>([], async signal => {
  const result = await usageAPI.getDashboardModels(dateRange(), { signal })
  return result.models ?? []
}, [startDate, endDate])
const recent = usePanel<UsageLog[]>([], async signal => {
  const result = await usageAPI.query({ ...dateRange(), page: 1, page_size: 5 }, { signal })
  return result.items
})

function refreshAll(navigation = false) {
  void authStore.refreshUser({ navigation }).catch(error => console.warn('Failed to refresh dashboard user:', error))
  void stats.load()
  void quotas.load()
  void trend.load()
  void models.load()
  void recent.load()
}

onMounted(() => refreshAll(true))
</script>
