<template>
  <div v-if="error" role="alert" class="m-2 rounded-xl bg-red-50 px-4 py-3 text-sm text-red-700 dark:bg-red-950/30 dark:text-red-300">
    <p>{{ error }}</p>
    <button type="button" class="btn btn-secondary btn-sm mt-3" @click="$emit('retry')">{{ t('admin.promptAudit.actions.retry') }}</button>
  </div>
  <p v-else-if="loading" class="px-4 py-16 text-center text-sm text-gray-500 dark:text-dark-400">{{ t('common.loading') }}</p>
  <p v-else-if="empty" class="px-4 py-16 text-center text-sm leading-6 text-gray-500 dark:text-dark-400" data-test="pane-empty">{{ emptyText }}</p>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'

defineProps<{ loading: boolean; error: string; empty: boolean; emptyText: string }>()
defineEmits<{ retry: [] }>()
const { t } = useI18n()
</script>
