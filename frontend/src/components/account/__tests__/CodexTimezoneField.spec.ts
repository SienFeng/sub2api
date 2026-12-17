import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import CodexTimezoneField from '../CodexTimezoneField.vue'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string) => key }) }
})
vi.mock('@/i18n', () => ({ getLocale: () => 'zh' }))

const NONE_KEY = 'admin.accounts.openai.codexTimezoneNone'

async function openField(modelValue: string) {
  const wrapper = mount(CodexTimezoneField, { props: { modelValue }, attachTo: document.body })
  const trigger = wrapper.get('button')
  await trigger.trigger('click')
  await nextTick()
  const labels = () =>
    [...document.querySelectorAll('[role="option"]')].map((option) => option.textContent?.trim() ?? '')
  async function search(text: string) {
    const input = document.querySelector<HTMLInputElement>('[role="listbox"] input')!
    input.value = text
    input.dispatchEvent(new Event('input'))
    await nextTick()
    return labels()
  }
  return { wrapper, trigger, labels, search }
}

describe('CodexTimezoneField', () => {
  afterEach(() => {
    document.body.innerHTML = ''
    vi.restoreAllMocks()
  })

  it('没有选择时说明照各台电脑的时区发送，常用时区排在前面', async () => {
    const { wrapper, trigger, labels } = await openField('')

    expect(trigger.text()).toBe(NONE_KEY)
    expect(labels()[0]).toBe(NONE_KEY)
    expect(labels().slice(1, 12).join()).toContain('Asia/Shanghai (UTC+08:00)')
    expect(labels().join()).toContain('America/Phoenix (UTC-07:00)')
    expect(new Set(labels()).size).toBe(labels().length)
    wrapper.unmount()
  })

  it.each([
    ['中文国家名', '日本', 'Asia/Tokyo'],
    ['空格分开的英文城市', 'new york', 'America/New_York'],
  ])('可以用%s搜索，选中后传出时区名称', async (_name, keyword, expected) => {
    const { wrapper, search } = await openField('')
    expect((await search(keyword))[0]).toContain(expected)

    document.querySelector<HTMLElement>('[role="option"]')!.click()
    await nextTick()
    expect(wrapper.emitted('update:modelValue')).toEqual([[expected]])
    wrapper.unmount()
  })

  it('可以改回不固定', async () => {
    const { wrapper } = await openField('Europe/Berlin')
    document.querySelector<HTMLElement>('[role="option"]')!.click()
    await nextTick()
    expect(wrapper.emitted('update:modelValue')).toEqual([['']])
    wrapper.unmount()
  })

  it('已保存的时区不在浏览器的列表里时照样显示', async () => {
    vi.spyOn(Intl as unknown as { supportedValuesOf: () => string[] }, 'supportedValuesOf').mockReturnValue([])
    const { wrapper, trigger } = await openField('America/Phoenix')
    expect(trigger.text()).toBe('America/Phoenix (UTC-07:00)')
    wrapper.unmount()
  })

  it('标签、说明与下拉框关联，名称里包含当前选择', async () => {
    const { wrapper, trigger } = await openField('Asia/Tokyo')
    expect(wrapper.get('label').attributes('for')).toBe(trigger.attributes('id'))
    expect(trigger.attributes('aria-label')).toBe('admin.accounts.openai.codexTimezone: Asia/Tokyo (UTC+09:00)')
    expect(wrapper.get(`[id="${trigger.attributes('aria-describedby')}"]`).text()).toBe(
      'admin.accounts.openai.codexTimezoneDesc'
    )
    wrapper.unmount()
  })
})
