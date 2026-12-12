import { beforeEach, describe, expect, it, vi } from 'vitest'

vi.mock('@/router', () => ({ default: { currentRoute: { value: { meta: {} } } } }))
vi.mock('@/router/title', () => ({ resolveRouteDocumentTitle: () => 'test' }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({}) }))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ isAdmin: true }) }))
vi.mock('@/stores/adminSettings', () => ({ useAdminSettingsStore: () => ({ customMenuItems: [] }) }))

describe('route-specific locale loading', () => {
  beforeEach(() => {
    vi.resetModules()
    localStorage.setItem('sub2api_locale', 'zh')
  })

  it('keeps shared labels on user pages while excluding the full admin dictionary', async () => {
    const { initI18n, i18n, prepareRouteLocale, setLocale } = await import('../index')
    await initI18n()
    await prepareRouteLocale(false)
    for (const locale of ['zh', 'en']) {
      if (locale === 'en') await setLocale('en')
      expect(document.documentElement.lang).toBe(locale)
      expect(i18n.global.te('admin.dashboard.title', locale)).toBe(false)
      expect(i18n.global.getLocaleMessage(locale)).not.toHaveProperty('adminAccessKeys')
      for (const key of [
        'admin.users.roles.user',
        'admin.users.roles.admin',
        'admin.accounts.status.active',
        'admin.dashboard.tokenUsageTrend',
        'admin.dashboard.noDataAvailable',
        'admin.usage.cacheReadTokens',
        'admin.usage.billingModeToken',
        'admin.availableChannels.pricing.cacheReadPrice',
        'admin.settings.payment.field_certSerial'
      ]) {
        expect(i18n.global.te(key, locale), key).toBe(true)
      }
    }
  })

  it('loads full messages for admin deep links and language switches without downgrading them', async () => {
    const { initI18n, i18n, loadLocaleMessages, prepareRouteLocale, setLocale } = await import('../index')
    await Promise.all([initI18n(), prepareRouteLocale(true)])
    expect(i18n.global.getLocaleMessage('zh')).toEqual((await import('../locales/zh')).default)
    await setLocale('en')
    expect(i18n.global.getLocaleMessage('en')).toEqual((await import('../locales/en')).default)
    await prepareRouteLocale(false)
    await loadLocaleMessages('en')
    expect(i18n.global.te('admin.dashboard.title', 'en')).toBe(true)
  })

  it('stops requesting admin messages after leaving the admin area', async () => {
    const { i18n, prepareRouteLocale, setLocale } = await import('../index')
    await prepareRouteLocale(true)
    await prepareRouteLocale(false)
    await setLocale('en')
    expect(i18n.global.te('admin.dashboard.title', 'en')).toBe(false)
  })
})
