<script setup lang="ts">
/**
 * CRM condition node (plan 10, S7).
 *
 * Branches on what is true of the *contact* — a saved segment or a filter —
 * rather than on what they just typed. The existing Condition node evaluates an
 * expression over session variables, which cannot answer "is this a returning
 * customer?" without the flow having asked first.
 */
import { computed } from 'vue'
import { Filter } from 'lucide-vue-next'
import { useI18n } from 'vue-i18n'
import BaseNode from '@/components/calling/nodes/BaseNode.vue'

defineOptions({ inheritAttrs: false })

const props = defineProps<{ data: any }>()
const { t } = useI18n()

const summary = computed(() => {
  const cfg = props.data?.config || {}
  if (cfg.segment_name) return t('flowBuilder.canvas.inSegment', { name: cfg.segment_name })
  if (cfg.segment_id) return t('flowBuilder.canvas.inSavedSegment')
  const rules = cfg.filter?.rules
  if (Array.isArray(rules) && rules.length > 0) {
    return t('flowBuilder.canvas.conditionCount', { count: rules.length }, rules.length)
  }
  return t('flowBuilder.canvas.noCondition')
})

const outputHandles = computed(() => [
  { id: 'true', label: t('flowBuilder.canvas.handleMatches') },
  { id: 'false', label: t('flowBuilder.canvas.handleNoMatch') },
])
</script>

<template>
  <BaseNode
    :label="data?.label || $t('flowBuilder.nodeTypes.crm_condition')"
    header-class="bg-emerald-700"
    :output-handles="outputHandles"
    :has-input="!data?.isEntryNode"
  >
    <template #icon><Filter class="w-4 h-4" /></template>
    <p class="truncate" :title="summary">{{ summary }}</p>
  </BaseNode>
</template>
