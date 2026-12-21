<template>
  <div>
    <div class="mb-3 flex flex-wrap items-center gap-x-4 gap-y-3">
      <label class="flex items-center gap-2 text-sm text-gray-700 dark:text-dark-200">
        <span>{{ t('admin.promptAudit.records.dateFrom') }}</span>
        <input v-model="dates.date_from" type="date" class="input !w-40 !py-2" :max="dates.date_to || undefined" data-test="record-date-from" @change="loadUsers()" />
      </label>
      <label class="flex items-center gap-2 text-sm text-gray-700 dark:text-dark-200">
        <span>{{ t('admin.promptAudit.records.dateTo') }}</span>
        <input v-model="dates.date_to" type="date" class="input !w-40 !py-2" :min="dates.date_from || undefined" data-test="record-date-to" @change="loadUsers()" />
      </label>
      <button v-if="dates.date_from || dates.date_to" type="button" class="btn btn-ghost" @click="resetDates">{{ t('common.reset') }}</button>
      <div class="flex h-10 items-center gap-2.5 sm:ml-auto" :title="t('admin.promptAudit.records.showAuxiliaryHint')">
        <Toggle v-model="includeAuxiliary" :aria-label="t('admin.promptAudit.records.showAuxiliary')" data-test="record-auxiliary" />
        <span class="text-sm text-gray-700 dark:text-dark-200">{{ t('admin.promptAudit.records.showAuxiliary') }}</span>
      </div>
      <button type="button" class="btn btn-secondary" :disabled="users.loading" data-test="record-refresh" @click="loadUsers()">
        <Icon name="refresh" size="sm" />{{ t('common.refresh') }}
      </button>
    </div>

    <div ref="workspace" class="grid h-[calc(100dvh-9rem)] min-h-[32rem] overflow-hidden rounded-2xl border border-gray-200 bg-white dark:border-dark-700 dark:bg-dark-900 xl:grid-cols-[15rem_19rem_minmax(0,1fr)]">
      <!-- 用户 -->
      <section :class="[paneClass, step === 'users' ? 'flex' : 'hidden xl:flex']" aria-labelledby="prompt-users-title">
        <div class="flex h-16 shrink-0 flex-col justify-center border-b border-gray-200 px-3 dark:border-dark-700">
          <h3 id="prompt-users-title" class="sr-only">{{ t('admin.promptAudit.records.users') }}</h3>
          <form class="relative" role="search" @submit.prevent="loadUsers(false, true)">
            <Icon name="search" size="sm" class="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-gray-400" />
            <input v-model.trim="search" type="search" class="input !py-2 !pl-9 !pr-3" :placeholder="t('admin.promptAudit.records.userPlaceholder')" :aria-label="t('admin.promptAudit.records.userPlaceholder')" data-test="record-search" @input="searchSoon" />
          </form>
        </div>
        <div class="min-h-0 flex-1 overflow-y-auto p-2" :aria-busy="users.loading">
          <PaneState :loading="users.loading && !users.items.length" :error="users.error" :empty="!users.items.length" :empty-text="t('admin.promptAudit.records.noUsers')" @retry="loadUsers()" />
          <ul v-if="users.items.length" class="space-y-0.5">
            <li v-for="user in users.items" :key="user.user_id">
              <button type="button" :class="rowClass(user.user_id === selectedUser?.user_id)" :aria-current="user.user_id === selectedUser?.user_id" :data-test="`user-${user.user_id}`" @click="openUser(user)">
                <span class="flex h-9 w-9 shrink-0 items-center justify-center rounded-full bg-gray-100 text-sm font-semibold text-gray-600 dark:bg-dark-700 dark:text-dark-200" aria-hidden="true">{{ initial(user) }}</span>
                <span class="min-w-0 flex-1">
                  <span class="flex items-baseline gap-2">
                    <span class="min-w-0 flex-1 truncate text-sm font-medium" :class="user.last_at ? 'text-gray-900 dark:text-white' : 'text-gray-500 dark:text-dark-400'" :title="userName(user)">{{ userName(user) }}</span>
                    <time v-if="user.last_at" class="shrink-0 text-xs tabular-nums text-gray-500 dark:text-dark-400" :datetime="user.last_at">{{ shortTime(user.last_at) }}</time>
                  </span>
                  <span class="mt-0.5 block text-xs text-gray-500 dark:text-dark-400">#{{ user.user_id }} · {{ userSummary(user) }}<template v-if="user.deleted"> · {{ t('admin.promptAudit.records.userDeleted') }}</template></span>
                </span>
              </button>
            </li>
          </ul>
          <button v-if="users.items.length < users.total" type="button" class="btn btn-ghost btn-sm mt-2 w-full" :disabled="users.loading" data-test="users-more" @click="loadUsers(true)">{{ t('admin.promptAudit.records.loadMore') }}</button>
        </div>
      </section>

      <!-- 对话 -->
      <section :class="[paneClass, step === 'conversations' ? 'flex' : 'hidden xl:flex']" aria-labelledby="prompt-conversations-title">
        <div :class="headClass">
          <button type="button" :class="backClass" :aria-label="t('admin.promptAudit.records.backToUsers')" data-test="back-users" @click="step = 'users'"><Icon name="arrowLeft" size="sm" /></button>
          <h3 id="prompt-conversations-title" class="min-w-0 truncate text-sm font-semibold text-gray-900 dark:text-white">{{ selectedUser ? userName(selectedUser) : t('admin.promptAudit.records.conversations') }}</h3>
          <span v-if="selectedUser && conversations.total" class="ml-auto shrink-0 text-xs tabular-nums text-gray-500 dark:text-dark-400">{{ conversations.total }}</span>
        </div>
        <div class="min-h-0 flex-1 overflow-y-auto p-2" :aria-busy="conversations.loading">
          <p v-if="!selectedUser" :class="hintClass">{{ t('admin.promptAudit.records.pickUser') }}</p>
          <template v-else>
            <PaneState :loading="conversations.loading && !conversations.items.length" :error="conversations.error" :empty="!conversations.items.length" :empty-text="includeAuxiliary ? t('admin.promptAudit.records.noConversations') : t('admin.promptAudit.records.noConversationsAuxiliary')" @retry="loadConversations()" />
            <ul v-if="conversations.items.length" class="space-y-0.5">
              <li v-for="conversation in conversations.items" :key="conversation.session_id">
                <button type="button" :class="rowClass(conversation.session_id === selectedConversation?.session_id)" :aria-current="conversation.session_id === selectedConversation?.session_id" :data-test="`conversation-${conversation.session_id || 'none'}`" @click="openConversation(conversation)">
                  <span class="min-w-0 flex-1">
                    <span class="line-clamp-2 break-words text-sm leading-5 text-gray-900 [overflow-wrap:anywhere] dark:text-white">{{ conversationTitle(conversation) }}</span>
                    <span class="mt-1 flex justify-between gap-2 text-xs tabular-nums text-gray-500 dark:text-dark-400">
                      <span>{{ t('admin.promptAudit.records.count', { count: conversation.count + (includeAuxiliary ? conversation.auxiliary_count : 0) }) }}<template v-if="!includeAuxiliary && conversation.auxiliary_count"> · {{ t('admin.promptAudit.records.hiddenCount', { count: conversation.auxiliary_count }) }}</template></span>
                      <time :datetime="conversation.last_at">{{ shortTime(conversation.last_at) }}</time>
                    </span>
                  </span>
                </button>
              </li>
            </ul>
            <button v-if="conversations.items.length < conversations.total" type="button" class="btn btn-ghost btn-sm mt-2 w-full" :disabled="conversations.loading" data-test="conversations-more" @click="loadConversations(true)">{{ t('admin.promptAudit.records.loadMore') }}</button>
          </template>
        </div>
      </section>

      <!-- 聊天记录 -->
      <section class="min-h-0 min-w-0 flex-col" :class="step === 'messages' ? 'flex' : 'hidden xl:flex'" aria-labelledby="prompt-messages-title">
        <div :class="headClass">
          <button type="button" :class="backClass" :aria-label="t('admin.promptAudit.records.backToConversations')" data-test="back-conversations" @click="step = 'conversations'"><Icon name="arrowLeft" size="sm" /></button>
          <div class="min-w-0">
            <h3 id="prompt-messages-title" class="truncate text-sm font-semibold text-gray-900 dark:text-white" :title="selectedConversation ? conversationTitle(selectedConversation) : undefined">{{ selectedConversation ? conversationTitle(selectedConversation) : t('admin.promptAudit.records.messages') }}</h3>
            <p v-if="selectedConversation && !selectedConversation.session_id" class="truncate text-xs text-gray-500 dark:text-dark-400">{{ t('admin.promptAudit.records.unsortedHint') }}</p>
          </div>
        </div>
        <div ref="messagePane" class="min-h-0 flex-1 overflow-y-auto px-4 py-5 sm:px-6" role="region" tabindex="0" :aria-label="t('admin.promptAudit.records.messages')" :aria-busy="messages.loading" data-test="message-pane">
          <p v-if="!selectedConversation" :class="hintClass">{{ t('admin.promptAudit.records.pickConversation') }}</p>
          <template v-else>
            <div v-if="messages.hasMore && messages.items.length" class="mb-5 text-center">
              <button type="button" class="btn btn-secondary btn-sm" :disabled="messages.loading" data-test="messages-older" @click="loadMessages(true)">{{ messages.loading ? t('common.loading') : t('admin.promptAudit.records.loadOlder') }}</button>
            </div>
            <PaneState :loading="messages.loading && !messages.items.length" :error="messages.error" :empty="!messages.items.length" :empty-text="t('admin.promptAudit.records.noMessages')" @retry="loadMessages(messages.items.length > 0)" />
            <div class="max-w-3xl">
              <template v-for="(message, index) in messages.items" :key="message.id">
                <div v-if="index === 0 || dayKey(message.created_at) !== dayKey(messages.items[index - 1].created_at)" class="mb-4 flex items-center gap-3 text-xs font-medium text-gray-500 dark:text-dark-400" :class="index ? 'mt-8' : ''">
                  <span>{{ dayLabel(message.created_at) }}</span><span class="h-px flex-1 bg-gray-200 dark:bg-dark-700" aria-hidden="true"></span>
                </div>
                <PromptMessage :message="message" class="mb-6" @details="openDetails" />
              </template>
            </div>
          </template>
        </div>
      </section>
    </div>

    <BaseDialog :show="detail !== null" :title="t('admin.promptAudit.records.detailTitle')" width="wide" @close="detail = null">
      <dl v-if="detail" class="grid grid-cols-[auto_minmax(0,1fr)] gap-x-6 gap-y-3 text-sm text-gray-900 dark:text-white" data-test="record-detail">
        <template v-for="[label, value, mono] in detailRows" :key="label">
          <dt class="text-gray-500 dark:text-dark-300">{{ label }}</dt>
          <dd class="break-all" :class="mono ? 'font-mono text-xs leading-5' : ''">{{ value || '—' }}</dd>
        </template>
      </dl>
      <p v-if="detail?.truncated" role="status" class="mt-4 text-sm text-amber-700 dark:text-amber-300">{{ t('admin.promptAudit.records.truncated') }}</p>
    </BaseDialog>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Toggle from '@/components/common/Toggle.vue'
import Icon from '@/components/icons/Icon.vue'
import riskControlAPI from '@/api/admin/riskControl'
import type { UserPromptConversation, UserPromptRecord, UserPromptUser } from '@/api/admin/riskControl'
import { extractApiErrorMessage } from '@/utils/apiError'
import PaneState from './PaneState.vue'
import PromptMessage from './PromptMessage.vue'

const PAGE_SIZE = 50
const SEARCH_DELAY_MS = 300

const { t, locale } = useI18n()

const search = ref('')
const dates = reactive({ date_from: '', date_to: '' })
const includeAuxiliary = ref(false)
// 窄屏一次只显示一栏；宽屏三栏同时显示，step 不起作用。
const step = ref<'users' | 'conversations' | 'messages'>('users')
const users = reactive({ items: [] as UserPromptUser[], total: 0, page: 1, loading: false, error: '' })
const conversations = reactive({ items: [] as UserPromptConversation[], total: 0, page: 1, loading: false, error: '' })
const messages = reactive({ items: [] as UserPromptRecord[], hasMore: false, loading: false, error: '' })
const selectedUser = ref<UserPromptUser | null>(null)
const selectedConversation = ref<UserPromptConversation | null>(null)
const detail = ref<UserPromptRecord | null>(null)
const messagePane = ref<HTMLElement | null>(null)
const workspace = ref<HTMLElement | null>(null)
// 各栏只认最后一次请求，避免快速切换时旧结果盖住新选择。
let usersRequest = 0
let conversationsRequest = 0
let messagesRequest = 0
let searchTimer: ReturnType<typeof setTimeout> | undefined

const paneClass = 'min-h-0 min-w-0 flex-col border-gray-200 dark:border-dark-700 xl:border-r'
const headClass = 'flex h-16 shrink-0 items-center gap-2 border-b border-gray-200 px-4 py-2 dark:border-dark-700'
const backClass = '-ml-2 flex h-10 w-10 shrink-0 items-center justify-center rounded-lg text-gray-600 hover:bg-gray-100 focus:outline-none focus-visible:ring-2 focus-visible:ring-primary-500 dark:text-dark-200 dark:hover:bg-dark-800 xl:hidden'
const hintClass = 'px-4 py-16 text-center text-sm text-gray-500 dark:text-dark-400'
function rowClass(active: boolean): string {
  return 'flex w-full items-center gap-3 rounded-xl px-3 py-2.5 text-left transition-colors focus:outline-none focus-visible:ring-2 focus-visible:ring-primary-500 '
    + (active ? 'bg-primary-50 dark:bg-primary-900/30' : 'hover:bg-gray-50 dark:hover:bg-dark-800')
}

const dateParams = () => ({ date_from: dates.date_from || undefined, date_to: dates.date_to || undefined })
function appendUnique<T>(current: T[], next: T[], key: (item: T) => unknown): T[] {
  const seen = new Set(current.map(key))
  return [...current, ...next.filter((item) => !seen.has(key(item)))]
}

// listOnly：找下一个用户时，正在看的对话保持不动；但如果它顶替了还没完成的刷新或改日期，仍要一并重载。
let reloadPending = false
async function loadUsers(more = false, listOnly = false) {
  clearTimeout(searchTimer)
  if (!more && !listOnly) reloadPending = true
  const request = ++usersRequest
  users.loading = true
  users.error = ''
  try {
    const page = more ? users.page + 1 : 1
    const result = await riskControlAPI.listPromptUsers({ page, page_size: PAGE_SIZE, search: search.value || undefined, ...dateParams() })
    if (request !== usersRequest) return
    users.items = more ? appendUnique(users.items, result.items, (item) => item.user_id) : result.items
    users.total = result.total
    users.page = page
    if (more || (listOnly && !reloadPending && selectedUser.value)) return
    reloadPending = false
    // 刷新或筛选后保留原来的选择；第一次进来直接打开最近有输入的用户。
    const current = result.items.find((item) => item.user_id === selectedUser.value?.user_id) ?? selectedUser.value ?? result.items.find((item) => item.last_at)
    if (current) void selectUser(current, current.user_id === selectedUser.value?.user_id)
  } catch (error) {
    if (request !== usersRequest) return
    if (!more) Object.assign(users, { items: [], total: 0 })
    users.error = extractApiErrorMessage(error, t('admin.promptAudit.records.loadFailed'))
  } finally {
    if (request === usersRequest) users.loading = false
  }
}
function searchSoon() {
  clearTimeout(searchTimer)
  searchTimer = setTimeout(() => void loadUsers(false, true), SEARCH_DELAY_MS)
}
function resetDates() {
  Object.assign(dates, { date_from: '', date_to: '' })
  void loadUsers()
}

async function selectUser(user: UserPromptUser, keepConversation = false) {
  selectedUser.value = user
  if (!keepConversation) {
    selectedConversation.value = null
    clearMessages()
    Object.assign(conversations, { items: [], total: 0 })
  }
  await loadConversations()
}
function openUser(user: UserPromptUser) {
  step.value = 'conversations'
  void selectUser(user, user.user_id === selectedUser.value?.user_id)
}

async function loadConversations(more = false) {
  if (!selectedUser.value) return
  const request = ++conversationsRequest
  conversations.loading = true
  conversations.error = ''
  try {
    const page = more ? conversations.page + 1 : 1
    const result = await riskControlAPI.listPromptConversations({ user_id: selectedUser.value.user_id, page, page_size: PAGE_SIZE, include_auxiliary: includeAuxiliary.value, ...dateParams() })
    if (request !== conversationsRequest) return
    conversations.items = more ? appendUnique(conversations.items, result.items, (item) => item.session_id) : result.items
    conversations.total = result.total
    conversations.page = page
    if (more) return
    const selected = selectedConversation.value
    const current = result.items.find((item) => item.session_id === selected?.session_id)
    if (current) {
      selectedConversation.value = current
    } else if (!selected || result.items.length === 0 || result.total <= result.items.length) {
      // 原对话已不在结果里（筛掉或到期删除）；不在第一页时无法断定，保留它。
      selectedConversation.value = result.items[0] ?? null
      clearMessages()
    }
    await loadMessages()
  } catch (error) {
    if (request !== conversationsRequest) return
    if (!more) {
      Object.assign(conversations, { items: [], total: 0 })
      selectedConversation.value = null
      clearMessages()
    }
    conversations.error = extractApiErrorMessage(error, t('admin.promptAudit.records.loadFailed'))
  } finally {
    if (request === conversationsRequest) conversations.loading = false
  }
}
function openConversation(conversation: UserPromptConversation) {
  step.value = 'messages'
  if (conversation.session_id !== selectedConversation.value?.session_id) clearMessages()
  selectedConversation.value = conversation
  void loadMessages()
}

function clearMessages() {
  messagesRequest++
  Object.assign(messages, { items: [], hasMore: false, loading: false, error: '' })
}
async function loadMessages(older = false) {
  if (!selectedUser.value || !selectedConversation.value) return
  const request = ++messagesRequest
  const first = older ? messages.items[0] : undefined
  messages.loading = true
  messages.error = ''
  try {
    const result = await riskControlAPI.listPromptMessages({
      user_id: selectedUser.value.user_id,
      session_id: selectedConversation.value.session_id,
      include_auxiliary: includeAuxiliary.value,
      before_at: first?.created_at,
      before_id: first?.id,
      ...dateParams(),
    })
    if (request !== messagesRequest) return
    const pane = messagePane.value
    const fromBottom = pane ? pane.scrollHeight - pane.scrollTop : 0
    messages.items = first ? [...result.items, ...messages.items] : result.items
    messages.hasMore = result.has_more
    await nextTick()
    // 打开对话时停在最新一条；向前加载时保持正在看的位置不动。
    if (pane && request === messagesRequest) pane.scrollTop = first ? pane.scrollHeight - fromBottom : pane.scrollHeight
  } catch (error) {
    if (request !== messagesRequest) return
    if (!first) Object.assign(messages, { items: [], hasMore: false })
    messages.error = extractApiErrorMessage(error, t('admin.promptAudit.records.loadFailed'))
  } finally {
    if (request === messagesRequest) messages.loading = false
  }
}

function openDetails(message: UserPromptRecord) {
  detail.value = message
}
const detailRows = computed<[string, string, boolean][]>(() => {
  const record = detail.value
  if (!record) return []
  return [
    [t('admin.promptAudit.records.user'), `${selectedUser.value ? userName(selectedUser.value) : ''} (#${record.user_id})`, false],
    [t('admin.promptAudit.events.apiKey'), record.api_key_name, false],
    [t('admin.promptAudit.events.route'), [record.endpoint, record.model].filter(Boolean).join(' · '), false],
    [t('admin.promptAudit.records.firstSeen'), fullTime(record.created_at), false],
    [t('admin.promptAudit.records.lastSeen'), fullTime(record.last_seen_at), false],
    [t('admin.promptAudit.records.requestCount'), String(record.hit_count), false],
    [t('admin.promptAudit.records.sessionId'), record.session_id, true],
    [t('admin.promptAudit.events.requestId'), record.request_id, true],
  ]
})

function userName(user: UserPromptUser): string {
  return user.username.trim() || t('admin.promptAudit.records.userFallback', { id: user.user_id })
}
function userSummary(user: UserPromptUser): string {
  const parts = user.count ? [t('admin.promptAudit.records.count', { count: user.count })] : []
  if (user.auxiliary_count) parts.push(t('admin.promptAudit.records.hiddenCount', { count: user.auxiliary_count }))
  return parts.join(' · ') || t('admin.promptAudit.records.noInput')
}
function initial(user: UserPromptUser): string {
  return (Array.from(user.username.trim())[0] ?? '#').toUpperCase()
}
function conversationTitle(conversation: UserPromptConversation): string {
  if (!conversation.session_id) return t('admin.promptAudit.records.unsorted')
  return conversation.title || t('admin.promptAudit.records.untitled')
}
function format(value: string, options: Intl.DateTimeFormatOptions): string {
  return new Intl.DateTimeFormat(locale.value, options).format(new Date(value))
}
function dayKey(value: string | number): string {
  return new Date(value).toDateString()
}
function shortTime(value: string): string {
  return dayKey(value) === dayKey(Date.now())
    ? format(value, { hour: '2-digit', minute: '2-digit', hour12: false })
    : format(value, { month: 'numeric', day: 'numeric' })
}
function dayLabel(value: string): string {
  const yesterday = new Date()
  yesterday.setDate(yesterday.getDate() - 1)
  if (dayKey(value) === dayKey(Date.now())) return t('admin.promptAudit.records.today')
  if (dayKey(value) === dayKey(yesterday.getTime())) return t('admin.promptAudit.records.yesterday')
  return format(value, { dateStyle: 'full' })
}
function fullTime(value: string): string {
  return format(value, { dateStyle: 'medium', timeStyle: 'medium' })
}

// 窄屏切换栏目时，刚点的按钮会被隐藏；把焦点移到新栏目，键盘和读屏用户才不会丢失位置。
watch(step, async (current) => {
  await nextTick()
  const name = { users: `user-${selectedUser.value?.user_id}`, conversations: 'back-users', messages: 'back-conversations' }[current]
  const target = workspace.value?.querySelector<HTMLElement>(`[data-test="${name}"]`)
  // 宽屏三栏同时可见，返回按钮不显示，焦点留在原处。
  if (target?.offsetParent) target.focus()
})
watch(includeAuxiliary, () => void loadConversations())
onMounted(() => void loadUsers())
onBeforeUnmount(() => clearTimeout(searchTimer))

function reload() {
  selectedUser.value = null
  selectedConversation.value = null
  step.value = 'users'
  conversationsRequest++
  Object.assign(conversations, { items: [], total: 0, loading: false, error: '' })
  clearMessages()
  return loadUsers()
}
defineExpose({ reload })
</script>
