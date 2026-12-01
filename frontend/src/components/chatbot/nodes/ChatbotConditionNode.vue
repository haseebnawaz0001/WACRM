<script setup lang="ts">
import { computed } from 'vue'
import { GitBranch } from 'lucide-vue-next'
import { useI18n } from 'vue-i18n'
import BaseNode from '@/components/calling/nodes/BaseNode.vue'

defineOptions({ inheritAttrs: false })

const props = defineProps<{ data: any }>()
const { t } = useI18n()

const summary = computed(() => {
  const cfg = props.data?.config || {}
  const expression = (cfg.expression || cfg.input_config?.expression) as string | undefined
  if (!expression) return t('flowBuilder.canvas.noExpression')
  return expression.length > 60 ? expression.slice(0, 60) + '…' : expression
})

const outputHandles = computed(() => [
  { id: 'true', label: t('flowBuilder.canvas.handleTrue') },
  { id: 'false', label: t('flowBuilder.canvas.handleFalse') },
])
</script>

<template>
  <BaseNode
    :label="data?.label || $t('flowBuilder.nodeTypes.condition')"
    header-class="bg-indigo-600"
    :output-handles="outputHandles"
    :has-input="!data?.isEntryNode"
  >
    <template #icon><GitBranch class="w-4 h-4" /></template>
    <p class="truncate" :title="summary">{{ summary }}</p>
  </BaseNode>
</template>
