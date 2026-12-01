<script setup lang="ts">
import { ref, computed } from 'vue'
import { useRoute } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { authService } from '@/services/api'
import { getErrorMessage } from '@/lib/api-utils'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { toast } from 'vue-sonner'
import { MessageSquare, Loader2 } from 'lucide-vue-next'

// A one-time link an administrator created (review SEC-10). The token is the
// only proof the person needs; the server checks it, uses it up and signs the
// account out everywhere else.
const { t } = useI18n()
const route = useRoute()

const token = computed(() => (route.query.token as string) || '')
const password = ref('')
const confirmPassword = ref('')
const isLoading = ref(false)
const done = ref(false)
const failure = ref('')

async function submit() {
  if (!password.value || password.value.length < 8) {
    toast.error(t('auth.passwordTooShort'))
    return
  }
  if (password.value !== confirmPassword.value) {
    toast.error(t('auth.passwordsMismatch'))
    return
  }
  isLoading.value = true
  try {
    await authService.resetPassword({ token: token.value, password: password.value })
    done.value = true
  } catch (e) {
    failure.value = getErrorMessage(e, t('accountLinks.linkUnusable'))
  } finally {
    isLoading.value = false
  }
}
</script>

<template>
  <div class="min-h-screen flex items-center justify-center bg-background p-4">
    <div class="w-full max-w-md rounded-lg border border-white/[0.08] bg-white/[0.02] backdrop-blur light:bg-white light:border-gray-200 light:shadow-xl">
      <div class="p-8 space-y-1 text-center">
        <div class="flex justify-center mb-4">
          <div class="h-12 w-12 rounded-lg bg-primary flex items-center justify-center">
            <MessageSquare class="h-7 w-7 text-white" />
          </div>
        </div>
        <h2 class="text-2xl font-bold text-white light:text-gray-900">{{ $t('accountLinks.resetTitle') }}</h2>
        <p v-if="!done && !failure && token" class="text-white/50 light:text-gray-500">{{ $t('accountLinks.resetDesc') }}</p>
      </div>

      <!-- Finished, or the link can't be used: say so and offer sign-in. -->
      <template v-if="done || failure || !token">
        <div class="px-8 pb-4">
          <p class="text-sm text-center text-white/70 light:text-gray-600" role="status">
            {{ done ? $t('accountLinks.resetDone') : (failure || $t('accountLinks.linkMissing')) }}
          </p>
        </div>
        <div class="px-8 pb-8">
          <RouterLink to="/login" class="block">
            <Button :variant="done ? 'default' : 'outline'" class="w-full">{{ $t('auth.signIn') }}</Button>
          </RouterLink>
        </div>
      </template>

      <form v-else @submit.prevent="submit">
        <div class="px-8 pb-8 space-y-4">
          <div class="space-y-2">
            <Label for="password" class="text-white/70 light:text-gray-700">{{ $t('accountLinks.newPassword') }}</Label>
            <Input
              id="password"
              v-model="password"
              type="password"
              :placeholder="$t('auth.passwordMinLength')"
              :disabled="isLoading"
              autocomplete="new-password"
            />
          </div>
          <div class="space-y-2">
            <Label for="confirmPassword" class="text-white/70 light:text-gray-700">{{ $t('auth.confirmPassword') }}</Label>
            <Input
              id="confirmPassword"
              v-model="confirmPassword"
              type="password"
              :placeholder="$t('auth.confirmPasswordPlaceholder')"
              :disabled="isLoading"
              autocomplete="new-password"
            />
          </div>
          <Button type="submit" class="w-full" :disabled="isLoading">
            <Loader2 v-if="isLoading" class="me-2 h-4 w-4 animate-spin" />
            {{ $t('accountLinks.resetSubmit') }}
          </Button>
        </div>
      </form>
    </div>
  </div>
</template>
