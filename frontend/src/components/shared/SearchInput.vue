<script setup lang="ts">
import { Input } from '@/components/ui/input'
import { Search, X } from 'lucide-vue-next'
import { useI18n } from 'vue-i18n'

const model = defineModel<string>({ default: '' })

defineProps<{
  placeholder?: string
  class?: string
}>()

const { t } = useI18n()

function clear() {
  model.value = ''
}
</script>

<template>
  <div class="relative" :class="$props.class">
    <Search class="absolute left-3 top-1/2 -translate-y-1/2 h-4 w-4 text-muted-foreground" />
    <Input
      v-model="model"
      :placeholder="placeholder ?? t('common.searchEllipsis')"
      class="pl-9 pr-8"
    />
    <button
      v-if="model"
      type="button"
      class="absolute right-2 top-1/2 -translate-y-1/2 h-5 w-5 rounded-full hover:bg-muted flex items-center justify-center"
      :aria-label="t('common.clearSearch')"
      @click="clear"
    >
      <X class="h-3 w-3 text-muted-foreground" />
    </button>
  </div>
</template>
