import { createI18n } from 'vue-i18n'

type LocaleCode = 'en' | 'zh'

type LocaleMessages = Record<string, any>

const LOCALE_KEY = 'sub2api_locale'
const DEFAULT_LOCALE: LocaleCode = 'en'

type LocaleLoaders = Record<LocaleCode, () => Promise<{ default: LocaleMessages }>>
const localeLoaders: LocaleLoaders = {
  en: () => import('./locales/en/base'),
  zh: () => import('./locales/zh/base')
}

// The full dictionary reuses the base chunk. Only authenticated admin routes need it.
const adminLocaleLoaders: LocaleLoaders = {
  en: () => import('./locales/en'),
  zh: () => import('./locales/zh')
}

function isLocaleCode(value: string): value is LocaleCode {
  return value === 'en' || value === 'zh'
}

function getDefaultLocale(): LocaleCode {
  const saved = localStorage.getItem(LOCALE_KEY)
  if (saved && isLocaleCode(saved)) {
    return saved
  }

  const browserLang = navigator.language.toLowerCase()
  if (browserLang.startsWith('zh')) {
    return 'zh'
  }

  return DEFAULT_LOCALE
}

export const i18n = createI18n({
  legacy: false,
  locale: getDefaultLocale(),
  fallbackLocale: DEFAULT_LOCALE,
  messages: {},
  // 禁用 HTML 消息警告 - 引导步骤使用富文本内容（driver.js 支持 HTML）
  // 这些内容是内部定义的，不存在 XSS 风险
  warnHtmlMessage: false
})

const loadedLocales = new Map<LocaleCode, 'base' | 'full'>()
let adminRoute = false

export async function loadLocaleMessages(locale: LocaleCode, includeAdmin = false): Promise<void> {
  const loaded = loadedLocales.get(locale)
  if (loaded === 'full' || (loaded === 'base' && !includeAdmin)) return

  const loader = includeAdmin ? adminLocaleLoaders[locale] : localeLoaders[locale]
  const messages = await loader()
  // A slower base request must never replace a full locale loaded during navigation.
  if (loadedLocales.get(locale) === 'full') return
  i18n.global.setLocaleMessage(locale, messages.default)
  loadedLocales.set(locale, includeAdmin ? 'full' : 'base')
}

export async function prepareRouteLocale(needsAdmin: boolean): Promise<void> {
  adminRoute = needsAdmin
  if (needsAdmin) await loadLocaleMessages(getLocale(), true)
}

export async function initI18n(): Promise<void> {
  const current = getLocale()
  await loadLocaleMessages(current)
  document.documentElement.setAttribute('lang', current)
}

export async function setLocale(locale: string): Promise<void> {
  if (!isLocaleCode(locale)) {
    return
  }

  const needsAdmin = adminRoute
  await loadLocaleMessages(locale, needsAdmin)
  // The user may have entered an admin view while the language was switching.
  if (!needsAdmin && adminRoute) await loadLocaleMessages(locale, true)
  i18n.global.locale.value = locale
  localStorage.setItem(LOCALE_KEY, locale)
  document.documentElement.setAttribute('lang', locale)

  // 同步更新浏览器页签标题，使其跟随语言切换
  const { resolveRouteDocumentTitle } = await import('@/router/title')
  const { default: router } = await import('@/router')
  const { useAppStore } = await import('@/stores/app')
  const { useAuthStore } = await import('@/stores/auth')
  const { useAdminSettingsStore } = await import('@/stores/adminSettings')
  const route = router.currentRoute.value
  const appStore = useAppStore()
  const authStore = useAuthStore()
  const adminSettingsStore = useAdminSettingsStore()
  const customMenuItems = [
    ...(appStore.cachedPublicSettings?.custom_menu_items ?? []),
    ...(authStore.isAdmin ? adminSettingsStore.customMenuItems : []),
  ]
  document.title = resolveRouteDocumentTitle(route, appStore.siteName, customMenuItems)
}

export function getLocale(): LocaleCode {
  const current = i18n.global.locale.value
  return isLocaleCode(current) ? current : DEFAULT_LOCALE
}

export const availableLocales = [
  { code: 'en', name: 'English', flag: '🇺🇸' },
  { code: 'zh', name: '中文', flag: '🇨🇳' }
] as const

export default i18n
