<script setup lang="ts">
/**
 * Choose several tags (review FED-05).
 *
 * One picker for the contact form, the contact panel and list filters. The
 * value is a list of tag names; the tag list itself comes from the tags store.
 *
 * - `variant="field"` is a full-width form control with the chosen tags shown
 *   as removable chips below it.
 * - `variant="compact"` is a small "+" button for tight spaces such as the
 *   contact panel; chips are shown the same way unless `showChips` is false
 *   (for example when it is used as a list filter that shows its own state).
 */
import { computed, onMounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { Button } from '@/components/ui/button'
import { TagBadge } from '@/components/ui/tag-badge'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Command, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList } from '@/components/ui/command'
import { Check, ChevronsUpDown, Loader2, Plus, X } from 'lucide-vue-next'
import { useTagsStore } from '@/stores/tags'
import { getTagColorClass } from '@/lib/constants'

const props = withDefaults(defineProps<{
  modelValue: string[]
  variant?: 'field' | 'compact'
  placeholder?: string
  disabled?: boolean
  /** Show the chosen tags only, with no way to change them. */
  readonly?: boolean
  /** Show the chosen tags as removable chips. */
  showChips?: boolean
  /** Text shown when nothing is chosen and chips are on; empty hides it. */
  emptyText?: string
  /** Shows a spinner and blocks changes, e.g. while the parent saves. */
  busy?: boolean
  align?: 'start' | 'center' | 'end'
  /**
   * Keep the list open when clicking outside it. Needed inside a Dialog,
   * where the dialog's focus trap otherwise closes it on the first pick.
   */
  stayOpenOnOutsideClick?: boolean
}>(), {
  variant: 'field',
  placeholder: undefined,
  disabled: false,
  readonly: false,
  showChips: true,
  emptyText: '',
  busy: false,
  align: undefined,
  stayOpenOnOutsideClick: false
})

const emit = defineEmits<{
  'update:modelValue': [tags: string[]]
}>()

const { t } = useI18n()
const tagsStore = useTagsStore()
const open = ref(false)

const locked = computed(() => props.disabled || props.readonly || props.busy)

async function loadTags() {
  try {
    await tagsStore.fetchTags({ limit: 100 })
  } catch {
    // Tags are optional; the picker shows "No tags found".
  }
}

onMounted(() => {
  // Chip colours come from the store, so load it even when read-only.
  if (tagsStore.tags.length === 0) void loadTags()
})

// Refresh on open so tags made elsewhere since the page loaded are offered.
watch(open, (isOpen) => {
  if (isOpen) void loadTags()
})

function isSelected(name: string) {
  return props.modelValue.includes(name)
}

function toggle(name: string) {
  if (locked.value) return
  emit(
    'update:modelValue',
    isSelected(name) ? props.modelValue.filter(n => n !== name) : [...props.modelValue, name]
  )
}

function remove(name: string) {
  if (locked.value) return
  emit('update:modelValue', props.modelValue.filter(n => n !== name))
}

function colorOf(name: string) {
  return tagsStore.getTagByName(name)?.color
}
</script>

<template>
  <div>
    <div v-if="!readonly" :class="variant === 'compact' ? 'flex justify-end' : ''">
      <Popover v-model:open="open">
        <PopoverTrigger as-child>
          <!-- A caller with its own trigger (e.g. a filter icon with a count)
               passes it here; it must be a single focusable element. -->
          <slot name="trigger" :count="modelValue.length" :disabled="disabled">
          <Button
            v-if="variant === 'compact'"
            variant="ghost"
            size="sm"
            class="h-7 px-2"
            :disabled="disabled"
            :aria-label="placeholder ?? t('contacts.addTag')"
          >
            <Plus class="h-3.5 w-3.5" />
          </Button>
          <Button
            v-else
            variant="outline"
            role="combobox"
            class="w-full justify-between"
            :disabled="disabled"
          >
            <span v-if="modelValue.length === 0" class="text-muted-foreground">
              {{ placeholder ?? t('contacts.selectTags') }}
            </span>
            <span v-else>{{ modelValue.length }} {{ t('contacts.tagsSelected') }}</span>
            <ChevronsUpDown class="ml-2 h-4 w-4 shrink-0 opacity-50" />
          </Button>
          </slot>
        </PopoverTrigger>
        <PopoverContent
          :class="variant === 'compact' ? 'w-[200px] p-0' : 'w-[300px] p-0'"
          :align="align ?? (variant === 'compact' ? 'end' : 'start')"
          @interact-outside="(e: Event) => { if (stayOpenOnOutsideClick) e.preventDefault() }"
        >
          <Command>
            <CommandInput :placeholder="t('contacts.searchTags')" />
            <CommandList>
              <CommandEmpty>{{ t('contacts.noTagsFound') }}</CommandEmpty>
              <CommandGroup>
                <CommandItem
                  v-for="tag in tagsStore.tags"
                  :key="tag.name"
                  :value="tag.name"
                  class="flex cursor-pointer items-center gap-2"
                  @select.prevent="toggle(tag.name)"
                >
                  <div class="flex flex-1 items-center gap-2">
                    <span :class="['h-2 w-2 rounded-full', getTagColorClass(tag.color).split(' ')[0]]"></span>
                    <span>{{ tag.name }}</span>
                  </div>
                  <Check v-if="isSelected(tag.name)" class="h-4 w-4 text-primary" />
                </CommandItem>
              </CommandGroup>
            </CommandList>
          </Command>
        </PopoverContent>
      </Popover>
    </div>

    <div v-if="showChips && (modelValue.length > 0 || emptyText || busy)" :class="readonly ? '' : 'mt-2'" class="flex flex-wrap items-center gap-1">
      <TagBadge v-for="name in modelValue" :key="name" :color="colorOf(name)">
        {{ name }}
        <button
          v-if="!disabled && !readonly"
          type="button"
          class="ml-1 rounded-full p-0.5 transition-colors hover:bg-black/10 dark:hover:bg-white/10"
          :disabled="busy"
          :aria-label="t('contacts.removeTag')"
          @click.stop="remove(name)"
        >
          <X class="h-3 w-3" />
        </button>
      </TagBadge>
      <span v-if="modelValue.length === 0 && emptyText" class="text-sm text-muted-foreground">{{ emptyText }}</span>
      <Loader2 v-if="busy" class="h-4 w-4 animate-spin text-muted-foreground" />
    </div>
  </div>
</template>
