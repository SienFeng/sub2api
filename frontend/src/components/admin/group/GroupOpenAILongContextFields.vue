<template>
  <div class="ml-6 mt-3 space-y-3">
    <label class="flex items-start gap-2">
      <input v-model="chargeSubscription" type="checkbox" class="mt-0.5" data-testid="openai-sub-long-context-pricing" />
      <span>
        <span class="block text-sm text-gray-700 dark:text-gray-300">{{ t('admin.groups.modelPricing.subLongContext') }}</span>
        <span class="block text-xs text-gray-500 dark:text-gray-400">{{ t('admin.groups.modelPricing.subLongContextHint') }}</span>
      </span>
    </label>
    <div>
      <label :for="inputId" class="block text-sm text-gray-700 dark:text-gray-300">{{ t('admin.groups.modelPricing.longContextThreshold') }}</label>
      <input
        :id="inputId"
        v-model="threshold"
        type="number"
        min="1"
        max="100000000"
        step="1"
        inputmode="numeric"
        class="input mt-1 sm:max-w-xs"
        :placeholder="t('admin.groups.modelPricing.longContextThresholdPlaceholder')"
        :aria-describedby="`${inputId}-hint`"
        data-testid="openai-long-context-threshold"
      />
      <p :id="`${inputId}-hint`" class="mt-1 text-xs text-gray-500 dark:text-gray-400">
        {{ t('admin.groups.modelPricing.longContextThresholdHint') }}
        <span v-if="officialText" class="block" data-testid="openai-long-context-official">{{ t('admin.groups.modelPricing.longContextOfficial', { value: officialText }) }}</span>
      </p>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, useId } from 'vue'
import { useI18n } from 'vue-i18n'
import channelsAPI from '@/api/admin/channels'

const chargeSubscription = defineModel<boolean>('chargeSubscription', { required: true })
const threshold = defineModel<number | string | null>('threshold', { required: true })

const { t } = useI18n()
const inputId = useId()

// 当前官方起点只用于展示，实际计费由后端按价格目录逐模型判断。
const referenceModels = ['gpt-6.1-sol', 'gpt-6.1-terra', 'gpt-6.2-sol', 'gpt-6.2-astra', 'gpt-6.3-astra']
const official = ref<{ model: string; value: number }[]>([])

const officialText = computed(() => {
  const values = new Set(official.value.map((item) => item.value))
  if (values.size === 0) return ''
  if (values.size === 1) return official.value[0].value.toLocaleString('en-US')
  return official.value.map((item) => `${item.model} ${item.value.toLocaleString('en-US')}`).join(' / ')
})

onMounted(async () => {
  const results = await Promise.allSettled(referenceModels.map((model) => channelsAPI.getModelDefaultPricing(model)))
  // 查不到时不显示官方值，不影响填写和保存。
  official.value = results.flatMap((result, index) =>
    result.status === 'fulfilled' && result.value.long_context_threshold
      ? [{ model: referenceModels[index], value: result.value.long_context_threshold }]
      : []
  )
})
</script>
