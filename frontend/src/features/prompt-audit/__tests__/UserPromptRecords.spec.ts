import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import UserPromptRecords from '../components/UserPromptRecords.vue'

const mocks = vi.hoisted(() => ({
  getConfig: vi.fn(), updateConfig: vi.fn(), getStatus: vi.fn(), listPromptUsers: vi.fn(), listPromptConversations: vi.fn(),
  listPromptMessages: vi.fn(), getPromptRecord: vi.fn(), copyToClipboard: vi.fn(),
  clearPromptRecords: vi.fn(),
  showSuccess: vi.fn(), showError: vi.fn(),
}))
vi.mock('@/api/admin/riskControl', () => ({ default: mocks }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showSuccess: mocks.showSuccess, showError: mocks.showError }) }))
vi.mock('@/composables/useClipboard', () => ({ useClipboard: () => ({ copyToClipboard: mocks.copyToClipboard }) }))
vi.mock('vue-i18n', async () => ({
  ...(await vi.importActual<typeof import('vue-i18n')>('vue-i18n')),
  useI18n: () => ({ locale: { value: 'en' }, t: (key: string) => key }),
}))

const alice = { user_id: 7, username: 'alice', deleted: false, last_at: '2026-12-16T00:00:00Z', count: 2, auxiliary_count: 0 }
const bob = { user_id: 8, username: '', deleted: false, last_at: '2026-12-15T00:00:00Z', count: 1, auxiliary_count: 0 }
const conversation = { session_id: 's1', title: 'first words', last_at: '2026-12-16T00:00:00Z', count: 2, auxiliary_count: 0 }
const record = {
  id: 9, user_id: 7, api_key_id: 1, api_key_name: 'k', group_name: '', endpoint: '/v1/responses', provider: 'openai', model: 'gpt-5',
  request_id: 'r', session_id: 's1', source: 'user', record_date: '2026-12-16', content: 'line1\nline2', content_clipped: false,
  has_context: true, content_bytes: 5, truncated: false, preview: 'line1 line2', hit_count: 3,
  created_at: '2026-12-16T00:00:00.123456Z', last_seen_at: '2026-12-16T00:00:00Z',
}
const pageOf = (items: unknown[]) => ({ items, total: items.length, page: 1, page_size: 50, pages: 1 })
const mountView = async () => {
  const wrapper = mount(UserPromptRecords, {
    global: {
      stubs: {
        BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /></div>' },
        ConfirmDialog: {
          props: ['show', 'message'],
          emits: ['confirm', 'cancel'],
          template: '<div v-if="show" data-test="clear-confirm">{{ message }}<button data-test="clear-yes" @click="$emit(\'confirm\')" /><button data-test="clear-no" @click="$emit(\'cancel\')" /></div>',
        },
      },
    },
  })
  await flushPromises()
  return wrapper
}

describe('UserPromptRecords', () => {
  beforeEach(() => {
    Object.values(mocks).forEach((mock) => mock.mockReset())
    mocks.getConfig.mockResolvedValue({ prompt_record_enabled: false, prompt_record_retention_days: 7 })
    mocks.getStatus.mockResolvedValue({ prompt_record: { written: 0, dropped: 0, errors: 0, last_cleanup_deleted: 0 } })
    mocks.listPromptUsers.mockResolvedValue(pageOf([alice, bob]))
    mocks.listPromptConversations.mockResolvedValue(pageOf([conversation]))
    mocks.listPromptMessages.mockResolvedValue({ items: [record], has_more: false })
    mocks.getPromptRecord.mockResolvedValue({ ...record, client_context: '<environment_context>' })
    mocks.updateConfig.mockImplementation(async (payload) => payload)
  })

  it('saves only the recording fields and rejects invalid retention', async () => {
    const wrapper = await mountView()
    await wrapper.get('[data-test="record-settings-toggle"]').trigger('click')
    const save = wrapper.get('[data-test="record-save"]')
    expect(save.attributes('disabled')).toBeDefined()
    await wrapper.get('[data-test="record-enabled"]').trigger('click')
    await wrapper.get('[data-test="record-days"]').setValue('0')
    expect(save.attributes('disabled')).toBeDefined()
    await wrapper.get('[data-test="record-days"]').setValue('30')
    await wrapper.get('[data-test="record-settings"]').trigger('submit')
    await flushPromises()
    expect(mocks.updateConfig).toHaveBeenCalledWith({ prompt_record_enabled: true, prompt_record_retention_days: 30 })
    expect(mocks.showSuccess).toHaveBeenCalled()
  })

  it('opens the most recent user and conversation, showing names instead of emails', async () => {
    const wrapper = await mountView()
    expect(mocks.listPromptConversations).toHaveBeenCalledWith(expect.objectContaining({ user_id: 7, include_auxiliary: false }))
    expect(mocks.listPromptMessages).toHaveBeenCalledWith(expect.objectContaining({ user_id: 7, session_id: 's1' }))
    expect(wrapper.get('[data-test="message-text-9"]').element.textContent).toBe('line1\nline2')
    expect(wrapper.get('[data-test="user-7"]').text()).toContain('alice')
    expect(wrapper.get('[data-test="user-8"]').text()).toContain('userFallback')
    expect(wrapper.text()).not.toContain('@')
  })

  it('shows user text as plain text', async () => {
    mocks.listPromptMessages.mockResolvedValue({ items: [{ ...record, content: '<img src=x onerror=alert(1)>' }], has_more: false })
    const wrapper = await mountView()
    expect(wrapper.find('img').exists()).toBe(false)
    expect(wrapper.get('[data-test="message-text-9"]').text()).toBe('<img src=x onerror=alert(1)>')
  })

  it('loads the client context only when asked and folds background requests', async () => {
    mocks.listPromptMessages.mockResolvedValue({ items: [record, { ...record, id: 10, source: 'auxiliary', content: 'history' }], has_more: false })
    const wrapper = await mountView()
    expect(wrapper.find('[data-test="message-text-10"]').exists()).toBe(false)
    await wrapper.get('[data-test="message-toggle-10"]').trigger('click')
    expect(wrapper.get('[data-test="message-text-10"]').text()).toBe('history')
    expect(mocks.getPromptRecord).not.toHaveBeenCalled()
    await wrapper.get('[data-test="message-context-9"]').trigger('click')
    await flushPromises()
    expect(mocks.getPromptRecord).toHaveBeenCalledWith(9)
    expect(wrapper.get('[data-test="message-context-text-9"]').text()).toBe('<environment_context>')
  })

  it('expands and copies the complete text when the list only has the beginning', async () => {
    mocks.listPromptMessages.mockResolvedValue({ items: [{ ...record, content: 'begin', content_clipped: true }], has_more: false })
    mocks.getPromptRecord.mockResolvedValue({ ...record, content: 'begin and end' })
    const wrapper = await mountView()
    await wrapper.get('[data-test="message-copy-9"]').trigger('click')
    await flushPromises()
    expect(mocks.copyToClipboard).toHaveBeenCalledWith('begin and end')
    await wrapper.get('[data-test="message-expand-9"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-test="message-text-9"]').text()).toBe('begin and end')
  })

  it('pages backwards from the oldest loaded message', async () => {
    mocks.listPromptMessages.mockResolvedValueOnce({ items: [record], has_more: true })
      .mockResolvedValueOnce({ items: [{ ...record, id: 5, content: 'older' }], has_more: false })
    const wrapper = await mountView()
    await wrapper.get('[data-test="messages-older"]').trigger('click')
    await flushPromises()
    expect(mocks.listPromptMessages).toHaveBeenLastCalledWith(expect.objectContaining({ before_id: 9, before_at: record.created_at }))
    expect(wrapper.findAll('article').map((item) => item.attributes('data-test'))).toEqual(['message-5', 'message-9'])
    expect(wrapper.find('[data-test="messages-older"]').exists()).toBe(false)
  })

  it('ignores a slow response for a user that is no longer selected', async () => {
    const wrapper = await mountView()
    let finishBob: (value: unknown) => void = () => {}
    mocks.listPromptConversations.mockImplementationOnce(() => new Promise((resolve) => { finishBob = resolve }))
    await wrapper.get('[data-test="user-8"]').trigger('click')
    await wrapper.get('[data-test="user-7"]').trigger('click')
    await flushPromises()
    finishBob(pageOf([{ ...conversation, session_id: 'bob', title: 'bob words' }]))
    await flushPromises()
    expect(wrapper.find('[data-test="conversation-bob"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="conversation-s1"]').exists()).toBe(true)
  })

  it('searches for another user without disturbing the open conversation', async () => {
    vi.useFakeTimers()
    try {
      const wrapper = await mountView()
      mocks.listPromptConversations.mockClear()
      mocks.listPromptMessages.mockClear()
      mocks.listPromptUsers.mockClear()
      mocks.listPromptUsers.mockResolvedValue(pageOf([bob]))
      const search = wrapper.get('[data-test="record-search"]')
      await search.setValue('b')
      await search.setValue('bo')
      await vi.advanceTimersByTimeAsync(1000)
      expect(mocks.listPromptUsers).toHaveBeenCalledTimes(1)
      expect(mocks.listPromptUsers).toHaveBeenCalledWith(expect.objectContaining({ search: 'bo' }))
      expect(wrapper.find('[data-test="user-7"]').exists()).toBe(false)
      expect(mocks.listPromptConversations).not.toHaveBeenCalled()
      expect(mocks.listPromptMessages).not.toHaveBeenCalled()
      expect(wrapper.find('[data-test="message-9"]').exists()).toBe(true)
    } finally {
      vi.useRealTimers()
    }
  })

  it('still applies a new date when a search overtakes its request', async () => {
    vi.useFakeTimers()
    try {
      const wrapper = await mountView()
      mocks.listPromptUsers.mockImplementationOnce(() => new Promise(() => {}))
      await wrapper.get('[data-test="record-date-from"]').setValue('2026-12-10')
      await wrapper.get('[data-test="record-search"]').setValue('a')
      await vi.advanceTimersByTimeAsync(1000)
      expect(mocks.listPromptConversations).toHaveBeenLastCalledWith(expect.objectContaining({ date_from: '2026-12-10' }))
      expect(mocks.listPromptMessages).toHaveBeenLastCalledWith(expect.objectContaining({ date_from: '2026-12-10' }))
    } finally {
      vi.useRealTimers()
    }
  })

  it('says how much is hidden and shows it when background requests are switched on', async () => {
    mocks.listPromptUsers.mockResolvedValue(pageOf([{ ...alice, count: 0, auxiliary_count: 4 }]))
    mocks.listPromptConversations.mockResolvedValue(pageOf([{ ...conversation, auxiliary_count: 3 }]))
    const wrapper = await mountView()
    expect(wrapper.get('[data-test="user-7"]').text()).toContain('hiddenCount')
    expect(wrapper.get('[data-test="user-7"]').text()).not.toContain('noInput')
    expect(wrapper.get('[data-test="conversation-s1"]').text()).toContain('hiddenCount')
    await wrapper.get('[data-test="record-auxiliary"]').trigger('click')
    await flushPromises()
    expect(mocks.listPromptConversations).toHaveBeenLastCalledWith(expect.objectContaining({ include_auxiliary: true }))
    expect(mocks.listPromptMessages).toHaveBeenLastCalledWith(expect.objectContaining({ include_auxiliary: true }))
    expect(wrapper.get('[data-test="conversation-s1"]').text()).not.toContain('hiddenCount')
  })

  it('ignores a slow response for a conversation that is no longer open and filters by date', async () => {
    mocks.listPromptConversations.mockResolvedValue(pageOf([conversation, { ...conversation, session_id: 's2' }]))
    const wrapper = await mountView()
    let finish: (value: unknown) => void = () => {}
    mocks.listPromptMessages.mockImplementationOnce(() => new Promise((resolve) => { finish = resolve }))
    await wrapper.get('[data-test="conversation-s2"]').trigger('click')
    await wrapper.get('[data-test="conversation-s1"]').trigger('click')
    await flushPromises()
    finish({ items: [{ ...record, id: 20 }], has_more: false })
    await flushPromises()
    expect(wrapper.find('[data-test="message-20"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="message-9"]').exists()).toBe(true)

    await wrapper.get('[data-test="record-date-from"]').setValue('2026-12-10')
    await wrapper.get('[data-test="record-date-from"]').trigger('change')
    await flushPromises()
    for (const list of [mocks.listPromptUsers, mocks.listPromptConversations, mocks.listPromptMessages]) {
      expect(list).toHaveBeenLastCalledWith(expect.objectContaining({ date_from: '2026-12-10' }))
    }
  })

  it('keeps loaded messages when older ones fail, and delete-all when settings fail', async () => {
    mocks.getConfig.mockRejectedValue(new Error('config'))
    mocks.listPromptMessages.mockResolvedValueOnce({ items: [record], has_more: true }).mockRejectedValueOnce(new Error('boom'))
    const wrapper = await mountView()
    await wrapper.get('[data-test="messages-older"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-test="message-9"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('boom')
    await wrapper.get('[data-test="record-settings-toggle"]').trigger('click')
    expect(wrapper.find('[data-test="record-settings"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="record-clear-all"]').exists()).toBe(true)
  })

  it('distinguishes a load failure from an empty list', async () => {
    mocks.listPromptUsers.mockRejectedValue(new Error('boom'))
    const failed = await mountView()
    expect(failed.find('[role="alert"]').exists()).toBe(true)
    expect(failed.find('[data-test="pane-empty"]').exists()).toBe(false)
    mocks.listPromptUsers.mockResolvedValue(pageOf([]))
    const empty = await mountView()
    expect(empty.get('[data-test="pane-empty"]').text()).toContain('noUsers')
    expect(empty.get('[data-test="record-disabled"]').text()).toContain('emptyDisabled')
  })

  it('deletes every record only after an explicit confirmation and reloads from the start', async () => {
    mocks.clearPromptRecords.mockResolvedValue({ deleted: 12 })
    const wrapper = await mountView()
    await wrapper.get('[data-test="record-settings-toggle"]').trigger('click')
    await wrapper.get('[data-test="record-clear-all"]').trigger('click')
    expect(wrapper.get('[data-test="clear-confirm"]').text()).toContain('clearConfirmMessage')
    await wrapper.get('[data-test="clear-no"]').trigger('click')
    expect(wrapper.find('[data-test="clear-confirm"]').exists()).toBe(false)
    expect(mocks.clearPromptRecords).not.toHaveBeenCalled()

    mocks.listPromptUsers.mockClear()
    await wrapper.get('[data-test="record-clear-all"]').trigger('click')
    await wrapper.get('[data-test="clear-yes"]').trigger('click')
    await flushPromises()
    expect(mocks.clearPromptRecords).toHaveBeenCalledTimes(1)
    expect(mocks.clearPromptRecords).toHaveBeenCalledWith()
    expect(mocks.showSuccess).toHaveBeenCalledWith('admin.promptAudit.records.cleared')
    expect(mocks.listPromptUsers).toHaveBeenCalledTimes(1)
    expect(mocks.listPromptUsers).toHaveBeenLastCalledWith(expect.objectContaining({ page: 1 }))
    expect(wrapper.find('[data-test="clear-confirm"]').exists()).toBe(false)
  })

  it('reports a failed delete-all and still reloads the list', async () => {
    mocks.clearPromptRecords.mockRejectedValue(new Error('boom'))
    const wrapper = await mountView()
    await wrapper.get('[data-test="record-settings-toggle"]').trigger('click')
    mocks.listPromptUsers.mockClear()
    await wrapper.get('[data-test="record-clear-all"]').trigger('click')
    await wrapper.get('[data-test="clear-yes"]').trigger('click')
    await flushPromises()
    expect(mocks.showError).toHaveBeenCalled()
    expect(mocks.showSuccess).not.toHaveBeenCalled()
    expect(mocks.listPromptUsers).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[data-test="record-clear-all"]').attributes('disabled')).toBeUndefined()
  })
})
