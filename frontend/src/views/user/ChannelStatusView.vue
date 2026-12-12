<template>
  <ChannelStatusV1View v-if="isV1" />
  <ChannelStatusV2View v-else-if="isLegacyV2" />
  <ChannelStatusV3View v-else />
</template>

<script setup lang="ts">
import { computed, defineAsyncComponent } from 'vue'
import { isChannelMonitorV1Mode, isChannelMonitorV2Mode } from '@/utils/featureFlags'
import ChannelStatusV3View from './ChannelStatusV3View.vue'

const ChannelStatusV1View = defineAsyncComponent(() => import('./ChannelStatusV1View.vue'))
const ChannelStatusV2View = defineAsyncComponent(() => import('./ChannelStatusV2View.vue'))

const isV1 = computed(() => isChannelMonitorV1Mode())
// Keep V2 available as a low-risk rollback/diagnostic view without another backend flag.
const isLegacyV2 = computed(() => isChannelMonitorV2Mode() && new URLSearchParams(window.location.search).get('monitor_view') === 'v2')
</script>
