import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import CodexDeviceIdField from '../CodexDeviceIdField.vue'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string) => key }) }
})

const ERROR_KEY = 'admin.accounts.openai.codexDeviceIdInvalid'

function mountField(modelValue: string, saved?: string) {
  return mount(CodexDeviceIdField, { props: { modelValue, saved } })
}

describe('CodexDeviceIdField', () => {
  it.each([
    ['留空', '', undefined],
    ['UUID', '5d2c1f0e-8a3b-4c6d-9e7f-102132435465', undefined],
    ['复制时带上大写和空格的 UUID', ' 5D2C1F0E-8A3B-4C6D-9E7F-102132435465 ', undefined],
    ['没有改动的历史值', 'legacy-device', 'legacy-device'],
  ])('接受%s', (_name, value, saved) => {
    const wrapper = mountField(value, saved)

    expect(wrapper.text()).not.toContain(ERROR_KEY)
    expect(wrapper.get('input').attributes('aria-invalid')).toBe('false')
  })

  it.each([
    ['电脑名', 'my-macbook', undefined],
    ['全零 UUID', '00000000-0000-0000-0000-000000000000', undefined],
    ['改成另一个无效值', 'another-device', 'legacy-device'],
  ])('%s：在输入框旁说明原因并与输入框关联', (_name, value, saved) => {
    const wrapper = mountField(value, saved)
    const input = wrapper.get('input')
    const error = wrapper.get('[role="alert"]')

    expect(error.text()).toBe(ERROR_KEY)
    expect(input.attributes('aria-invalid')).toBe('true')
    expect(input.attributes('aria-describedby')?.split(' ')).toContain(error.attributes('id'))
  })

  it('标签与输入框关联，输入通过 v-model 传出', async () => {
    const wrapper = mountField('')
    const input = wrapper.get('input')
    expect(wrapper.get('label').attributes('for')).toBe(input.attributes('id'))

    await input.setValue('5d2c1f0e-8a3b-4c6d-9e7f-102132435465')
    expect(wrapper.emitted('update:modelValue')?.at(-1)).toEqual(['5d2c1f0e-8a3b-4c6d-9e7f-102132435465'])
  })
})
