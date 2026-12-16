import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import AccountCapacityCell from '../AccountCapacityCell.vue'
import type { Account } from '@/types'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string, params?: { time?: string }) => (params?.time ? `${key} ${params.time}` : key) }) }
})

const mountCell = (patch: Partial<Account>) =>
  mount(AccountCapacityCell, {
    props: { account: { platform: 'openai', type: 'oauth', concurrency: 2, current_concurrency: 0, ...patch } as Account }
  })

describe('AccountCapacityCell 分时段并发', () => {
  it('未启用时显示账号并发数', () => {
    expect(mountCell({}).text()).toBe('0/2')
  })

  it('启用时显示当前生效上限', () => {
    expect(mountCell({ concurrency_schedule_state: { closed: false, effective_concurrency: 1 } }).text()).toBe('0/1')
  })

  it('关闭时段显示关闭状态与开启时间，仍有在途请求时保留计数', () => {
    const state = { closed: true, effective_concurrency: 0, next_change_at: '2026-12-21T00:00:00+08:00' }
    const idle = mountCell({ concurrency_schedule_state: state })
    expect(idle.text()).toContain('capacity.schedule.closed')
    // 按服务器钟面时间显示，与浏览器时区无关。
    expect(idle.text()).toContain('capacity.schedule.reopensAt 12-21 00:00')
    expect(idle.text()).not.toContain('0/')
    expect(mountCell({ concurrency_schedule_state: state, current_concurrency: 1 }).text()).toContain('1/0')
  })
})
