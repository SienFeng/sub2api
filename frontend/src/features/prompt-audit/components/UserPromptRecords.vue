<template>
  <section aria-labelledby="prompt-records-title" class="py-6">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div>
        <h2 id="prompt-records-title" class="text-base font-semibold text-gray-950 dark:text-white">{{ t('admin.promptAudit.records.title') }}</h2>
        <p class="mt-1 max-w-3xl text-sm text-gray-500 dark:text-dark-300">{{ t('admin.promptAudit.records.description') }}</p>
      </div>
      <button type="button" class="btn btn-danger btn-sm" data-test="record-clear-all" :disabled="clearing" @click="clearConfirmOpen = true">
        {{ clearing ? t('admin.promptAudit.records.clearing') : t('admin.promptAudit.records.clearAll') }}
      </button>
    </div>

    <div v-if="configError" role="alert" class="mt-5 flex flex-wrap items-center justify-between gap-3 rounded-lg bg-red-50 px-4 py-3 text-sm text-red-700 dark:bg-red-950/30 dark:text-red-300">
      <span>{{ configError }}</span>
      <button type="button" class="btn btn-secondary btn-sm" @click="loadSettings">{{ t('admin.promptAudit.actions.retry') }}</button>
    </div>
    <form v-else class="mt-5 rounded-xl border border-gray-200 p-4 dark:border-dark-700/60" data-test="record-settings" @submit.prevent="saveSettings">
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
      <p v-if="status && (status.dropped > 0 || status.errors > 0)" role="status" class="mt-1 text-xs text-amber-700 dark:text-amber-300">
        {{ t('admin.promptAudit.records.lost', { dropped: status.dropped, errors: status.errors }) }}
      </p>
    </form>

    <form class="mt-5 grid gap-3 sm:grid-cols-2 lg:grid-cols-4" @submit.prevent="search">
      <label class="text-xs text-gray-600 dark:text-dark-200">
        <span>{{ t('admin.promptAudit.records.user') }}</span>
        <input v-model.trim="filters.search" type="text" class="input mt-1 w-full" :placeholder="t('admin.promptAudit.records.userPlaceholder')" data-test="record-search" />
      </label>
      <label class="text-xs text-gray-600 dark:text-dark-200">
        <span>{{ t('admin.promptAudit.records.dateFrom') }}</span>
        <input v-model="filters.date_from" type="date" class="input mt-1 w-full" :max="filters.date_to || undefined" />
      </label>
      <label class="text-xs text-gray-600 dark:text-dark-200">
        <span>{{ t('admin.promptAudit.records.dateTo') }}</span>
        <input v-model="filters.date_to" type="date" class="input mt-1 w-full" :min="filters.date_from || undefined" />
      </label>
      <div class="flex items-end gap-2">
        <button type="submit" class="btn btn-primary">{{ t('common.search') }}</button>
        <button type="button" class="btn btn-ghost" @click="resetFilters">{{ t('common.reset') }}</button>
      </div>
    </form>

    <div v-if="listError" role="alert" class="mt-4 rounded-lg bg-red-50 px-4 py-3 text-sm text-red-700 dark:bg-red-950/30 dark:text-red-300">{{ listError }}</div>
    <div class="mt-5 overflow-x-auto rounded-xl border border-gray-200 dark:border-dark-700/60">
      <table class="w-full min-w-[960px] text-left text-sm">
        <thead class="bg-gray-50 text-xs uppercase tracking-wide text-gray-500 dark:bg-dark-900/70 dark:text-dark-300">
          <tr>
            <th class="px-3 py-3 font-medium">{{ t('admin.promptAudit.records.lastSeen') }}</th>
            <th class="px-3 py-3 font-medium">{{ t('admin.promptAudit.records.user') }}</th>
            <th class="px-3 py-3 font-medium">{{ t('admin.promptAudit.events.route') }}</th>
            <th class="px-3 py-3 font-medium">{{ t('admin.promptAudit.records.content') }}</th>
            <th class="px-3 py-3 text-right font-medium">{{ t('admin.promptAudit.records.hits') }}</th>
            <th class="px-3 py-3 text-right font-medium">{{ t('admin.promptAudit.common.actions') }}</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-gray-100 bg-white dark:divide-dark-700 dark:bg-transparent">
          <tr v-if="loading"><td colspan="6" class="px-4 py-12 text-center text-gray-500 dark:text-dark-300" aria-busy="true">{{ t('common.loading') }}</td></tr>
          <tr v-else-if="listError"><td colspan="6" class="px-4 py-12 text-center">
            <button type="button" class="btn btn-secondary btn-sm" @click="loadRecords">{{ t('admin.promptAudit.actions.retry') }}</button>
          </td></tr>
          <tr v-else-if="records.length === 0"><td colspan="6" class="px-4 py-12 text-center text-gray-500 dark:text-dark-300" data-test="record-empty">
            {{ saved && !saved.enabled ? t('admin.promptAudit.records.emptyDisabled') : t('admin.promptAudit.records.empty') }}
          </td></tr>
          <tr v-for="record in records" v-else :key="record.id" :data-test="`record-${record.id}`" class="align-top hover:bg-gray-50/70 dark:hover:bg-dark-800/70">
            <td class="whitespace-nowrap px-3 py-3 text-xs text-gray-600 dark:text-dark-300">{{ formatDate(record.last_seen_at) }}</td>
            <td class="max-w-56 px-3 py-3">
              <button type="button" class="block max-w-full truncate text-left text-primary-700 hover:underline dark:text-primary-300" :title="t('admin.promptAudit.records.filterUser', { user: userLabel(record) })" @click="filterByUser(record)">{{ userLabel(record) }}</button>
              <p class="mt-1 truncate text-xs text-gray-500 dark:text-dark-300" :title="record.api_key_name">#{{ record.user_id }} · {{ record.api_key_name || '—' }}</p>
            </td>
            <td class="max-w-56 px-3 py-3">
              <p class="truncate text-gray-900 dark:text-white" :title="record.endpoint">{{ record.endpoint || '—' }}</p>
              <p class="mt-1 truncate text-xs text-gray-500 dark:text-dark-300" :title="record.model">{{ record.model || '—' }}</p>
            </td>
            <td class="min-w-72 max-w-md px-3 py-3"><p class="line-clamp-2 break-words text-gray-700 dark:text-dark-200">{{ record.preview || '—' }}</p></td>
            <td class="px-3 py-3 text-right tabular-nums text-gray-600 dark:text-dark-300">{{ record.hit_count }}</td>
            <td class="whitespace-nowrap px-3 py-3 text-right">
              <button type="button" class="btn btn-ghost btn-sm" :data-test="`record-view-${record.id}`" @click="openRecord(record.id)">{{ t('common.view') }}</button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
    <Pagination v-if="total > 0" :total="total" :page="page" :page-size="pageSize" @update:page="changePage" @update:page-size="changePageSize" />

    <BaseDialog :show="detailOpen" :title="t('admin.promptAudit.records.detailTitle')" width="wide" @close="closeRecord">
      <div v-if="!detail" class="py-12 text-center text-sm text-gray-500 dark:text-dark-300" aria-busy="true">{{ t('common.loading') }}</div>
      <div v-else>
        <dl class="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-2 text-sm text-gray-900 dark:text-white">
          <dt class="text-gray-500 dark:text-dark-300">{{ t('admin.promptAudit.records.user') }}</dt><dd class="break-all">{{ userLabel(detail) }} (#{{ detail.user_id }})</dd>
          <dt class="text-gray-500 dark:text-dark-300">{{ t('admin.promptAudit.events.apiKey') }}</dt><dd class="break-all">{{ detail.api_key_name || '—' }}</dd>
          <dt class="text-gray-500 dark:text-dark-300">{{ t('admin.promptAudit.events.route') }}</dt><dd class="break-all">{{ detail.endpoint || '—' }} · {{ detail.model || '—' }}</dd>
          <dt class="text-gray-500 dark:text-dark-300">{{ t('admin.promptAudit.records.firstSeen') }}</dt><dd>{{ formatDate(detail.created_at) }}</dd>
          <dt class="text-gray-500 dark:text-dark-300">{{ t('admin.promptAudit.records.lastSeen') }}</dt><dd>{{ formatDate(detail.last_seen_at) }}</dd>
          <dt class="text-gray-500 dark:text-dark-300">{{ t('admin.promptAudit.events.requestId') }}</dt><dd class="break-all font-mono">{{ detail.request_id || '—' }}</dd>
        </dl>
        <p v-if="detail.truncated" role="status" class="mt-4 text-sm text-amber-700 dark:text-amber-300">{{ t('admin.promptAudit.records.truncated') }}</p>
        <pre class="mt-4 max-h-[min(50vh,30rem)] overflow-auto whitespace-pre-wrap break-words rounded-lg bg-gray-50 p-4 text-sm text-gray-700 dark:bg-dark-900 dark:text-dark-200" tabindex="0" data-test="record-content">{{ detail.content }}</pre>
      </div>
    </BaseDialog>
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
import BaseDialog from '@/components/common/BaseDialog.vue'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import Pagination from '@/components/common/Pagination.vue'
import Toggle from '@/components/common/Toggle.vue'
import riskControlAPI from '@/api/admin/riskControl'
import type { ContentModerationConfig, UserPromptRecord, UserPromptRecordStatus } from '@/api/admin/riskControl'
import { useAppStore } from '@/stores/app'
import { extractApiErrorMessage } from '@/utils/apiError'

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

const filters = reactive({ search: '', date_from: '', date_to: '' })
const applied = ref({ ...filters })
const records = ref<UserPromptRecord[]>([])
const total = ref(0)
const page = ref(1)
const pageSize = ref(20)
const loading = ref(false)
const listError = ref('')
const detailOpen = ref(false)
const detail = ref<UserPromptRecord | null>(null)
const clearConfirmOpen = ref(false)
const clearing = ref(false)
let listRequest = 0
let detailRequest = 0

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

async function loadRecords() {
  const request = ++listRequest
  loading.value = true
  listError.value = ''
  try {
    const result = await riskControlAPI.listPromptRecords({
      page: page.value,
      page_size: pageSize.value,
      search: applied.value.search || undefined,
      date_from: applied.value.date_from || undefined,
      date_to: applied.value.date_to || undefined,
    })
    if (request !== listRequest) return
    records.value = result.items
    total.value = result.total
  } catch (error) {
    if (request === listRequest) listError.value = extractApiErrorMessage(error, t('admin.promptAudit.records.loadFailed'))
  } finally {
    if (request === listRequest) loading.value = false
  }
}

function search() {
  applied.value = { ...filters }
  page.value = 1
  void loadRecords()
}
function resetFilters() {
  Object.assign(filters, { search: '', date_from: '', date_to: '' })
  search()
}
function filterByUser(record: UserPromptRecord) {
  filters.search = String(record.user_id)
  search()
}
function changePage(value: number) { page.value = value; void loadRecords() }
function changePageSize(value: number) { pageSize.value = value; page.value = 1; void loadRecords() }

async function openRecord(id: number) {
  const request = ++detailRequest
  detail.value = null
  detailOpen.value = true
  try {
    const record = await riskControlAPI.getPromptRecord(id)
    if (request === detailRequest) detail.value = record
  } catch (error) {
    if (request !== detailRequest) return
    detailOpen.value = false
    appStore.showError(extractApiErrorMessage(error, t('admin.promptAudit.records.loadDetailFailed')))
  }
}
function closeRecord() {
  detailRequest++
  detailOpen.value = false
}

// 删除全部记录不跟筛选走；删除中途失败时也可能已删掉一部分，所以成功与失败都回到第一页重新加载。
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
    page.value = 1
    void loadRecords()
  }
}

function userLabel(record: UserPromptRecord): string {
  return record.user_email || `#${record.user_id}`
}
function formatDate(value: string): string {
  return new Intl.DateTimeFormat(locale.value, { dateStyle: 'medium', timeStyle: 'medium' }).format(new Date(value))
}

onMounted(() => {
  void loadSettings()
  void loadRecords()
})
</script>
