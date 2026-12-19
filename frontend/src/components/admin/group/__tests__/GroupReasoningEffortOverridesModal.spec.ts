import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import type { AdminGroup } from '@/types'
import GroupReasoningEffortOverridesModal from '../GroupReasoningEffortOverridesModal.vue'

const mocks = vi.hoisted(() => ({
  getGroupReasoningEffortOverrides: vi.fn(),
  batchSetGroupReasoningEffortOverrides: vi.fn(),
  clearGroupReasoningEffortOverrides: vi.fn(),
  listUsers: vi.fn(),
  showError: vi.fn(),
  showSuccess: vi.fn()
}))
vi.mock('@/api/admin', () => ({
  adminAPI: {
    groups: {
      getGroupReasoningEffortOverrides: mocks.getGroupReasoningEffortOverrides,
      batchSetGroupReasoningEffortOverrides: mocks.batchSetGroupReasoningEffortOverrides,
      clearGroupReasoningEffortOverrides: mocks.clearGroupReasoningEffortOverrides
    },
    users: { list: mocks.listUsers }
  }
}))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError: mocks.showError, showSuccess: mocks.showSuccess }) }))
vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string, params?: Record<string, unknown>) => (params ? `${key} ${JSON.stringify(params)}` : key) })
}))
enableAutoUnmount(afterEach)
beforeEach(() => {
  vi.resetAllMocks()
  mocks.batchSetGroupReasoningEffortOverrides.mockResolvedValue({ message: 'ok' })
  mocks.clearGroupReasoningEffortOverrides.mockResolvedValue({ message: 'ok' })
})

// Select 换成桩组件：读 props、发 update:modelValue 模拟选择。
const SelectStub = {
  name: 'Select',
  props: ['modelValue', 'options', 'error', 'ariaLabel', 'placeholder', 'searchable'],
  emits: ['update:modelValue'],
  template: '<div class="select-stub" :data-error="error ? \'true\' : \'false\'" :aria-label="ariaLabel">{{ modelValue }}</div>'
}

const group = (overrides: Partial<AdminGroup> = {}) =>
  ({ id: 7, name: 'Codex', platform: 'openai', max_reasoning_effort: 'high', ...overrides }) as AdminGroup
const entry = (userId: number, effort: string) => ({
  user_id: userId,
  user_name: '',
  user_email: `user${userId}@example.com`,
  user_notes: '',
  user_status: 'active',
  max_reasoning_effort: effort
})

async function open(props: { group: AdminGroup }) {
  const wrapper = mount(GroupReasoningEffortOverridesModal, {
    props: { show: false, group: props.group },
    global: {
      stubs: {
        BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /></div>' },
        Icon: true,
        PlatformIcon: true,
        Pagination: true,
        Select: SelectStub
      }
    }
  })
  await wrapper.setProps({ show: true })
  await flushPromises()
  return wrapper
}

const saveButton = (wrapper: Awaited<ReturnType<typeof open>>) => wrapper.find('[data-testid="reasoning-effort-save"]')

describe('GroupReasoningEffortOverridesModal', () => {
  it('only offers efforts up to the group ceiling for its platform', async () => {
    mocks.getGroupReasoningEffortOverrides.mockResolvedValue([])
    const wrapper = await open({ group: group() })
    const options = wrapper.getComponent('[data-testid="reasoning-effort-new-value"]').props('options') as Array<{ value: string }>
    expect(options.map(o => o.value)).toEqual(['minimal', 'low', 'medium', 'high'])
    expect(wrapper.get('[data-testid="group-reasoning-effort-default"]').text()).toContain('high')
    wrapper.unmount()

    const anthropic = await open({ group: group({ platform: 'anthropic', max_reasoning_effort: '' }) })
    const anthropicOptions = anthropic.getComponent('[data-testid="reasoning-effort-new-value"]').props('options') as Array<{ value: string }>
    expect(anthropicOptions.map(o => o.value)).toEqual(['low', 'medium', 'high', 'xhigh', 'max'])
    expect(anthropic.get('[data-testid="group-reasoning-effort-default"]').text()).toContain('admin.groups.groupReasoningEffortUnlimited')
  })

  it('adds a user cap and saves the whole list', async () => {
    vi.useFakeTimers()
    mocks.getGroupReasoningEffortOverrides.mockResolvedValue([entry(2, 'low')])
    mocks.listUsers.mockResolvedValue({ items: [{ id: 5, email: 'heavy@example.com', username: 'heavy', notes: '', status: 'active' }] })
    const wrapper = await open({ group: group() })

    await wrapper.get('[data-testid="reasoning-effort-user-search"]').setValue('heavy')
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()
    await wrapper.findAll('button').find(b => b.text().includes('heavy@example.com'))!.trigger('click')
    const add = wrapper.get('[data-testid="reasoning-effort-add"]')
    expect(add.attributes('disabled')).toBeDefined()
    wrapper.getComponent('[data-testid="reasoning-effort-new-value"]').vm.$emit('update:modelValue', 'medium')
    await flushPromises()
    expect(add.attributes('disabled')).toBeUndefined()
    await add.trigger('click')

    await saveButton(wrapper).trigger('click')
    await flushPromises()
    expect(mocks.batchSetGroupReasoningEffortOverrides).toHaveBeenCalledWith(7, [
      { user_id: 2, max_reasoning_effort: 'low' },
      { user_id: 5, max_reasoning_effort: 'medium' }
    ])
    expect(wrapper.emitted('success')).toHaveLength(1)
    vi.useRealTimers()
  })

  it('edits a row in place and ignores values outside the options', async () => {
    mocks.getGroupReasoningEffortOverrides.mockResolvedValue([entry(2, 'low')])
    const wrapper = await open({ group: group() })
    const row = wrapper.getComponent('[data-testid="reasoning-effort-row-2"]')
    expect(row.props('ariaLabel')).toBe('admin.groups.columns.maxReasoningEffort user2@example.com')

    row.vm.$emit('update:modelValue', 'max')
    await flushPromises()
    expect(saveButton(wrapper).exists()).toBe(false)

    row.vm.$emit('update:modelValue', 'medium')
    await flushPromises()
    await saveButton(wrapper).trigger('click')
    await flushPromises()
    expect(mocks.batchSetGroupReasoningEffortOverrides).toHaveBeenCalledWith(7, [{ user_id: 2, max_reasoning_effort: 'medium' }])
  })

  it('flags caps above a lowered group ceiling and blocks saving until they are fixed', async () => {
    mocks.getGroupReasoningEffortOverrides.mockResolvedValue([entry(2, 'xhigh'), entry(3, 'low')])
    const wrapper = await open({ group: group({ max_reasoning_effort: 'medium' }) })

    expect(wrapper.get('[data-testid="reasoning-effort-row-2"]').attributes('data-error')).toBe('true')
    expect(wrapper.get('[data-testid="reasoning-effort-row-3"]').attributes('data-error')).toBe('false')
    // 不只靠红框：行内写明，提示里点名
    expect(wrapper.get('[data-testid="reasoning-effort-row-stale-2"]').text()).toBe('admin.groups.reasoningEffortRowAboveGroup')
    expect(wrapper.find('[data-testid="reasoning-effort-row-stale-3"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="reasoning-effort-above-group"]').text()).toContain('"count":1')
    expect(wrapper.get('[data-testid="reasoning-effort-above-group"]').text()).toContain('"users":"user2@example.com"')

    wrapper.getComponent('[data-testid="reasoning-effort-row-3"]').vm.$emit('update:modelValue', 'minimal')
    await flushPromises()
    expect(saveButton(wrapper).attributes('disabled')).toBeDefined()

    await wrapper.find('button[aria-label="common.delete user2@example.com"]').trigger('click')
    expect(wrapper.find('[data-testid="reasoning-effort-above-group"]').exists()).toBe(false)
    expect(saveButton(wrapper).attributes('disabled')).toBeUndefined()
    await saveButton(wrapper).trigger('click')
    await flushPromises()
    expect(mocks.batchSetGroupReasoningEffortOverrides).toHaveBeenCalledWith(7, [{ user_id: 3, max_reasoning_effort: 'minimal' }])
  })

  it('names the first three users with stale caps, since they may sit on other pages', async () => {
    mocks.getGroupReasoningEffortOverrides.mockResolvedValue([2, 3, 4, 5].map(id => entry(id, 'max')))
    const wrapper = await open({ group: group({ max_reasoning_effort: 'medium' }) })

    const alert = wrapper.get('[data-testid="reasoning-effort-above-group"]').text()
    expect(alert).toContain('"count":4')
    expect(alert).toContain('"users":"user2@example.com, user3@example.com, user4@example.com…"')
  })

  it('clears every cap of the group', async () => {
    mocks.getGroupReasoningEffortOverrides.mockResolvedValue([entry(2, 'low')])
    const wrapper = await open({ group: group() })
    await wrapper.findAll('button').find(b => b.text() === 'admin.groups.clearAll')!.trigger('click')
    await flushPromises()
    expect(mocks.clearGroupReasoningEffortOverrides).toHaveBeenCalledWith(7)
    expect(wrapper.text()).toContain('admin.groups.noReasoningEffortOverrides')
  })
})
