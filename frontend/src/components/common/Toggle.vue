<template>
  <component
    :is="readOnly ? 'span' : 'button'"
    :type="readOnly ? undefined : 'button'"
    :disabled="readOnly ? undefined : disabled"
    @click="toggle"
    class="relative inline-flex flex-shrink-0 rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-primary-500 focus:ring-offset-2 dark:focus:ring-offset-dark-800"
    :class="[compact ? 'h-5 w-9' : 'h-6 w-11',
      readOnly ? 'cursor-default' : 'cursor-pointer disabled:cursor-not-allowed disabled:opacity-50',
      modelValue ? (compact ? 'bg-primary-500' : 'bg-primary-600') : 'bg-gray-200 dark:bg-dark-600',
      compact && !readOnly ? (modelValue ? 'hover:bg-primary-600' : 'hover:bg-gray-300 dark:hover:bg-dark-500') : '']"
    :role="readOnly ? 'img' : 'switch'"
    :aria-checked="readOnly ? undefined : modelValue"
    :aria-label="label"
    :title="label"
  >
    <span
      class="pointer-events-none inline-block transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out"
      :class="[compact ? 'h-4 w-4' : 'h-5 w-5', modelValue ? (compact ? 'translate-x-4' : 'translate-x-5') : 'translate-x-0']"
    />
  </component>
</template>

<script setup lang="ts">
const props = defineProps<{
  modelValue: boolean
  compact?: boolean
  readOnly?: boolean
  disabled?: boolean
  label?: string
}>()

const emit = defineEmits<{
  (e: 'update:modelValue', value: boolean): void
}>()

function toggle() {
  if (props.readOnly || props.disabled) return
  emit('update:modelValue', !props.modelValue)
}
</script>
