<script setup lang="ts">
import type { HTMLAttributes } from 'vue'
import { AlertCircle } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { cn } from '@/lib/utils'

defineProps<{
  title?: string
  description?: string
  class?: HTMLAttributes['class']
  retryLabel?: string
}>()

defineEmits<{
  retry: []
}>()
</script>

<template>
  <div
    :class="cn('flex flex-col items-center justify-center py-12 px-4 text-center', $props.class)"
    role="alert"
  >
    <div class="mb-4 flex h-14 w-14 items-center justify-center rounded-full bg-destructive/15 ring-1 ring-destructive/20">
      <AlertCircle class="h-7 w-7 text-destructive" />
    </div>
    <h3 class="text-lg font-semibold text-foreground">
      <slot name="title">{{ title ?? $t('common.loadErrorTitle') }}</slot>
    </h3>
    <p class="mt-1 max-w-sm text-sm text-muted-foreground">
      <slot name="description">{{ description ?? $t('common.loadErrorDescription') }}</slot>
    </p>
    <div class="mt-4">
      <slot name="action">
        <Button variant="outline" size="sm" @click="$emit('retry')">
          {{ retryLabel ?? $t('common.retry') }}
        </Button>
      </slot>
    </div>
  </div>
</template>
