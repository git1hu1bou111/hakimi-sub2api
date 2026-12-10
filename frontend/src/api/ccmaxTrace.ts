import { ref } from 'vue'
import api from './client'

export const traceVisible = ref(false)
let generation = 0
export async function refreshTraceAccess(reset = true) {
  const current = ++generation
  if (reset) traceVisible.value = false
  if (!localStorage.getItem('auth_token')) return
  try {
    const { data } = await api.get<{ visible: boolean }>('/ccmax-trace/access')
    if (current === generation) traceVisible.value = data.visible === true
  } catch {
    if (current === generation) traceVisible.value = false
  }
}
