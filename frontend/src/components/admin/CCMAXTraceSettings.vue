<template>
  <section class="card space-y-4 p-5">
    <h2 class="text-lg font-semibold">CCMAX溯源（下一步）</h2>
    <p class="text-sm text-gray-500">开启后在左侧显示「溯源」。普通用户只显示能与本人用量记录匹配的数据。</p>
    <div class="flex flex-wrap items-end gap-4">
      <label class="flex min-h-10 items-center gap-2"><input v-model="enabled" type="checkbox" :disabled="busy || !ready"> 启用溯源</label>
      <label class="text-sm">页面可见范围
        <select v-model="visibility" class="input mt-1" :disabled="busy || !ready">
          <option value="admin">管理员可见</option>
          <option value="all">全员可见</option>
        </select>
      </label>
      <button type="button" class="btn btn-primary" :disabled="busy || !ready" @click="save">保存溯源设置</button>
      <span role="status" class="text-sm">{{ message }}</span>
    </div>
  </section>
</template>

<script setup lang="ts">
import { onMounted, ref } from 'vue'
import api from '@/api/client'
import { refreshTraceAccess } from '@/api/ccmaxTrace'

const enabled = ref(false)
const visibility = ref<'admin' | 'all'>('admin')
const ready = ref(false)
const busy = ref(false)
const message = ref('')
onMounted(async () => {
  try {
    const { data } = await api.get('/ccmax-trace/settings')
    enabled.value = data.enabled
    visibility.value = data.visibility
    ready.value = true
  } catch { message.value = '读取溯源设置失败' }
})
async function save() {
  busy.value = true
  message.value = ''
  try {
    await api.put('/ccmax-trace/settings', { enabled: enabled.value, visibility: visibility.value })
    await refreshTraceAccess(false)
    message.value = '已保存'
  } catch { message.value = '保存溯源设置失败' }
  finally { busy.value = false }
}
</script>
