<template>
  <AppLayout>
    <div class="space-y-4">
      <nav class="flex flex-wrap gap-2" aria-label="溯源子页面">
        <button v-for="tab in tabs" :key="tab.key" type="button" class="btn" :class="active === tab.key ? 'btn-primary' : 'btn-secondary'" :aria-pressed="active === tab.key" @click="select(tab.key)">{{ tab.label }}</button>
      </nav>
      <form v-if="active === 'accounts'" class="card flex flex-wrap items-end gap-3 p-4" @submit.prevent="search">
        <label class="text-sm">搜索账号 ID<input v-model.trim="account" class="input mt-1" placeholder="例如 #123"></label>
        <label class="text-sm">状态<select v-model="status" class="input mt-1">
          <option value="">全部状态</option><option v-for="(label, key) in statuses" :key="key" :value="key">{{ label }}</option>
        </select></label>
        <button class="btn btn-primary" :disabled="loading">刷新列表</button>
      </form>
      <form v-else-if="active === 'lookup'" class="card space-y-4 p-5" @submit.prevent="search">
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
          <span class="text-sm text-gray-500">时间按北京时间，精确时间匹配该秒；输入、输出精确匹配，缓存区间包含边界。</span>
          <div class="flex gap-2"><button type="button" class="btn btn-secondary" @click="reset">重置</button><button class="btn btn-primary" :disabled="loading">查询记录</button></div>
        </div>
      </form>
      <div v-else class="flex items-center justify-between gap-3">
        <p class="text-sm text-gray-500">数据源最近 2 小时的记录</p>
        <button class="btn btn-secondary" :disabled="loading" @click="search">刷新</button>
      </div>
      <p v-if="truncated" class="text-sm text-gray-500">当前最多扫描最新 900 条来源记录；可用完整编号单独查询。</p>
      <p v-if="error" class="text-sm text-red-600" role="alert">{{ error }}</p>
      <div class="card overflow-x-auto">
        <table class="min-w-full divide-y divide-gray-200 text-left text-sm dark:divide-gray-700">
          <thead class="bg-gray-50 dark:bg-dark-800">
            <tr><th v-for="heading in headings" :key="heading" scope="col" class="whitespace-nowrap px-4 py-3 font-medium">{{ heading }}</th></tr>
          </thead>
          <tbody class="divide-y divide-gray-100 dark:divide-gray-700">
            <tr v-if="loading || !items.length"><td :colspan="headings.length" class="px-4 py-10 text-center text-gray-500">{{ loading ? '正在读取…' : '暂无匹配结果' }}</td></tr>
            <template v-else-if="active === 'accounts'">
              <tr v-for="row in accounts" :key="row.no" class="hover:bg-gray-50 dark:hover:bg-dark-800">
                <td class="px-4 py-4 font-medium">CCMAX 账号</td><td class="px-4 py-4">#{{ row.no }}</td>
                <td class="px-4 py-4"><span class="rounded-full bg-primary-50 px-2 py-1 text-primary-700">{{ statuses[row.status] ?? '未知' }}</span></td>
                <td class="whitespace-nowrap px-4 py-4">{{ num(row.conc) }} 并发 · {{ num(row.sess) }} / {{ num(row.sess_max) }} 会话</td>
                <td v-for="key in usageKeys" :key="key" class="min-w-28 px-4 py-4">
                  {{ row[key] == null ? '—' : Math.round(row[key]! * 100) + '%' }}
                  <progress v-if="row[key] != null" :value="Math.min(100, Math.max(0, row[key]! * 100))" max="100" class="block w-full accent-teal-500" :aria-label="key" />
                </td>
              </tr>
            </template>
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
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import api from '@/api/client'

type Tab = 'accounts' | 'recent' | 'lookup'
type RecordRow = { request_id: string; account_no: number; req_time: string; model: string; input: number; output: number; cache_create: number; cache_read: number }
const usageKeys = ['usage_5h','usage_7d','fable_usage'] as const
type AccountRow = { no: number; status: string; conc: number; sess: number; sess_max: number } & Record<typeof usageKeys[number], number | null>
const tabs: { key: Tab; label: string }[] = [{ key:'accounts',label:'账号列表' },{ key:'recent',label:'最近记录' },{ key:'lookup',label:'请求查询' }]
const statuses: Record<string,string> = { active:'正常', paused:'自动暂停', off:'已关调度', failed:'已失效', unknown:'未知' }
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
const items = ref<(AccountRow | RecordRow)[]>([]), loading = ref(false), truncated = ref(false), error = ref('')
const page = ref(1), total = ref(0), size = 30
const pages = computed(() => Math.max(1, Math.ceil(total.value / size)))
const accounts = computed(() => items.value as AccountRow[])
const records = computed(() => items.value as RecordRow[])
const headings = computed(() => active.value === 'accounts'
  ? ['名称','账号 ID','状态','容量 / 负载','5 小时用量','7 天用量','Fable 用量']
  : ['时间 / 请求编号','账号','模型','输入 / 输出 Token','缓存写 / 读 Token'])
const formatter = new Intl.DateTimeFormat('zh-CN', {timeZone:'Asia/Shanghai',year:'numeric',month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit',second:'2-digit',hourCycle:'h23'})
const formatDate = (s:string) => formatter.format(new Date(s))
const num = (n:number) => n.toLocaleString('zh-CN')
let sequence = 0
let applied: Record<string, unknown> = {}
async function load() {
  const current = ++sequence
  loading.value = true
  error.value = ''
  items.value = []
  try {
    const { data } = await api.get('/ccmax-trace/' + active.value, {params: {...applied,page:page.value,page_size:size}})
    if (current !== sequence) return
    items.value = data.items
    total.value = data.total
    truncated.value = data.truncated
  } catch (e) {
    if (current === sequence) {
      error.value = (e as { message?: string })?.message || '读取溯源数据失败'
      total.value = 0
      truncated.value = false
    }
  } finally { if (current === sequence) loading.value = false }
}
function search() {
  page.value = 1
  applied = active.value === 'accounts' ? { account:account.value,status:status.value } : active.value === 'lookup' ? {...filters} : {}
  void load()
}
function reset() { for (const key of Object.keys(filters)) delete filters[key]; search() }
function move(offset:number) { page.value += offset; void load() }
function select(tab:Tab) { active.value = tab; void router.replace({query:{tab}}); search() }
onMounted(search)
</script>
