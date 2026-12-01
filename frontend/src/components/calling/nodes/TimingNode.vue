<script setup lang="ts">
import { computed } from 'vue'
import { Clock } from 'lucide-vue-next'
import BaseNode from './BaseNode.vue'
import { useI18n } from 'vue-i18n'

defineOptions({ inheritAttrs: false })

const props = defineProps<{ data: Record<string, any> }>()
const { t } = useI18n()

const summary = computed(() => {
  const c = props.data?.config || {}
  const schedule = c.schedule || []
  const activeDays = schedule.filter((s: any) => s.enabled).length
  return t('calling.nodes.daysActive', { count: activeDays })
})

const outputHandles = computed(() => [
  { id: 'in_hours', label: 'Open', title: t('calling.nodes.handleOpen') },
  { id: 'out_of_hours', label: 'Closed', title: t('calling.nodes.handleClosed') },
])
</script>

<template>
  <BaseNode :label="data?.label || t('calling.nodeTypes.timing')" header-class="bg-cyan-600" :output-handles="outputHandles" :has-input="!data?.isEntryNode">
    <template #icon><Clock class="w-4 h-4" /></template>
    <p class="truncate">{{ summary }}</p>
  </BaseNode>
</template>
