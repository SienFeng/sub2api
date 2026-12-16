import { describe, expect, it } from 'vitest'
import {
  concurrencySchedulePayload,
  createScheduleRule,
  endsNextDay,
  readConcurrencySchedule,
  uncoveredPeriods,
  validateConcurrencySchedule,
  type ScheduleForm
} from '../accountConcurrencySchedule'

const saved = {
  enabled: true,
  rules: [
    { days: [1, 2, 3, 4, 5], start: '09:00', end: '22:00', concurrency: 2 },
    { days: [6], start: '00:00', end: '24:00', closed: true },
    { days: [0], start: '18:00', end: '24:00', concurrency: 1 }
  ],
  fallback: { concurrency: 1 }
}

const form = (patch: Partial<ScheduleForm>): ScheduleForm => ({
  enabled: true,
  rules: [],
  fallback: { mode: 'limit', concurrency: 1 },
  ...patch
})

describe('accountConcurrencySchedule', () => {
  it('读取后原样写回，24:00 在表单中显示为 00:00', () => {
    const parsed = readConcurrencySchedule({ concurrency_schedule: saved }, 2)
    expect(parsed.rules[1]).toMatchObject({ allDay: true, mode: 'closed' })
    expect(parsed.rules[2].end).toBe('00:00')
    expect(concurrencySchedulePayload(parsed, true)).toEqual(saved)
  })

  it('从未配置且未开启时不写入，关闭开关时保留已有规则', () => {
    expect(concurrencySchedulePayload(readConcurrencySchedule({}, 2), false)).toBeNull()
    const parsed = { ...readConcurrencySchedule({ concurrency_schedule: saved }, 2), enabled: false }
    expect(concurrencySchedulePayload(parsed, true)).toEqual({ ...saved, enabled: false })
    // 关闭期间调小账号并发数，不丢失已保存的规则。
    expect(validateConcurrencySchedule(parsed, 1).rules[0]).toBe('exceeds')
  })

  it.each([
    ['days', { days: [] }],
    ['time', { days: [1], start: '' }],
    ['order', { days: [1], start: '22:00', end: '22:00' }],
    [null, { days: [1], start: '22:00', end: '08:00' }],
    ['concurrency', { days: [1], concurrency: Number.NaN }],
    ['exceeds', { days: [1], concurrency: 3 }],
    [null, { days: [1], start: '18:00', end: '00:00' }],
    [null, { days: [1], mode: 'closed' as const, concurrency: 99 }]
  ])('校验单条时段：%s', (expected, rule) => {
    expect(validateConcurrencySchedule(form({ rules: [createScheduleRule(rule)] }), 2).rules).toEqual([expected])
  })

  it('跨夜时段标注次日并原样读写，可与次日规则相接', () => {
    const overnight = {
      enabled: true,
      rules: [
        { days: [1, 2, 3, 4, 5], start: '07:00', end: '23:00', concurrency: 2 },
        { days: [1, 2, 3, 4, 5], start: '23:00', end: '07:00', concurrency: 1 },
        { days: [0, 6], start: '00:00', end: '24:00', closed: true }
      ],
      fallback: { concurrency: 1 }
    }
    const parsed = readConcurrencySchedule({ concurrency_schedule: overnight }, 2)
    expect(parsed.rules.map(endsNextDay)).toEqual([false, true, false])
    expect(endsNextDay(createScheduleRule({ start: '23:00', end: '00:00' }))).toBe(true)
    expect(validateConcurrencySchedule(parsed, 2).rules).toEqual([null, null, null])
    expect(concurrencySchedulePayload(parsed, true)).toEqual(overnight)
    // 开始当天的部分仍检查重叠。
    const clash = createScheduleRule({ days: [1], start: '22:00', end: '07:00' })
    expect(validateConcurrencySchedule(form({ rules: [parsed.rules[0], clash] }), 2).rules[1]).toBe('overlap')
  })

  describe('列出未覆盖的时间', () => {
    const workdays = [1, 2, 3, 4, 5]
    const uncovered = (...rules: Parameters<typeof createScheduleRule>[0][]) =>
      uncoveredPeriods(form({ rules: rules.map(createScheduleRule) }))
    const day = { days: workdays, start: '07:00', end: '23:00' }
    const night = { days: workdays, start: '23:00', end: '07:00' }
    const weekend = { days: [6, 0], allDay: true }

    it('工作日跨夜加周末全天，只漏周一凌晨', () => {
      expect(uncovered(day, night, weekend)).toEqual([{ days: [1], start: '00:00', end: '07:00', endDayOffset: 0 }])
    })

    it('补上周一凌晨，或夜间拆成两段时已覆盖全周', () => {
      expect(uncovered(day, night, weekend, { days: [1], start: '00:00', end: '07:00' })).toEqual([])
      expect(
        uncovered(day, { ...night, end: '00:00' }, { days: workdays, start: '00:00', end: '07:00' }, weekend)
      ).toEqual([])
    })

    it('合并相同的夜间空档，跨周末的空档单独列出', () => {
      expect(uncovered(day)).toEqual([
        { days: [1, 2, 3, 4], start: '23:00', end: '07:00', endDayOffset: 1 },
        { days: [5], start: '23:00', end: '07:00', endDayOffset: 3 }
      ])
    })

    it('空档在零点结束、没有时段、时段未填完', () => {
      expect(uncovered({ days: [1, 2, 3, 4, 5, 6, 0], start: '00:00', end: '20:00' })).toEqual([
        { days: [1, 2, 3, 4, 5, 6, 0], start: '20:00', end: '24:00', endDayOffset: 0 }
      ])
      expect(uncovered()).toEqual([{ days: [1, 2, 3, 4, 5, 6, 0], start: '00:00', end: '24:00', endDayOffset: 0 }])
      expect(uncovered({ days: [] })).toBeNull()
      expect(uncovered({ days: [1], start: '' })).toBeNull()
      expect(uncovered({ days: [1], start: '22:00', end: '22:00' })).toBeNull()
    })
  })

  it('同日重叠报错，首尾相接或不同日期不报错', () => {
    const first = createScheduleRule({ days: [1, 2], start: '09:00', end: '12:00' })
    const second = (patch: object) => createScheduleRule({ days: [2], start: '12:00', end: '13:00', ...patch })
    const check = (patch: object) => validateConcurrencySchedule(form({ rules: [first, second(patch)] }), 2).rules[1]
    expect(check({ start: '11:59' })).toBe('overlap')
    expect(check({})).toBeNull()
    expect(check({ start: '11:00', days: [3] })).toBeNull()
  })
})
