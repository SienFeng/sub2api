/**
 * 账号分时段并发规则（extra.concurrency_schedule）的读写与校验。
 *
 * 规则由后端按服务器时区在每次请求时求值（account_concurrency_schedule.go），
 * 校验口径须与后端 ValidateAccountConcurrencySchedule 一致。
 */
export const CONCURRENCY_SCHEDULE_EXTRA_KEY = 'concurrency_schedule'

/** 展示顺序为周一至周日，取值沿用后端 time.Weekday（0=周日）。 */
export const SCHEDULE_WEEKDAYS = [1, 2, 3, 4, 5, 6, 0] as const

export type ScheduleMode = 'limit' | 'closed'

export interface ScheduleAction {
  mode: ScheduleMode
  concurrency: number
}

export interface ScheduleRule extends ScheduleAction {
  id: number
  days: number[]
  allDay: boolean
  start: string
  /** 00:00 表示当天 24:00；早于 start 表示跨夜，到次日结束。 */
  end: string
}

export interface ScheduleForm {
  enabled: boolean
  rules: ScheduleRule[]
  fallback: ScheduleAction
}

export type ScheduleRuleError = 'days' | 'time' | 'order' | 'overlap' | 'concurrency' | 'exceeds'

export interface ScheduleErrors {
  rules: (ScheduleRuleError | null)[]
  fallback: ScheduleRuleError | null
}

let nextRuleId = 1

export function createScheduleRule(rule: Partial<Omit<ScheduleRule, 'id'>> = {}): ScheduleRule {
  return {
    id: nextRuleId++,
    days: [],
    allDay: false,
    start: '09:00',
    end: '18:00',
    mode: 'limit',
    concurrency: 1,
    ...rule
  }
}

/** 首次开启时的起始模板：工作日白天用满基础并发，其余时间 1 并发。 */
export function createDefaultSchedule(baseConcurrency: number): ScheduleForm {
  return {
    enabled: false,
    rules: [createScheduleRule({ days: [1, 2, 3, 4, 5], end: '22:00', concurrency: Math.max(1, baseConcurrency || 1) })],
    fallback: { mode: 'limit', concurrency: 1 }
  }
}

function readAction(raw: Record<string, unknown> | undefined): ScheduleAction {
  return {
    mode: raw?.closed === true ? 'closed' : 'limit',
    concurrency: typeof raw?.concurrency === 'number' ? raw.concurrency : 1
  }
}

export function readConcurrencySchedule(extra: unknown, baseConcurrency: number): ScheduleForm {
  const raw = (extra as Record<string, unknown> | null | undefined)?.[CONCURRENCY_SCHEDULE_EXTRA_KEY]
  if (!raw || typeof raw !== 'object') return createDefaultSchedule(baseConcurrency)
  const schedule = raw as Record<string, unknown>
  const rules = Array.isArray(schedule.rules) ? (schedule.rules as Record<string, unknown>[]) : []
  return {
    enabled: schedule.enabled === true,
    rules: rules.map(rule => {
      const allDay = rule.start === '00:00' && rule.end === '24:00'
      return createScheduleRule({
        days: Array.isArray(rule.days) ? rule.days.filter((day): day is number => typeof day === 'number') : [],
        allDay,
        start: allDay ? '09:00' : String(rule.start ?? ''),
        end: allDay ? '18:00' : rule.end === '24:00' ? '00:00' : String(rule.end ?? ''),
        ...readAction(rule)
      })
    }),
    fallback: readAction(schedule.fallback as Record<string, unknown> | undefined)
  }
}

function toMinutes(value: string): number | null {
  const match = /^(\d{2}):(\d{2})$/.exec(value)
  return match ? Number(match[1]) * 60 + Number(match[2]) : null
}

/** 结束时间落在次日（含次日 00:00），用于界面标注。 */
export function endsNextDay(rule: ScheduleRule): boolean {
  if (rule.allDay) return false
  const start = toMinutes(rule.start)
  const end = toMinutes(rule.end)
  return start !== null && end !== null && end < start
}

/** 规则在开始当天占用的分钟区间；跨夜时段的次日部分优先于次日规则，不参与重叠判断。 */
function ruleRange(rule: ScheduleRule): [number, number] | null {
  if (rule.allDay) return [0, 24 * 60]
  const start = toMinutes(rule.start)
  const end = toMinutes(rule.end)
  if (start === null || end === null) return null
  return [start, end === 0 || end < start ? 24 * 60 : end]
}

const MINUTES_PER_DAY = 24 * 60
const MINUTES_PER_WEEK = 7 * MINUTES_PER_DAY

export interface UncoveredPeriod {
  /** 起止时间相同的开始日，按周一至周日排列。 */
  days: number[]
  start: string
  end: string
  /** 结束日相对开始日的天数；当天 24:00 结束记为 0。 */
  endDayOffset: number
}

const formatMinutes = (minutes: number) =>
  `${String(Math.floor(minutes / 60)).padStart(2, '0')}:${String(minutes % 60).padStart(2, '0')}`

/**
 * 列出未被任何时段覆盖、将按“其余时间”执行的时间；空数组表示已覆盖全周。
 * 有时段尚未填写完整时返回 null，避免给出误导性的结果。
 */
export function uncoveredPeriods(form: ScheduleForm): UncoveredPeriod[] | null {
  const covered = new Array<boolean>(MINUTES_PER_WEEK).fill(false)
  for (const rule of form.rules) {
    const start = rule.allDay ? 0 : toMinutes(rule.start)
    const end = rule.allDay ? 0 : toMinutes(rule.end)
    if (rule.days.length === 0 || start === null || end === null || (start === end && start !== 0)) return null
    const length = (end - start + MINUTES_PER_DAY) % MINUTES_PER_DAY || MINUTES_PER_DAY
    for (const day of rule.days) {
      const from = SCHEDULE_WEEKDAYS.indexOf(day as (typeof SCHEDULE_WEEKDAYS)[number]) * MINUTES_PER_DAY + start
      for (let offset = 0; offset < length; offset++) covered[(from + offset) % MINUTES_PER_WEEK] = true
    }
  }
  if (!covered.includes(true)) {
    return [{ days: [...SCHEDULE_WEEKDAYS], start: '00:00', end: '24:00', endDayOffset: 0 }]
  }

  const periods: UncoveredPeriod[] = []
  for (let from = 0; from < MINUTES_PER_WEEK; from++) {
    // 只从空档的起点展开；周日夜里连到周一凌晨的空档由此合并为一段。
    if (covered[from] || !covered[(from + MINUTES_PER_WEEK - 1) % MINUTES_PER_WEEK]) continue
    let length = 1
    while (!covered[(from + length) % MINUTES_PER_WEEK]) length++
    const startMinute = from % MINUTES_PER_DAY
    const endsAt = startMinute + length
    const endDayOffset = Math.ceil(endsAt / MINUTES_PER_DAY) - 1
    const period = {
      start: formatMinutes(startMinute),
      end: formatMinutes(endsAt - endDayOffset * MINUTES_PER_DAY),
      endDayOffset
    }
    const day = SCHEDULE_WEEKDAYS[Math.floor(from / MINUTES_PER_DAY)]
    // 跨多天的空档以星期标注结束日，不与其他开始日合并。
    const same = endDayOffset > 1 ? undefined : periods.find(
      item => item.start === period.start && item.end === period.end && item.endDayOffset === endDayOffset
    )
    if (same) same.days.push(day)
    else periods.push({ days: [day], ...period })
  }
  return periods
}

function validateAction(action: ScheduleAction, baseConcurrency: number): ScheduleRuleError | null {
  if (action.mode === 'closed') return null
  if (!Number.isInteger(action.concurrency) || action.concurrency < 1) return 'concurrency'
  return baseConcurrency > 0 && action.concurrency > baseConcurrency ? 'exceeds' : null
}

export function validateConcurrencySchedule(form: ScheduleForm, baseConcurrency: number): ScheduleErrors {
  const ranges = form.rules.map(ruleRange)
  const rules = form.rules.map((rule, index): ScheduleRuleError | null => {
    if (rule.days.length === 0) return 'days'
    const range = ranges[index]
    if (!range) return 'time'
    if (range[1] <= range[0]) return 'order'
    const overlaps = form.rules.slice(0, index).some((other, otherIndex) => {
      const otherRange = ranges[otherIndex]
      return (
        otherRange !== null &&
        range[0] < otherRange[1] &&
        otherRange[0] < range[1] &&
        rule.days.some(day => other.days.includes(day))
      )
    })
    return overlaps ? 'overlap' : validateAction(rule, baseConcurrency)
  })
  return { rules, fallback: validateAction(form.fallback, baseConcurrency) }
}

export function hasScheduleErrors(errors: ScheduleErrors): boolean {
  return errors.fallback !== null || errors.rules.some(error => error !== null)
}

function actionPayload(action: ScheduleAction): Record<string, unknown> {
  return action.mode === 'closed' ? { closed: true } : { concurrency: action.concurrency }
}

/**
 * 生成写入 extra 的规则。关闭开关时保留规则，便于再次开启；
 * 从未配置过、或关闭时内容不合法则返回 null，表示不写该键。
 */
export function concurrencySchedulePayload(
  form: ScheduleForm,
  previouslyConfigured: boolean
): Record<string, unknown> | null {
  // 上限传 0：超过账号并发数只需在开启时提示，不应让已保存的规则丢失。
  if (!form.enabled && (!previouslyConfigured || hasScheduleErrors(validateConcurrencySchedule(form, 0)))) {
    return null
  }
  return {
    enabled: form.enabled,
    rules: form.rules.map(rule => ({
      days: [...rule.days].sort((a, b) => a - b),
      start: rule.allDay ? '00:00' : rule.start,
      end: rule.allDay || rule.end === '00:00' ? '24:00' : rule.end,
      ...actionPayload(rule)
    })),
    fallback: actionPayload(form.fallback)
  }
}
