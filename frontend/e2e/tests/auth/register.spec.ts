import { test, expect } from '@playwright/test'
import { ApiHelper } from '../../helpers'
import { createTestScope, SUPER_ADMIN } from '../../framework'

const scope = createTestScope('register')

async function createInviteForRegister(api: ApiHelper, label: string): Promise<string | null> {
  try {
    await api.login(SUPER_ADMIN.email, SUPER_ADMIN.password)
  } catch {
    try {
      await api.login('admin@test.com', 'password')
    } catch {
      return null
    }
  }
  try {
    const org = await api.createOrganization(scope.name(label))
    return await api.createInvite(org.id, { max_uses: 5 })
  } catch {
    return null
  }
}

test.describe('Register', () => {
  test('should show invitation required message without an invite', async ({ page }) => {
    await page.goto('/register')

    await expect(page.locator('input#fullName')).not.toBeVisible()
    await expect(page.locator('input#email')).not.toBeVisible()
    await expect(page.locator('input#password')).not.toBeVisible()

    await expect(page.locator('text=/invite link/i')).toBeVisible()
    await expect(page.getByRole('link', { name: /Sign in/i })).toBeVisible()
  })

  test('should display registration form with an invite link', async ({ page, request }) => {
    const api = new ApiHelper(request)
    const invite = await createInviteForRegister(api, 'display')
    test.skip(!invite, 'Failed to set up test invite')

    await page.goto(`/register?invite=${invite}`)

    await expect(page.locator('input#fullName')).toBeVisible()
    await expect(page.locator('input#email')).toBeVisible()
    await expect(page.locator('input#password')).toBeVisible()
    await expect(page.locator('input#confirmPassword')).toBeVisible()
    await expect(page.locator('button[type="submit"]')).toBeVisible()
  })

  test('should show error for empty fields', async ({ page, request }) => {
    const api = new ApiHelper(request)
    const invite = await createInviteForRegister(api, 'empty')
    test.skip(!invite, 'Failed to set up test invite')

    await page.goto(`/register?invite=${invite}`)
    await page.locator('button[type="submit"]').click()

    const toast = page.locator('[data-sonner-toast]')
    await expect(toast).toBeVisible({ timeout: 5000 })
    await expect(toast).toContainText('fill in all fields')
  })

  test('should show error for mismatched passwords', async ({ page, request }) => {
    const api = new ApiHelper(request)
    const invite = await createInviteForRegister(api, 'mismatch')
    test.skip(!invite, 'Failed to set up test invite')

    await page.goto(`/register?invite=${invite}`)
    await page.locator('input#fullName').fill('Test User')
    await page.locator('input#email').fill(scope.email('mismatch'))
    await page.locator('input#password').fill('password123')
    await page.locator('input#confirmPassword').fill('different123')
    await page.locator('button[type="submit"]').click()

    const toast = page.locator('[data-sonner-toast]')
    await expect(toast).toBeVisible({ timeout: 5000 })
    await expect(toast).toContainText('do not match')
  })

  test('should show error for short password', async ({ page, request }) => {
    const api = new ApiHelper(request)
    const invite = await createInviteForRegister(api, 'short')
    test.skip(!invite, 'Failed to set up test invite')

    await page.goto(`/register?invite=${invite}`)
    await page.locator('input#fullName').fill('Test User')
    await page.locator('input#email').fill(scope.email('short'))
    await page.locator('input#password').fill('short')
    await page.locator('input#confirmPassword').fill('short')
    await page.locator('button[type="submit"]').click()

    const toast = page.locator('[data-sonner-toast]')
    await expect(toast).toBeVisible({ timeout: 5000 })
    await expect(toast).toContainText('at least 8 characters')
  })

  test('should refuse the old organization link', async ({ page }) => {
    await page.goto(`/register?org=00000000-0000-0000-0000-000000000000`)
    await expect(page.locator('input#fullName')).not.toBeVisible()
    await expect(page.locator('text=/invite link/i')).toBeVisible()
  })

  test('should explain an invalid invite link', async ({ page }) => {
    await page.goto('/register?invite=not-a-real-invite')
    await expect(page.locator('input#fullName')).not.toBeVisible()
    await expect(page.locator('text=/expired, been used up or been cancelled/i')).toBeVisible()
  })

  test('should navigate to login page from invitation required', async ({ page }) => {
    await page.goto('/register')
    await page.getByRole('link', { name: /Sign in/i }).click()
    await expect(page).toHaveURL(/\/login/)
  })

  test('should navigate to login page from registration form', async ({ page, request }) => {
    const api = new ApiHelper(request)
    const invite = await createInviteForRegister(api, 'nav')
    test.skip(!invite, 'Failed to set up test invite')

    await page.goto(`/register?invite=${invite}`)
    await page.locator('a').filter({ hasText: /Sign in/i }).click()
    await expect(page).toHaveURL(/\/login/)
  })
})
