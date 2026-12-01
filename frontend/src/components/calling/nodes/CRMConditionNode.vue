<script setup lang="ts">
import { computed } from 'vue'
import { UserCheck } from 'lucide-vue-next'
import BaseNode from './BaseNode.vue'
import { useI18n } from 'vue-i18n'

defineOptions({ inheritAttrs: false })

const props = defineProps<{ data: Record<string, any> }>()
const { t } = useI18n()

/**
 * A count rather than the conditions themselves: a node on a canvas has room
 * for one line, and half a filter reads as a different filter.
 */
const summary = computed(() => {
  const children = props.data?.config?.filter?.children || []
  if (!children.length) return t('calling.nodes.noCondition')
  return t('calling.nodes.conditionCount', { count: children.length }, children.length)
})

const outputHandles = computed(() => [
  { id: 'match', label: 'Match', title: t('calling.nodes.handleMatch') },
  { id: 'no_match', label: 'No match', title: t('calling.nodes.handleNoMatch') },
])
</script>

<template>
  <BaseNode
    :label="data?.label || t('calling.nodeTypes.crm_condition')"
    header-class="bg-indigo-600"
    :output-handles="outputHandles"
    :has-input="!data?.isEntryNode"
  >
    <template #icon><UserCheck class="w-4 h-4" /></template>
    <p class="truncate">{{ summary }}</p>
  </BaseNode>
</template>
