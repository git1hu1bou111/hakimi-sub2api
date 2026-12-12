<template>
  <BaseDialog :show="show" :title="t('keys.fingerprint.title')" @close="$emit('close')">
    <div class="space-y-4 text-sm">
      <div v-if="options?.kind === 'fingerprint' || run?.result.evidence" class="rounded-xl bg-gray-50 p-3 text-xs leading-relaxed dark:bg-dark-700">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <strong class="inline-flex items-center gap-1.5 font-semibold">
            <Icon name="beaker" size="sm" aria-hidden="true" />
            {{ t('keys.fingerprint.method') }}
          </strong>
          <a
            href="https://lm.ikale.io/docs/cli/detect/" target="_blank" rel="noopener noreferrer"
            class="inline-flex items-center gap-1 font-medium text-primary-700 hover:underline dark:text-primary-300"
          >
            {{ t('keys.fingerprint.methodDocs') }}
            <Icon name="externalLink" size="xs" aria-hidden="true" />
          </a>
        </div>
        <p class="mt-1 text-gray-600 dark:text-dark-300">{{ t('keys.fingerprint.methodInfo') }}</p>
      </div>
      <div class="flex flex-wrap items-center justify-between gap-2">
        <label for="fingerprint-model" class="font-medium">{{ t('keys.fingerprint.model') }}</label>
        <span v-if="apiKey.group" class="break-all text-xs text-gray-500 dark:text-dark-300">
          {{ apiKey.group.name }} · {{ apiKey.group.rate_multiplier }}×
        </span>
      </div>

      <p v-if="loading" role="status">{{ t('keys.fingerprint.loading') }}</p>
      <p v-else-if="options && options.kind !== 'fingerprint'" role="status">{{ t('keys.fingerprint.upgrading') }}</p>
      <p v-else-if="options && !models.length" role="status">{{ t('keys.fingerprint.empty') }}</p>
      <template v-else-if="models.length">
        <select
          id="fingerprint-model"
          v-model="model"
          :disabled="busy"
          class="input w-full min-w-0 truncate disabled:opacity-60"
          @change="clearSelection"
        >
          <option v-for="id in models" :key="id" :value="id">
            {{ id }}{{ unavailable(id) ? ' · ' + t('keys.fingerprint.unavailable') : '' }}
          </option>
        </select>
        <p v-if="unavailable(model)" role="status" class="text-amber-700 dark:text-amber-300">
          {{ unavailable(model) }}
        </p>
        <p v-else class="text-xs leading-relaxed text-gray-600 dark:text-dark-300">
          {{ t('keys.fingerprint.help') }}
        </p>
      </template>

      <section
        v-if="run"
        aria-live="polite"
        class="space-y-2 rounded-xl p-3"
        :class="outcomeClass(run)"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <strong>{{ outcome(run) }}</strong>
          <span v-if="run.kind === 'fingerprint' && run.result.rounds" class="text-xs tabular-nums">
            {{ t('keys.fingerprint.rounds', { n: run.result.rounds }) }}
          </span>
        </div>
        <p class="break-all text-xs">{{ run.model }} · {{ localTime(run.created_at) }}</p>
        <p v-if="run.result.error || (run.result.reason && !passed(run))" class="break-words">
          {{ run.result.error || run.result.reason }}
        </p>
        <!-- Old answers, including generated HTML, are displayed as plain text only. -->
        <template v-if="run.kind !== 'fingerprint'">
          <details v-for="question in run.result.questions" :key="question.id">
            <summary class="cursor-pointer">{{ question.title }}</summary>
            <p class="my-2 whitespace-pre-wrap break-words text-xs">{{ question.prompt }}</p>
            <pre class="max-h-56 overflow-auto whitespace-pre-wrap break-words text-xs">{{ question.answer || run.result.html }}</pre>
          </details>
        </template>
      </section>

      <FingerprintEvidence
        v-if="run?.kind === 'fingerprint' && run.result.evidence?.rounds?.length"
        :key="run.id" :evidence="run.result.evidence"
      />

      <div v-if="error" role="alert" class="rounded-xl bg-amber-50 p-3 text-amber-800 dark:bg-amber-900/20 dark:text-amber-200">
        {{ error }}
        <button v-if="!submitting" type="button" class="ml-1 underline" @click="load">
          {{ t('keys.fingerprint.retry') }}
        </button>
      </div>

      <button
        v-if="models.length"
        type="button"
        class="btn btn-primary w-full disabled:cursor-not-allowed disabled:opacity-50"
        :disabled="!canStart"
        @click="start"
      >
        {{ submitting ? t('keys.fingerprint.starting') : running ? t('keys.fingerprint.running') : t('keys.fingerprint.start') }}
      </button>

      <details class="border-t border-gray-200 pt-4 dark:border-dark-600">
        <summary class="cursor-pointer">{{ t('keys.fingerprint.history') }}</summary>
        <p v-if="historyError || (!loading && !history.length)" class="mt-3 text-gray-500">
          {{ historyError ? t('keys.fingerprint.historyError') : t('keys.fingerprint.noHistory') }}
        </p>
        <div v-else class="mt-3 max-h-60 space-y-1 overflow-y-auto">
          <button
            v-for="item in history" :key="item.id" type="button" :disabled="busy"
            class="flex w-full flex-wrap items-center justify-between gap-2 rounded-lg p-2 text-left hover:bg-gray-50 disabled:opacity-60 dark:hover:bg-dark-700"
            @click="loadReport(item)"
          >
            <span class="min-w-0 break-all">
              {{ item.model }}
              <span class="block text-xs text-gray-500 dark:text-dark-300">{{ localTime(item.created_at) }}</span>
            </span>
            <span class="rounded-lg px-2 py-1 text-xs" :class="outcomeClass(item)">{{ outcome(item) }}</span>
          </button>
        </div>
      </details>
    </div>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Icon from '@/components/icons/Icon.vue'
import FingerprintEvidence from './FingerprintEvidence.vue'
import { intelligenceApi, type IntelligenceOptions, type IntelligenceRun } from '@/api/intelligence'
import type { ApiKey } from '@/types'

const props = defineProps<{ show: boolean; apiKey: ApiKey }>()
defineEmits<{ (e: 'close'): void }>()
const { t, locale } = useI18n()
const options = ref<IntelligenceOptions | null>(null)
const model = ref('')
const run = ref<IntelligenceRun | null>(null)
const history = ref<IntelligenceRun[]>([])
const historyError = ref(false)
const loading = ref(false)
const submitting = ref(false)
const opening = ref(false)
const error = ref('')
const models = computed(() => options.value?.kind === 'fingerprint' ? options.value.models || [] : [])
const running = computed(() => run.value?.status === 'running')
const busy = computed(() => loading.value || submitting.value || opening.value || running.value)
const canStart = computed(() => !busy.value && models.value.includes(model.value) && !unavailable(model.value))

function unavailable(id: string) {
  const reasons = options.value?.unavailable_models
  if (!reasons || !Object.prototype.hasOwnProperty.call(reasons, id)) return ''
  return reasons[id] || t('keys.fingerprint.noReference')
}

function localTime(value: string) {
  return new Date(value).toLocaleString(locale.value, { hour12: false })
}

function passed(item: IntelligenceRun) {
  return item.status === 'completed' && item.result.verdict === 'pass' && !item.result.error
}

function outcome(item: IntelligenceRun) {
  if (item.kind !== 'fingerprint') return t('keys.fingerprint.legacy')
  if (item.status === 'running') return t('keys.fingerprint.running')
  if (passed(item)) return t('keys.fingerprint.pass')
  return item.status === 'completed' && item.result.verdict === 'fail'
    ? t('keys.fingerprint.fail') : t('keys.fingerprint.unknown')
}

function outcomeClass(item: IntelligenceRun) {
  if (item.kind !== 'fingerprint' || item.status === 'running') return 'bg-gray-50 dark:bg-dark-700'
  return passed(item)
    ? 'bg-emerald-50 text-emerald-800 dark:bg-emerald-900/20 dark:text-emerald-200'
    : 'bg-amber-50 text-amber-800 dark:bg-amber-900/20 dark:text-amber-200'
}

function message(err: unknown) {
  return (err as { message?: string })?.message || t('keys.fingerprint.requestFailed')
}

let generation = 0
let pollTimer: ReturnType<typeof setTimeout> | undefined
function clearSelection() {
  ++generation
  clearTimeout(pollTimer)
  run.value = null
  error.value = ''
}

function display(item: IntelligenceRun, token: number) {
  if (token !== generation) return
  error.value = ''
  run.value = item
  if (item.kind === 'fingerprint' && models.value.includes(item.model)) model.value = item.model
  history.value = [item, ...history.value.filter(row => row.id !== item.id)]
    .sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at)).slice(0, 20)
  if (item.status === 'running') {
    const key = props.apiKey.id
    // Only repeat the status GET. A network failure must never resubmit a billed test.
    const poll = async () => {
      if (token !== generation) return
      try {
        display(await intelligenceApi.get(key, item.id), token)
      } catch (err) {
        if (token !== generation) return
        error.value = message(err)
        const status = (err as { status?: number })?.status
        if ((!status || status >= 500 || status === 429) && Date.now() < Date.parse(item.deadline_at)) {
          pollTimer = setTimeout(poll, 2500)
        }
      }
    }
    pollTimer = setTimeout(poll, 2500)
  }
}

async function start() {
  if (!canStart.value) return
  clearSelection()
  const token = generation
  submitting.value = true
  try {
    display(await intelligenceApi.start(props.apiKey.id, model.value), token)
  } catch (err) {
    if (token === generation) error.value = message(err)
  } finally {
    if (token === generation) submitting.value = false
  }
}

async function loadReport(item: IntelligenceRun) {
  if (busy.value) return
  clearSelection()
  const token = generation
  opening.value = true
  try {
    display(await intelligenceApi.get(props.apiKey.id, item.id), token)
  } catch (err) {
    if (token === generation) error.value = message(err)
  } finally {
    if (token === generation) opening.value = false
  }
}

async function load() {
  clearSelection()
  const token = generation
  options.value = null
  history.value = []
  model.value = ''
  historyError.value = false
  submitting.value = opening.value = false
  loading.value = props.show
  if (!props.show) return
  const key = props.apiKey.id
  const [available, reports] = await Promise.allSettled([intelligenceApi.options(key), intelligenceApi.history(key)])
  if (token !== generation) return
  if (available.status === 'fulfilled') {
    options.value = available.value
    model.value = models.value.find(id => !unavailable(id)) || models.value[0] || ''
  }
  loading.value = false
  if (reports.status === 'fulfilled') {
    history.value = reports.value || []
    const current = history.value.find(item => item.status === 'running')
    if (current) await loadReport(current)
  } else {
    historyError.value = true
  }
  if (token === generation && available.status === 'rejected') error.value = message(available.reason)
}

watch(() => [props.show, props.apiKey.id], load, { immediate: true })
onUnmounted(clearSelection)
</script>
