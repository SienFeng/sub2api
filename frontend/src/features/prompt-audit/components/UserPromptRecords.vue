<template>
  <section aria-labelledby="prompt-records-title" class="py-6">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div>
        <h2 id="prompt-records-title" class="text-base font-semibold text-gray-950 dark:text-white">{{ t('admin.promptAudit.records.title') }}</h2>
        <p class="mt-1 max-w-3xl text-sm text-gray-500 dark:text-dark-300">{{ t('admin.promptAudit.records.description') }}</p>
      </div>
      <div class="flex flex-wrap items-center gap-3">
        <span v-if="saved" class="badge" :class="saved.enabled ? 'badge-success' : 'badge-gray'" data-test="record-state">
          {{ saved.enabled ? t('admin.promptAudit.records.statusOn', { days: saved.days }) : t('admin.promptAudit.records.statusOff') }}
        </span>
        <button type="button" class="btn btn-secondary btn-sm" :aria-expanded="settingsOpen" :aria-controls="settingsOpen ? 'prompt-record-settings' : undefined" data-test="record-settings-toggle" @click="settingsOpen = !settingsOpen">
          <Icon name="cog" size="sm" />{{ t('admin.promptAudit.records.settings') }}
        </button>
      </div>
    </div>

    <div v-if="configError" role="alert" class="mt-5 flex flex-wrap items-center justify-between gap-3 rounded-lg bg-red-50 px-4 py-3 text-sm text-red-700 dark:bg-red-950/30 dark:text-red-300">
      <span>{{ configError }}</span>
      <button type="button" class="btn btn-secondary btn-sm" @click="loadSettings">{{ t('admin.promptAudit.actions.retry') }}</button>
    </div>
    <div v-if="settingsOpen" id="prompt-record-settings" class="mt-5 rounded-xl border border-gray-200 p-4 dark:border-dark-700/60">
      <form v-if="!configError" class="mb-4 border-b border-gray-200 pb-4 dark:border-dark-700/60" data-test="record-settings" @submit.prevent="saveSettings">
        <div class="flex flex-wrap items-end gap-x-8 gap-y-4">
          <div class="flex h-10 items-center gap-3">
            <Toggle v-model="form.enabled" :aria-label="t('admin.promptAudit.records.enabled')" :disabled="!saved" data-test="record-enabled" />
            <span class="text-sm text-gray-700 dark:text-dark-200">{{ t('admin.promptAudit.records.enabled') }}</span>
          </div>
          <label class="text-xs text-gray-600 dark:text-dark-200">
            <span class="block">{{ t('admin.promptAudit.records.retentionDays') }}</span>
            <input
              v-model.number="form.days"
              type="number" min="1" :max="MAX_RETENTION_DAYS" step="1" required
              class="input mt-1 w-40" data-test="record-days" :disabled="!saved"
              :aria-invalid="!daysValid" aria-describedby="record-days-hint"
            />
          </label>
          <button type="submit" class="btn btn-primary" data-test="record-save" :disabled="!dirty || !daysValid || saving">
            {{ saving ? t('common.saving') : t('common.save') }}
          </button>
        </div>
        <p id="record-days-hint" class="mt-3 text-xs" :class="daysValid ? 'text-gray-500 dark:text-dark-300' : 'text-red-600 dark:text-red-300'">
          {{ daysValid ? t('admin.promptAudit.records.retentionHint') : t('admin.promptAudit.records.retentionInvalid', { max: MAX_RETENTION_DAYS }) }}
        </p>
        <p v-if="status" class="mt-1 text-xs text-gray-500 dark:text-dark-300" data-test="record-status">
          {{ status.last_cleanup_at
            ? t('admin.promptAudit.records.lastCleanup', { time: formatDate(status.last_cleanup_at), count: status.last_cleanup_deleted })
            : t('admin.promptAudit.records.noCleanup') }}
        </p>
      </form>
      <div>
        <button type="button" class="btn btn-danger btn-sm" data-test="record-clear-all" :disabled="clearing" @click="clearConfirmOpen = true">
          {{ clearing ? t('admin.promptAudit.records.clearing') : t('admin.promptAudit.records.clearAll') }}
        </button>
      </div>
    </div>
    <p v-if="status && (status.dropped > 0 || status.errors > 0)" role="status" class="mt-3 text-xs text-amber-700 dark:text-amber-300">
      {{ t('admin.promptAudit.records.lost', { dropped: status.dropped, errors: status.errors }) }}
    </p>

    <p v-if="saved && !saved.enabled" role="status" class="mt-4 rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-900 dark:border-amber-900/70 dark:bg-amber-950/30 dark:text-amber-200" data-test="record-disabled">{{ t('admin.promptAudit.records.emptyDisabled') }}</p>

    <PromptConversations ref="workspace" class="mt-5" />
    <ConfirmDialog
      :show="clearConfirmOpen"
      :title="t('admin.promptAudit.records.clearConfirmTitle')"
      :message="t('admin.promptAudit.records.clearConfirmMessage')"
      :confirm-text="t('admin.promptAudit.records.clearConfirmAction')"
      danger
      @confirm="confirmClearAll"
      @cancel="clearConfirmOpen = false"
    />
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import Toggle from '@/components/common/Toggle.vue'
import Icon from '@/components/icons/Icon.vue'
import riskControlAPI from '@/api/admin/riskControl'
import type { ContentModerationConfig, UserPromptRecordStatus } from '@/api/admin/riskControl'
import { useAppStore } from '@/stores/app'
import { extractApiErrorMessage } from '@/utils/apiError'
import PromptConversations from './records/PromptConversations.vue'

const MAX_RETENTION_DAYS = 3650

const { t, locale } = useI18n()
const appStore = useAppStore()

const saved = ref<{ enabled: boolean; days: number } | null>(null)
const form = reactive<{ enabled: boolean; days: number | '' }>({ enabled: false, days: 7 })
const status = ref<UserPromptRecordStatus | null>(null)
const configError = ref('')
const saving = ref(false)
const daysValid = computed(() => Number.isInteger(form.days) && Number(form.days) >= 1 && Number(form.days) <= MAX_RETENTION_DAYS)
const dirty = computed(() => saved.value !== null && (form.enabled !== saved.value.enabled || form.days !== saved.value.days))

const settingsOpen = ref(false)
const workspace = ref<InstanceType<typeof PromptConversations> | null>(null)
const clearConfirmOpen = ref(false)
const clearing = ref(false)

function applySettings(config: ContentModerationConfig) {
  saved.value = { enabled: config.prompt_record_enabled, days: config.prompt_record_retention_days }
  Object.assign(form, saved.value)
}

async function loadSettings() {
  configError.value = ''
  try {
    const [config, runtime] = await Promise.all([riskControlAPI.getConfig(), riskControlAPI.getStatus()])
    applySettings(config)
    status.value = runtime.prompt_record
  } catch (error) {
    configError.value = extractApiErrorMessage(error, t('admin.promptAudit.records.loadSettingsFailed'))
  }
}

async function saveSettings() {
  if (!dirty.value || !daysValid.value || saving.value) return
  saving.value = true
  try {
    // 只提交本页的两个字段，避免覆盖风控中心的其他配置。
    applySettings(await riskControlAPI.updateConfig({
      prompt_record_enabled: form.enabled,
      prompt_record_retention_days: Number(form.days),
    }))
    appStore.showSuccess(t('admin.promptAudit.records.saved'))
  } catch (error) {
    appStore.showError(extractApiErrorMessage(error, t('admin.promptAudit.errors.saveConfig')))
  } finally {
    saving.value = false
  }
}

// 删除全部记录不跟筛选走；删除中途失败时也可能已删掉一部分，所以成功与失败都从头重新加载。
async function confirmClearAll() {
  clearConfirmOpen.value = false
  if (clearing.value) return
  clearing.value = true
  try {
    const result = await riskControlAPI.clearPromptRecords()
    appStore.showSuccess(t('admin.promptAudit.records.cleared', { count: result.deleted }))
  } catch (error) {
    appStore.showError(extractApiErrorMessage(error, t('admin.promptAudit.records.clearFailed')))
  } finally {
    clearing.value = false
    void workspace.value?.reload()
  }
}

function formatDate(value: string): string {
  return new Intl.DateTimeFormat(locale.value, { dateStyle: 'medium', timeStyle: 'medium' }).format(new Date(value))
}

onMounted(() => {
  void loadSettings()
})
</script>
