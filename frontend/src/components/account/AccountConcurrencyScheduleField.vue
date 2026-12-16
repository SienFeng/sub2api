<script setup lang="ts">
import { computed, useId } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import Select from '@/components/common/Select.vue'
import Toggle from '@/components/common/Toggle.vue'
import { useAppStore } from '@/stores/app'
import { serverTimezoneLabel } from '@/utils/peak-rate'
import {
  SCHEDULE_WEEKDAYS,
  createScheduleRule,
  endsNextDay,
  uncoveredPeriods,
  validateConcurrencySchedule,
  type ScheduleForm,
  type ScheduleMode,
  type ScheduleRule,
  type ScheduleRuleError,
  type UncoveredPeriod
} from './accountConcurrencySchedule'

const props = defineProps<{
  /** 账号基础并发，是各时段并发的上限。 */
  baseConcurrency: number
}>()
const model = defineModel<ScheduleForm>({ required: true })
const { t } = useI18n()
const appStore = useAppStore()
const uid = useId()

const timezone = computed(() => serverTimezoneLabel(appStore.cachedPublicSettings?.server_utc_offset))
const errors = computed(() => validateConcurrencySchedule(model.value, props.baseConcurrency))
const modeOptions = computed(() => [
  { value: 'limit', label: t('admin.accounts.concurrencySchedule.modeLimit') },
  { value: 'closed', label: t('admin.accounts.concurrencySchedule.modeClosed') }
])

const dayLabel = (day: number) => t(`admin.accounts.concurrencySchedule.weekdays.${day}`)
const errorText = (error: ScheduleRuleError) =>
  t(`admin.accounts.concurrencySchedule.errors.${error}`, { max: props.baseConcurrency })

const daysLabel = (days: number[]) => {
  const indexes = days.map(day => SCHEDULE_WEEKDAYS.findIndex(item => item === day))
  const consecutive = indexes.every((value, i) => i === 0 || value === indexes[i - 1] + 1)
  return days.length > 2 && consecutive
    ? t('admin.accounts.concurrencySchedule.dayRange', { from: dayLabel(days[0]), to: dayLabel(days[days.length - 1]) })
    : days.map(dayLabel).join(t('admin.accounts.concurrencySchedule.daySeparator'))
}
const periodLabel = ({ days, start, end, endDayOffset }: UncoveredPeriod) => {
  if (endDayOffset === 0 && start === '00:00' && end === '24:00') {
    return `${daysLabel(days)} ${t('admin.accounts.concurrencySchedule.allDay')}`
  }
  const endDay = SCHEDULE_WEEKDAYS[(SCHEDULE_WEEKDAYS.findIndex(day => day === days[0]) + endDayOffset) % 7]
  const prefix =
    endDayOffset === 0
      ? ''
      : `${endDayOffset === 1 ? t('admin.accounts.concurrencySchedule.nextDay') : dayLabel(endDay)} `
  return `${daysLabel(days)} ${start}–${prefix}${end}`
}
const fallbackCoverage = computed(() => {
  const periods = uncoveredPeriods(model.value)
  if (!periods) return ''
  if (periods.length === 0) return t('admin.accounts.concurrencySchedule.fallbackUnused')
  return t('admin.accounts.concurrencySchedule.fallbackCovers', {
    periods: periods.map(periodLabel).join(t('admin.accounts.concurrencySchedule.periodSeparator'))
  })
})
const errorId = (key: string | number) => `${uid}-error-${key}`

const update = (patch: Partial<ScheduleForm>) => {
  model.value = { ...model.value, ...patch }
}
const updateRule = (id: number, patch: Partial<ScheduleRule>) => {
  update({ rules: model.value.rules.map(rule => (rule.id === id ? { ...rule, ...patch } : rule)) })
}
const toggleDay = (rule: ScheduleRule, day: number) => {
  updateRule(rule.id, {
    days: rule.days.includes(day) ? rule.days.filter(item => item !== day) : [...rule.days, day]
  })
}
const addRule = () => {
  const used = new Set(model.value.rules.flatMap(rule => rule.days))
  update({
    rules: [
      ...model.value.rules,
      createScheduleRule({ days: SCHEDULE_WEEKDAYS.filter(day => !used.has(day)), allDay: true })
    ]
  })
}
const removeRule = (id: number) => update({ rules: model.value.rules.filter(rule => rule.id !== id) })
const inputValue = (event: Event) => (event.target as HTMLInputElement).value
const inputNumber = (event: Event) => (event.target as HTMLInputElement).valueAsNumber
</script>

<template>
  <section class="border-t border-gray-200 pt-4 dark:border-dark-600" :aria-labelledby="`${uid}-title`">
    <div class="flex items-start justify-between gap-4">
      <div class="min-w-0">
        <h4 :id="`${uid}-title`" class="input-label mb-0">
          {{ t('admin.accounts.concurrencySchedule.title') }}
        </h4>
        <p class="input-hint">{{ t('admin.accounts.concurrencySchedule.hint') }}</p>
      </div>
      <Toggle
        :model-value="model.enabled"
        :aria-label="t('admin.accounts.concurrencySchedule.title')"
        data-testid="concurrency-schedule-toggle"
        @update:model-value="update({ enabled: $event })"
      />
    </div>

    <div v-if="model.enabled" class="mt-3 space-y-3">
      <p v-if="timezone" class="text-xs text-gray-500 dark:text-dark-400">
        {{ t('admin.accounts.concurrencySchedule.timezone', { timezone }) }}
      </p>

      <div
        v-for="(rule, index) in model.rules"
        :key="rule.id"
        role="group"
        :aria-label="t('admin.accounts.concurrencySchedule.ruleLabel', { index: index + 1 })"
        :aria-describedby="errors.rules[index] ? errorId(rule.id) : undefined"
        class="rounded-lg border p-3"
        :class="errors.rules[index] ? 'border-red-400 dark:border-red-500/60' : 'border-gray-200 dark:border-dark-600'"
        data-testid="concurrency-schedule-rule"
      >
        <div class="flex items-center justify-between gap-3">
          <div class="flex flex-wrap gap-1.5">
            <button
              v-for="day in SCHEDULE_WEEKDAYS"
              :key="day"
              type="button"
              class="min-h-8 rounded-md border px-2.5 text-xs font-medium transition-colors focus:outline-none focus-visible:ring-2 focus-visible:ring-primary-500"
              :class="
                rule.days.includes(day)
                  ? 'border-primary-700 bg-primary-700 text-white'
                  : 'border-gray-200 text-gray-600 hover:bg-gray-50 dark:border-dark-600 dark:text-gray-300 dark:hover:bg-dark-700'
              "
              :aria-pressed="rule.days.includes(day)"
              @click="toggleDay(rule, day)"
            >
              {{ dayLabel(day) }}
            </button>
          </div>
          <button
            type="button"
            class="flex h-8 w-8 flex-shrink-0 items-center justify-center rounded-md text-gray-500 transition-colors hover:bg-red-50 hover:text-red-600 focus:outline-none focus-visible:ring-2 focus-visible:ring-primary-500 dark:text-gray-400 dark:hover:bg-red-900/20 dark:hover:text-red-400"
            :aria-label="t('admin.accounts.concurrencySchedule.removeRule', { index: index + 1 })"
            @click="removeRule(rule.id)"
          >
            <Icon name="trash" size="sm" />
          </button>
        </div>

        <div class="mt-3 flex flex-wrap items-center gap-x-4 gap-y-3">
          <label class="flex cursor-pointer items-center gap-2 text-sm text-gray-700 dark:text-gray-200">
            <input
              type="checkbox"
              class="rounded border-gray-300 text-primary-600 focus:ring-primary-500 dark:border-dark-500"
              :checked="rule.allDay"
              @change="updateRule(rule.id, { allDay: ($event.target as HTMLInputElement).checked })"
            />
            {{ t('admin.accounts.concurrencySchedule.allDay') }}
          </label>
          <div v-if="!rule.allDay" class="flex items-center gap-2" :class="{ 'flex-wrap': endsNextDay(rule) }">
            <input
              type="time"
              class="input w-32 tabular-nums"
              :value="rule.start"
              :aria-label="t('admin.accounts.concurrencySchedule.start')"
              @input="updateRule(rule.id, { start: inputValue($event) })"
            />
            <div class="flex min-w-0 items-center gap-2">
              <span class="text-gray-400" aria-hidden="true">–</span>
              <span
                v-if="endsNextDay(rule)"
                class="whitespace-nowrap text-sm font-medium text-primary-700 dark:text-primary-300"
                aria-hidden="true"
                data-testid="concurrency-schedule-next-day"
              >
                {{ t('admin.accounts.concurrencySchedule.nextDay') }}
              </span>
              <input
                type="time"
                class="input w-32 tabular-nums"
                :value="rule.end"
                :aria-label="
                  t(endsNextDay(rule) ? 'admin.accounts.concurrencySchedule.endNextDay' : 'admin.accounts.concurrencySchedule.end')
                "
                @input="updateRule(rule.id, { end: inputValue($event) })"
              />
            </div>
          </div>
          <div class="flex items-center gap-2 sm:ml-auto">
            <Select
              class="w-32"
              :model-value="rule.mode"
              :options="modeOptions"
              :aria-label="t('admin.accounts.concurrencySchedule.mode')"
              @update:model-value="updateRule(rule.id, { mode: $event as ScheduleMode })"
            />
            <input
              v-if="rule.mode === 'limit'"
              type="number"
              min="1"
              :max="baseConcurrency"
              class="input w-20"
              :value="rule.concurrency"
              :aria-label="t('admin.accounts.concurrency')"
              @input="updateRule(rule.id, { concurrency: inputNumber($event) })"
            />
          </div>
        </div>
        <p
          v-if="endsNextDay(rule) && rule.end !== '00:00'"
          class="mt-2 text-xs text-gray-500 dark:text-gray-400"
          data-testid="concurrency-schedule-overnight-hint"
        >
          {{ t('admin.accounts.concurrencySchedule.overnightHint', { end: rule.end }) }}
        </p>
        <p v-if="errors.rules[index]" :id="errorId(rule.id)" role="alert" class="mt-2 text-xs text-red-600 dark:text-red-400">
          {{ errorText(errors.rules[index]!) }}
        </p>
      </div>

      <button type="button" class="btn btn-secondary btn-sm" data-testid="concurrency-schedule-add" @click="addRule">
        <Icon name="plus" size="sm" class="mr-1" />
        {{ t('admin.accounts.concurrencySchedule.addRule') }}
      </button>

      <div
        role="group"
        :aria-label="t('admin.accounts.concurrencySchedule.fallback')"
        :aria-describedby="errors.fallback ? errorId('fallback') : undefined"
        class="rounded-lg bg-gray-50 p-3 dark:bg-dark-700/50"
      >
        <div class="flex flex-wrap items-center justify-between gap-3">
          <div class="min-w-0">
            <p class="text-sm font-medium text-gray-700 dark:text-gray-200">
              {{ t('admin.accounts.concurrencySchedule.fallback') }}
            </p>
            <p class="text-xs text-gray-500 dark:text-gray-400">
              {{ t('admin.accounts.concurrencySchedule.fallbackHint') }}
            </p>
          </div>
          <div class="flex items-center gap-2 sm:ml-auto">
            <Select
              class="w-32"
              :model-value="model.fallback.mode"
              :options="modeOptions"
              :aria-label="t('admin.accounts.concurrencySchedule.mode')"
              @update:model-value="update({ fallback: { ...model.fallback, mode: $event as ScheduleMode } })"
            />
            <input
              v-if="model.fallback.mode === 'limit'"
              type="number"
              min="1"
              :max="baseConcurrency"
              class="input w-20"
              :value="model.fallback.concurrency"
              :aria-label="t('admin.accounts.concurrency')"
              @input="update({ fallback: { ...model.fallback, concurrency: inputNumber($event) } })"
            />
          </div>
        </div>
        <p
          v-if="fallbackCoverage"
          class="mt-2 text-xs font-medium text-gray-700 dark:text-gray-200"
          data-testid="concurrency-schedule-fallback-coverage"
        >
          {{ fallbackCoverage }}
        </p>
        <p v-if="errors.fallback" :id="errorId('fallback')" role="alert" class="mt-2 text-xs text-red-600 dark:text-red-400">
          {{ errorText(errors.fallback) }}
        </p>
      </div>
    </div>
  </section>
</template>
