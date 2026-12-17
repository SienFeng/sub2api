<script setup lang="ts">
import { computed, useId } from 'vue'
import { useI18n } from 'vue-i18n'
import Select from '@/components/common/Select.vue'
import { COMMON_TIMEZONES, formatTimezoneOffset } from '@/components/admin/channel/types'
import { getLocale } from '@/i18n'

/** 账号固定使用的时区（IANA 名称），空字符串表示不固定。 */
const model = defineModel<string>({ default: '' })
const { t } = useI18n()
const uid = useId()

function toOption(value: string) {
  const offset = formatTimezoneOffset(value)
  return {
    value,
    label: offset ? `${value} (${offset})` : value,
    // 只用于搜索：「日本」这样的国家名，以及用空格分开的英文城市名
    description: `${localName(value)} ${value.replace(/_/g, ' ')}`
  }
}

/**
 * 例如「日本时间」。多时区国家只给英文城市（Chrome 里是「New York时间」，搜「美国」「洛杉矶」都找不到），
 * 所以搜索提示只写英文城市名。
 */
function localName(timeZone: string): string {
  try {
    return (
      new Intl.DateTimeFormat(getLocale(), { timeZone, timeZoneName: 'shortGeneric' })
        .formatToParts()
        .find((part) => part.type === 'timeZoneName')?.value ?? ''
    )
  } catch {
    // 保存的名称浏览器可能不认识，仍要能显示出来
    return ''
  }
}

// 旧浏览器没有 supportedValuesOf，只列常用时区
const supported =
  (Intl as typeof Intl & { supportedValuesOf?: (key: 'timeZone') => string[] }).supportedValuesOf?.('timeZone') ?? []
const timezoneOptions = [...new Set([...COMMON_TIMEZONES, ...supported])].map(toOption)

const options = computed(() => {
  const none = { value: '', label: t('admin.accounts.openai.codexTimezoneNone') }
  const listed = !model.value || timezoneOptions.some((option) => option.value === model.value)
  return [none, ...(listed ? [] : [toOption(model.value)]), ...timezoneOptions]
})
const selectedLabel = computed(() => options.value.find((option) => option.value === model.value)?.label)
</script>

<template>
  <div>
    <label :for="`${uid}-select`" class="input-label">{{ t('admin.accounts.openai.codexTimezone') }}</label>
    <Select
      :id="`${uid}-select`"
      data-testid="codex-timezone"
      :model-value="model"
      :options="options"
      :search-placeholder="t('admin.accounts.openai.codexTimezoneSearch')"
      :aria-label="`${t('admin.accounts.openai.codexTimezone')}: ${selectedLabel}`"
      :aria-describedby="`${uid}-hint`"
      searchable
      @update:model-value="model = String($event ?? '')"
    />
    <p :id="`${uid}-hint`" class="input-hint">{{ t('admin.accounts.openai.codexTimezoneDesc') }}</p>
  </div>
</template>
