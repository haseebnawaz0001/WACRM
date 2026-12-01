<script setup lang="ts">
/**
 * CRM action node (plan 10, S7).
 *
 * Runs one or more actions from the shared CRM action library — the same
 * library automation uses — so a flow can tag a contact, create a task or open
 * a deal with what it just collected, instead of stopping at a session
 * variable nobody can act on.
 */
import { computed } from 'vue'
import { Zap } from 'lucide-vue-next'
import { useI18n } from 'vue-i18n'
import BaseNode from '@/components/calling/nodes/BaseNode.vue'

defineOptions({ inheritAttrs: false })

const props = defineProps<{ data: any }>()
const { t, te } = useI18n()

// Action types are stored as snake_case identifiers; the card shows them the
// way the automation builder's action picker names them.
function actionLabel(type: string): string {
  const key = `automations.steps.${type}.title`
  return te(key) ? t(key) : type
}

const actions = computed<string[]>(() => {
  const list = props.data?.config?.actions
  if (!Array.isArray(list)) return []
  return list.filter((a: any) => a?.type).map((a: any) => actionLabel(a.type))
})

const summary = computed(() => {
  if (actions.value.length === 0) return t('flowBuilder.canvas.noActions')
  if (actions.value.length <= 2) return actions.value.join(', ')
  return t('flowBuilder.canvas.moreActions', { list: actions.value.slice(0, 2).join(', '), count: actions.value.length - 2 })
})

// The error handle only appears when the author has opted into handling
// failure, so the common case stays a single-exit card.
const outputHandles = computed(() =>
  props.data?.config?.show_error_handle || props.data?.config?.continue_on_error === false
    ? [
        { id: 'default', label: t('common.done') },
        { id: 'error', label: t('common.error') },
      ]
    : [{ id: 'default', label: t('common.done') }]
)
</script>

<template>
  <BaseNode
    :label="data?.label || $t('flowBuilder.nodeTypes.crm_action')"
    header-class="bg-emerald-600"
    :output-handles="outputHandles"
    :has-input="!data?.isEntryNode"
  >
    <template #icon><Zap class="w-4 h-4" /></template>
    <p class="truncate" :title="summary">{{ summary }}</p>
  </BaseNode>
</template>
