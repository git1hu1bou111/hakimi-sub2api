<template>
  <div class="overflow-hidden rounded-xl border border-gray-200 text-xs dark:border-dark-600">
    <div class="flex flex-wrap items-center justify-between gap-1 bg-gray-50 px-3 py-2.5 dark:bg-dark-700">
      <h4 class="font-semibold">{{ t('keys.fingerprint.breakdown') }}</h4>
      <span class="break-all text-gray-600 dark:text-dark-300">
        {{ t('keys.fingerprint.reference') }} · {{ evidence.reference_model }}
      </span>
    </div>
    <ol>
      <li v-for="row in rows" :key="row.round" class="space-y-1.5 border-t border-gray-100 px-3 py-2.5 dark:border-dark-600">
        <div class="flex flex-wrap items-center justify-between gap-x-2 gap-y-1">
          <div class="inline-flex flex-wrap items-center gap-2">
            <strong class="font-semibold">{{ t('keys.fingerprint.round', { n: row.round }) }}</strong>
            <span
              class="rounded-md px-1.5 py-0.5 font-medium"
              :class="row.verdict === 'pass'
                ? 'bg-emerald-50 text-emerald-800 dark:bg-emerald-900/20 dark:text-emerald-200'
                : 'bg-amber-50 text-amber-800 dark:bg-amber-900/20 dark:text-amber-200'"
            >
              {{ row.verdict === 'pass' ? t('keys.fingerprint.pass') : row.verdict === 'fail' ? t('keys.fingerprint.fail') : t('keys.fingerprint.inconclusive') }}
            </span>
          </div>
          <span class="tabular-nums text-gray-500 dark:text-dark-300">
            {{ t('keys.fingerprint.samples', { n: row.outputs?.length || 0 }) }}
          </span>
        </div>
        <div class="flex flex-wrap items-center justify-between gap-x-2 gap-y-1">
          <div v-if="row.prediction" class="min-w-0 break-all">
            <span class="text-gray-500 dark:text-dark-300">{{ t('keys.fingerprint.top') }}</span>
            <span class="ml-1 font-mono font-medium">{{ row.prediction }}</span>
          </div>
          <span v-else class="text-gray-500 dark:text-dark-300">
            {{ row.reason === 'insufficient_samples' ? t('keys.fingerprint.incomplete') : t('keys.fingerprint.noRanking') }}
          </span>
          <span v-if="row.probability" class="tabular-nums text-gray-600 dark:text-dark-300">
            {{ t('keys.fingerprint.confidence') }} {{ row.probability }}
          </span>
        </div>
        <div v-if="row.file" class="flex flex-wrap gap-x-4 text-primary-700 dark:text-primary-300">
          <button
            type="button" class="inline-flex items-center gap-1 py-1 hover:underline"
            :aria-label="t('keys.fingerprint.downloadRound', { n: row.round })" @click="download(row.file)"
          >
            <Icon name="download" size="xs" aria-hidden="true" />
            {{ t('keys.fingerprint.download') }}
          </button>
          <button
            type="button" class="inline-flex items-center gap-1 py-1 hover:underline"
            :aria-label="t('keys.fingerprint.copyRound', { n: row.round })" @click="copyToClipboard(row.file.command)"
          >
            <Icon name="copy" size="xs" aria-hidden="true" />
            {{ t('keys.fingerprint.copyCommand') }}
          </button>
        </div>
      </li>
    </ol>

    <div class="space-y-2 border-t border-gray-100 px-3 py-2.5 leading-relaxed dark:border-dark-600">
      <p class="text-gray-500 dark:text-dark-300">{{ t('keys.fingerprint.caveat') }}</p>
      <details>
        <summary class="cursor-pointer font-medium">{{ t('keys.fingerprint.verify') }}</summary>
        <div class="mt-2 space-y-2 text-gray-600 dark:text-dark-300">
          <template v-if="files.length">
            <p>{{ t('keys.fingerprint.instructions') }}</p>
            <code
              v-for="file in files" :key="file.name"
              class="block select-all break-all rounded-lg bg-gray-50 px-2 py-1.5 dark:bg-dark-700"
            >{{ file.command }}</code>
          </template>
          <p class="break-words">Dubias Go SDK {{ evidence.sdk_version }} · {{ t('keys.fingerprint.bank') }} {{ bankTime }}</p>
          <p class="select-all break-all font-mono">SHA-256 {{ evidence.bank_sha256 }}</p>
          <p>
            {{ t('keys.fingerprint.bankNote') }}
            <a
              href="https://lm.ikale.io/docs/sdk/data/" target="_blank" rel="noopener noreferrer"
              class="text-primary-700 hover:underline dark:text-primary-300"
            >{{ t('keys.fingerprint.dataDocs') }}</a>
          </p>
          <p class="break-words border-t border-gray-100 pt-2 dark:border-dark-600">
            {{ t('keys.fingerprint.independent') }}
            <a
              href="https://lm.ikale.io/docs/cli/detect/" target="_blank" rel="noopener noreferrer"
              class="text-primary-700 hover:underline dark:text-primary-300"
            >{{ t('keys.fingerprint.independentDocs') }}</a>
          </p>
        </div>
      </details>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { saveAs } from 'file-saver'
import Icon from '@/components/icons/Icon.vue'
import { useClipboard } from '@/composables/useClipboard'
import type { FingerprintEvidence, FingerprintRound } from '@/api/intelligence'

const props = defineProps<{ evidence: FingerprintEvidence }>()
const { t, locale } = useI18n()
const { copyToClipboard } = useClipboard()
const bankTime = computed(() => new Date(props.evidence.bank_built_at).toLocaleString(locale.value, { hour12: false }))

function probability(value?: number) {
  if (typeof value !== 'number' || !Number.isFinite(value) || value < 0 || value > 1) return ''
  if (value > 0.999 && value < 1) return '>99.9%'
  if (value > 0 && value < 0.001) return '<0.1%'
  return value.toLocaleString(locale.value, { style: 'percent', maximumFractionDigits: 1 })
}

// The official CLI accepts just the numeric outputs. Never forward the whole
// report or interpolate user-controlled model names into a shell command.
function sampleFile({ round, outputs }: FingerprintRound) {
  if (!Number.isInteger(round) || round < 1 || round > 3 || !Array.isArray(outputs) || !outputs.length || outputs.length > 3) return null
  const samples = []
  for (const { text, expected_count } of outputs) {
    if (typeof text !== 'string' || !Number.isSafeInteger(expected_count) || expected_count < 1) return null
    if (!/^\d{1,3}(?: \d{1,3})*$/.test(text) || text.split(' ').some(n => +n < 1 || +n > 355)) return null
    samples.push({ text, expected_count })
  }
  const name = `fingerprint-round-${round}.json`
  return { name, command: `npx lmfpd@latest --input ${name} --json`, samples }
}

const rows = computed(() => props.evidence.rounds.map(round => ({
  ...round,
  probability: probability(round.confidence),
  file: sampleFile(round),
})))
const files = computed(() => rows.value.flatMap(row => row.file ? [row.file] : []))

function download(file: NonNullable<ReturnType<typeof sampleFile>>) {
  saveAs(new Blob([JSON.stringify(file.samples, null, 2)], { type: 'application/json' }), file.name)
}
</script>
