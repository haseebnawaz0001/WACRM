<script setup lang="ts">
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Button } from '@/components/ui/button'
import { Loader2 } from 'lucide-vue-next'

const open = defineModel<boolean>('open', { default: false })

const props = withDefaults(defineProps<{
  title?: string
  editTitle?: string
  createTitle?: string
  description?: string
  editDescription?: string
  createDescription?: string
  isEditing?: boolean
  isSubmitting?: boolean
  submitLabel?: string
  editSubmitLabel?: string
  createSubmitLabel?: string
  cancelLabel?: string
  maxWidth?: string
}>(), {
  title: '',
  description: '',
  isEditing: false,
  isSubmitting: false,
  submitLabel: '',
  maxWidth: 'max-w-md',
})

const { t } = useI18n()

const emit = defineEmits<{
  submit: []
  cancel: []
}>()

function handleSubmit() {
  emit('submit')
}

function handleCancel() {
  open.value = false
  emit('cancel')
}

const computedTitle = computed(() => {
  if (props.title) return props.title
  return props.isEditing
    ? props.editTitle ?? t('common.editItem')
    : props.createTitle ?? t('common.createItem')
})

const computedDescription = computed(() => {
  if (props.description) return props.description
  return props.isEditing
    ? props.editDescription ?? t('common.editItemDesc')
    : props.createDescription ?? t('common.createItemDesc')
})

const computedSubmitLabel = computed(() => {
  if (props.submitLabel) return props.submitLabel
  return props.isEditing
    ? props.editSubmitLabel ?? t('common.update')
    : props.createSubmitLabel ?? t('common.create')
})
</script>

<script lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
</script>

<template>
  <Dialog v-model:open="open">
    <DialogContent :class="[maxWidth, 'max-h-[90vh] overflow-y-auto']">
      <DialogHeader>
        <DialogTitle>{{ computedTitle }}</DialogTitle>
        <DialogDescription>{{ computedDescription }}</DialogDescription>
      </DialogHeader>

      <div class="py-4">
        <slot />
      </div>

      <DialogFooter>
        <Button variant="outline" size="sm" @click="handleCancel">
          {{ cancelLabel ?? t('common.cancel') }}
        </Button>
        <Button size="sm" @click="handleSubmit" :disabled="isSubmitting">
          <Loader2 v-if="isSubmitting" class="h-4 w-4 mr-2 animate-spin" />
          {{ computedSubmitLabel }}
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>
