<script setup lang="ts">
import { computed } from 'vue'
import { Users } from 'lucide-vue-next'
import BaseNode from './BaseNode.vue'
import { useI18n } from 'vue-i18n'
import { useTeamsStore } from '@/stores/teams'

defineOptions({ inheritAttrs: false })

const props = defineProps<{ data: Record<string, any> }>()
const { t } = useI18n()
const teamsStore = useTeamsStore()

const summary = computed(() => {
  const teamId = props.data?.config?.team_id
  if (!teamId) return t('calling.nodes.noTeam')
  const team = teamsStore.teams.find(t => t.id === teamId)
  return team?.name || t('calling.nodes.noTeam')
})
</script>

<template>
  <BaseNode :label="data?.label || t('calling.nodeTypes.transfer')" header-class="bg-amber-600" :output-handles="[{ id: 'completed', label: t('calling.nodes.handleCompleted') }, { id: 'no_answer', label: t('calling.nodes.handleNoAnswer') }]" :has-input="!data?.isEntryNode">
    <template #icon><Users class="w-4 h-4" /></template>
    <p class="truncate">{{ summary }}</p>
  </BaseNode>
</template>
