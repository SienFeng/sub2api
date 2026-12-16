import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import UserPromptRecords from '../components/UserPromptRecords.vue'

const mocks = vi.hoisted(() => ({
  getConfig: vi.fn(), updateConfig: vi.fn(), getStatus: vi.fn(), listPromptRecords: vi.fn(), getPromptRecord: vi.fn(),
  showSuccess: vi.fn(), showError: vi.fn(),
}))
vi.mock('@/api/admin/riskControl', () => ({ default: mocks }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showSuccess: mocks.showSuccess, showError: mocks.showError }) }))
vi.mock('vue-i18n', async () => ({
  ...(await vi.importActual<typeof import('vue-i18n')>('vue-i18n')),
  useI18n: () => ({ locale: { value: 'en' }, t: (key: string) => key }),
}))

const record = {
  id: 9, user_id: 7, user_email: 'a@example.com', api_key_id: 1, api_key_name: 'k', group_name: '', endpoint: '/v1/responses',
  provider: 'openai', model: 'gpt-5', request_id: 'r', record_date: '2026-12-16', content_bytes: 5, truncated: false,
  preview: 'line1 line2', hit_count: 3, created_at: '2026-12-16T00:00:00Z', last_seen_at: '2026-12-16T00:00:00Z',
}
const mountView = async () => {
  const wrapper = mount(UserPromptRecords, {
    global: { stubs: { Pagination: true, BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /></div>' } } },
  })
  await flushPromises()
  return wrapper
}

describe('UserPromptRecords', () => {
  beforeEach(() => {
    Object.values(mocks).forEach((mock) => mock.mockReset())
    mocks.getConfig.mockResolvedValue({ prompt_record_enabled: false, prompt_record_retention_days: 7 })
    mocks.getStatus.mockResolvedValue({ prompt_record: { written: 0, dropped: 0, errors: 0, last_cleanup_deleted: 0 } })
    mocks.listPromptRecords.mockResolvedValue({ items: [record], total: 1, page: 1, page_size: 20, pages: 1 })
    mocks.getPromptRecord.mockResolvedValue({ ...record, content: 'line1\nline2' })
    mocks.updateConfig.mockImplementation(async (payload) => payload)
  })

  it('saves only the recording fields and rejects invalid retention', async () => {
    const wrapper = await mountView()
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

  it('filters by user and opens the full content', async () => {
    const wrapper = await mountView()
    await wrapper.get('[data-test="record-9"] button').trigger('click')
    await flushPromises()
    expect(mocks.listPromptRecords).toHaveBeenLastCalledWith(expect.objectContaining({ search: '7', page: 1 }))
    await wrapper.get('[data-test="record-view-9"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-test="record-content"]').element.textContent).toBe('line1\nline2')
  })

  it('distinguishes a load failure from an empty list', async () => {
    mocks.listPromptRecords.mockRejectedValue(new Error('boom'))
    const failed = await mountView()
    expect(failed.find('[role="alert"]').exists()).toBe(true)
    expect(failed.find('[data-test="record-empty"]').exists()).toBe(false)
    mocks.listPromptRecords.mockResolvedValue({ items: [], total: 0, page: 1, page_size: 20, pages: 0 })
    const empty = await mountView()
    expect(empty.get('[data-test="record-empty"]').text()).toContain('emptyDisabled')
  })
})
