<script setup lang="ts">
import { computed, useId } from 'vue'
import { useI18n } from 'vue-i18n'
import { isCodexDeviceIdAccepted } from './codexDeviceId'

const props = defineProps<{
  /** 账号正在使用的编号，没有改动时不报格式错误。 */
  saved?: string
  /** 新建表单可能一次添加多个账号，需要说明编号不会共用。 */
  creating?: boolean
}>()
const model = defineModel<string>({ default: '' })
const { t } = useI18n()
const uid = useId()

const invalid = computed(() => !isCodexDeviceIdAccepted(model.value, props.saved))
</script>

<template>
  <div>
    <label :for="`${uid}-input`" class="input-label">{{ t('admin.accounts.openai.codexDeviceId') }}</label>
    <!-- lazy：离开输入框后再校验，避免输入到一半就报错 -->
    <input
      :id="`${uid}-input`"
      v-model.lazy="model"
      data-testid="codex-device-id"
      type="text"
      class="input font-mono text-xs sm:text-sm"
      :class="{ 'input-error dark:border-red-500': invalid }"
      :placeholder="t('admin.accounts.openai.codexDeviceIdPlaceholder')"
      :aria-invalid="invalid"
      :aria-describedby="invalid ? `${uid}-error ${uid}-hint` : `${uid}-hint`"
      spellcheck="false"
      autocomplete="off"
    />
    <p v-if="invalid" :id="`${uid}-error`" role="alert" class="input-error-text">
      {{ t('admin.accounts.openai.codexDeviceIdInvalid') }}
    </p>
    <p :id="`${uid}-hint`" class="input-hint">
      {{ t('admin.accounts.openai.codexDeviceIdDesc') }}
      <span v-if="creating" class="block">{{ t('admin.accounts.openai.codexDeviceIdBatchNote') }}</span>
    </p>
  </div>
</template>
