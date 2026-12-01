<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { Checkbox } from '@/components/ui/checkbox'
import { Label } from '@/components/ui/label'
import { Badge } from '@/components/ui/badge'
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger
} from '@/components/ui/accordion'
import type { PermissionGroup } from '@/stores/roles'

const props = defineProps<{
  permissionGroups: PermissionGroup[]
  selectedPermissions: string[]
  disabled?: boolean
}>()

const emit = defineEmits<{
  (e: 'update:selectedPermissions', value: string[]): void
}>()

const { t, te } = useI18n()

// Action labels for better display
const ACTION_LABEL_KEYS = ['read', 'write', 'delete', 'manage', 'export', 'assign']

function getActionLabel(action: string): string {
  if (ACTION_LABEL_KEYS.includes(action)) return t(`roles.actionLabels.${action}`)
  return action.charAt(0).toUpperCase() + action.slice(1)
}

// Resources with a translated name use it; any other resource keeps the
// label the store built for it.
function getGroupLabel(group: PermissionGroup): string {
  const key = `roles.resourceLabels.${group.resource}`
  return te(key) ? t(key) : group.label
}

function isSelected(key: string): boolean {
  return props.selectedPermissions.includes(key)
}

function togglePermission(key: string) {
  if (props.disabled) return

  const newPermissions = isSelected(key)
    ? props.selectedPermissions.filter(p => p !== key)
    : [...props.selectedPermissions, key]

  emit('update:selectedPermissions', newPermissions)
}

function toggleGroup(group: PermissionGroup) {
  if (props.disabled) return

  const groupKeys = group.permissions.map(p => p.key)
  const allSelected = groupKeys.every(key => props.selectedPermissions.includes(key))

  let newPermissions: string[]
  if (allSelected) {
    // Deselect all in group
    newPermissions = props.selectedPermissions.filter(p => !groupKeys.includes(p))
  } else {
    // Select all in group
    const existing = new Set(props.selectedPermissions)
    groupKeys.forEach(key => existing.add(key))
    newPermissions = Array.from(existing)
  }

  emit('update:selectedPermissions', newPermissions)
}

function isGroupFullySelected(group: PermissionGroup): boolean {
  return group.permissions.every(p => props.selectedPermissions.includes(p.key))
}

function isGroupPartiallySelected(group: PermissionGroup): boolean {
  const selectedCount = group.permissions.filter(p =>
    props.selectedPermissions.includes(p.key)
  ).length
  return selectedCount > 0 && selectedCount < group.permissions.length
}

function getSelectedCountForGroup(group: PermissionGroup): number {
  return group.permissions.filter(p => props.selectedPermissions.includes(p.key)).length
}

// Use a reactive value for the accordion - only expand groups with selections
const openGroups = ref<string[]>([])

// Compute groups that have selected permissions
const groupsWithSelections = computed(() => {
  return props.permissionGroups
    .filter(g => g.permissions.some(p => props.selectedPermissions.includes(p.key)))
    .map(g => g.resource)
})

// Sort groups: selected groups first, then in the store's area order.
//
// The store already orders by area of the product; re-sorting alphabetically
// here would undo that and put Accounts next to Automations again.
const sortedPermissionGroups = computed(() => {
  const order = new Map(props.permissionGroups.map((group, index) => [group.resource, index]))

  return [...props.permissionGroups].sort((a, b) => {
    const aHasSelection = a.permissions.some(p => props.selectedPermissions.includes(p.key))
    const bHasSelection = b.permissions.some(p => props.selectedPermissions.includes(p.key))

    // Groups with selections come first
    if (aHasSelection && !bHasSelection) return -1
    if (!aHasSelection && bHasSelection) return 1

    return (order.get(a.resource) ?? 0) - (order.get(b.resource) ?? 0)
  })
})

// Set initial state when component mounts or permission groups load
watch(() => props.permissionGroups, (groups) => {
  if (groups.length > 0 && openGroups.value.length === 0) {
    // On initial load, only expand groups with selections
    openGroups.value = [...groupsWithSelections.value]
  }
}, { immediate: true })

// Auto-expand groups when permissions are selected
watch(() => props.selectedPermissions, (newPerms, oldPerms) => {
  if (!oldPerms) return

  // Find newly selected permissions
  const oldSet = new Set(oldPerms)
  const newlySelected = newPerms.filter(p => !oldSet.has(p))

  if (newlySelected.length > 0) {
    // Find which groups contain the newly selected permissions and expand them
    const groupsToExpand = props.permissionGroups
      .filter(g => g.permissions.some(p => newlySelected.includes(p.key)))
      .map(g => g.resource)

    // Add to openGroups if not already open
    const currentOpen = new Set(openGroups.value)
    groupsToExpand.forEach(g => currentOpen.add(g))
    openGroups.value = [...currentOpen]
  }
})
</script>

<template>
  <div class="space-y-2">
    <!-- Empty state -->
    <div v-if="permissionGroups.length === 0" class="text-center py-8 text-muted-foreground border rounded-lg">
      <p>{{ t('roles.noPermissionsAvailable') }}</p>
    </div>

    <!-- Permission groups -->
    <Accordion v-else type="multiple" v-model="openGroups" class="w-full">
      <AccordionItem
        v-for="group in sortedPermissionGroups"
        :key="group.resource"
        :value="group.resource"
        class="border rounded-lg px-4"
      >
        <AccordionTrigger class="hover:no-underline py-3">
          <div class="flex items-center gap-3">
            <Checkbox
              :checked="isGroupFullySelected(group)"
              :indeterminate="isGroupPartiallySelected(group)"
              :disabled="disabled"
              @click.stop
              @update:checked="toggleGroup(group)"
            />
            <span class="font-medium">{{ getGroupLabel(group) }}</span>
            <Badge variant="secondary" class="ms-2">
              {{ getSelectedCountForGroup(group) }}/{{ group.permissions.length }}
            </Badge>
          </div>
        </AccordionTrigger>
        <AccordionContent>
          <div class="grid grid-cols-2 md:grid-cols-3 gap-3 pb-4 pt-2">
            <div
              v-for="permission in group.permissions"
              :key="permission.key"
              class="flex items-start space-x-2"
            >
              <Checkbox
                :id="permission.key"
                :checked="isSelected(permission.key)"
                :disabled="disabled"
                @update:checked="togglePermission(permission.key)"
              />
              <div class="grid gap-0.5 leading-none">
                <Label
                  :for="permission.key"
                  class="text-sm font-medium cursor-pointer"
                  :class="{ 'text-muted-foreground': disabled }"
                >
                  {{ getActionLabel(permission.action) }}
                </Label>
                <p v-if="permission.description" class="text-xs text-muted-foreground">
                  {{ permission.description }}
                </p>
              </div>
            </div>
          </div>
        </AccordionContent>
      </AccordionItem>
    </Accordion>
  </div>
</template>
