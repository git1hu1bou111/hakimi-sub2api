<template>
  <nav :aria-label="t('admin.users.title')" class="user-management-tabs">
    <RouterLink to="/admin/users">{{ t('admin.balanceRegister.users') }}</RouterLink>
    <RouterLink to="/admin/users/balance-register">{{ t('admin.balanceRegister.title') }}</RouterLink>
  </nav>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
const { t } = useI18n()
</script>

<style scoped>
.user-management-tabs { @apply flex flex-wrap gap-1 border-b border-gray-200 dark:border-dark-700; }
a { @apply border-b-2 border-transparent px-3 py-2 text-sm font-medium text-gray-500 hover:text-primary-600 dark:text-dark-300; }
a.router-link-exact-active { @apply border-primary-500 text-primary-700 dark:text-primary-400; }
</style>
