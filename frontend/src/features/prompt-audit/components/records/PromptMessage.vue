<template>
  <article :data-test="`message-${message.id}`">
    <!-- 后台请求和只有附带信息的条目默认收成一行，不和用户的话抢注意力 -->
    <button
      v-if="quiet"
      type="button"
      class="flex w-full items-center gap-2 rounded-lg px-2 py-1.5 text-left text-xs text-gray-500 hover:bg-gray-100 hover:text-gray-700 focus:outline-none focus-visible:ring-2 focus-visible:ring-primary-500 dark:text-dark-400 dark:hover:bg-dark-800 dark:hover:text-dark-200"
      :aria-expanded="opened"
      :data-test="`message-toggle-${message.id}`"
      @click="toggleQuiet"
    >
      <Icon :name="opened ? 'chevronDown' : 'chevronRight'" size="xs" class="shrink-0" />
      <span class="shrink-0">{{ message.content ? t('admin.promptAudit.records.auxiliary') : t('admin.promptAudit.records.contextOnly') }}</span>
      <span v-if="!opened" class="min-w-0 flex-1 truncate">{{ message.preview }}</span>
      <time class="ml-auto shrink-0 tabular-nums" :datetime="message.created_at">{{ time }}</time>
    </button>

    <div v-if="!quiet || opened" :class="quiet ? 'ml-5 mt-1' : ''">
      <header class="mb-1 flex flex-wrap items-center gap-x-3 text-xs text-gray-500 dark:text-dark-400">
        <template v-if="!quiet">
          <time class="tabular-nums" :datetime="message.created_at">{{ time }}</time>
          <span v-if="message.source === 'subagent'" class="badge badge-purple" :title="t('admin.promptAudit.records.subagentHint')">{{ t('admin.promptAudit.records.subagent') }}</span>
        </template>
        <span class="min-w-0 truncate">{{ message.model }}</span>
        <span v-if="message.hit_count > 1" class="tabular-nums" :title="t('admin.promptAudit.records.requestsHint')">{{ t('admin.promptAudit.records.requests', { count: message.hit_count }) }}</span>
        <span class="-ml-1 flex flex-wrap">
          <button v-if="message.content" type="button" :class="actionClass" :disabled="loading" :data-test="`message-copy-${message.id}`" @click="copy">{{ t('admin.promptAudit.records.copy') }}</button>
          <button type="button" :class="actionClass" :data-test="`message-detail-${message.id}`" @click="$emit('details', message)">{{ t('admin.promptAudit.records.details') }}</button>
          <button v-if="message.has_context && message.content" type="button" :class="actionClass" :aria-expanded="contextOpen" :disabled="loading" :data-test="`message-context-${message.id}`" @click="toggleContext">
            {{ contextOpen ? t('admin.promptAudit.records.hideContext') : t('admin.promptAudit.records.showContext') }}
          </button>
        </span>
      </header>

      <div v-if="message.content" class="w-fit max-w-full rounded-2xl rounded-tl-md px-4 py-3" :class="bubbleClass">
        <!-- 内容不可信，只按纯文本显示 -->
        <p
          class="whitespace-pre-wrap break-words [overflow-wrap:anywhere]"
          :class="[message.source === 'user' ? 'text-[15px] leading-7' : 'text-sm leading-6', long && !expanded ? 'line-clamp-[10]' : '']"
          :data-test="`message-text-${message.id}`"
        >{{ expanded && detail ? detail.content : message.content }}</p>
        <button v-if="long" type="button" class="mt-2 text-sm font-medium text-primary-700 hover:underline focus:outline-none focus-visible:ring-2 focus-visible:ring-primary-500 dark:text-primary-300" :aria-expanded="expanded" :disabled="loading" :data-test="`message-expand-${message.id}`" @click="toggleExpanded">
          {{ loading ? t('common.loading') : expanded ? t('admin.promptAudit.records.collapse') : t('admin.promptAudit.records.expand') }}
        </button>
      </div>

      <pre v-if="contextOpen && detail?.client_context" class="mt-2 max-h-80 overflow-auto whitespace-pre-wrap break-words rounded-xl border border-gray-200 bg-gray-50 p-3 font-mono text-xs leading-5 text-gray-600 [overflow-wrap:anywhere] dark:border-dark-700 dark:bg-dark-950/60 dark:text-dark-300" tabindex="0" :data-test="`message-context-text-${message.id}`">{{ detail.client_context }}</pre>
    </div>
  </article>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import riskControlAPI from '@/api/admin/riskControl'
import type { UserPromptRecord } from '@/api/admin/riskControl'
import { useClipboard } from '@/composables/useClipboard'
import { useAppStore } from '@/stores/app'
import { extractApiErrorMessage } from '@/utils/apiError'

const props = defineProps<{ message: UserPromptRecord }>()
defineEmits<{ details: [message: UserPromptRecord] }>()

const { t, locale } = useI18n()
const appStore = useAppStore()
const { copyToClipboard } = useClipboard()

const opened = ref(false)
const expanded = ref(false)
const contextOpen = ref(false)
const loading = ref(false)
const detail = ref<UserPromptRecord | null>(null)

const quiet = computed(() => props.message.source === 'auxiliary' || !props.message.content)
const long = computed(() => props.message.content_clipped || props.message.content.length > 600 || props.message.content.split('\n').length > 10)
const time = computed(() => new Intl.DateTimeFormat(locale.value, { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false }).format(new Date(props.message.created_at)))
const bubbleClass = computed(() => props.message.source === 'user'
  ? 'bg-primary-50 text-gray-900 ring-1 ring-inset ring-primary-100 dark:bg-primary-900/30 dark:text-gray-100 dark:ring-primary-800/50'
  : 'bg-gray-50 text-gray-700 ring-1 ring-inset ring-gray-200 dark:bg-dark-800/60 dark:text-dark-200 dark:ring-dark-700')
const actionClass = 'rounded-md px-1.5 py-1 text-gray-500 hover:bg-gray-100 hover:text-gray-800 focus:outline-none focus-visible:ring-2 focus-visible:ring-primary-500 disabled:opacity-50 dark:text-dark-400 dark:hover:bg-dark-800 dark:hover:text-gray-100'

async function loadDetail(): Promise<UserPromptRecord | null> {
  if (detail.value) return detail.value
  if (loading.value) return null
  loading.value = true
  try {
    detail.value = await riskControlAPI.getPromptRecord(props.message.id)
  } catch (error) {
    appStore.showError(extractApiErrorMessage(error, t('admin.promptAudit.records.loadDetailFailed')))
  } finally {
    loading.value = false
  }
  return detail.value
}

async function toggleExpanded() {
  if (!expanded.value && props.message.content_clipped && !(await loadDetail())) return
  expanded.value = !expanded.value
}
async function toggleContext() {
  if (!contextOpen.value && !(await loadDetail())) return
  contextOpen.value = !contextOpen.value
}
async function toggleQuiet() {
  opened.value = !opened.value
  // 没有正文的条目，展开就是为了看附带信息。
  if (opened.value && !props.message.content && (await loadDetail())) contextOpen.value = true
}
async function copy() {
  const full = props.message.content_clipped ? await loadDetail() : props.message
  if (full) await copyToClipboard(full.content)
}
</script>
