import i18n, { type BackendModule, type ResourceKey } from "i18next";
import { initReactI18next } from "react-i18next";

export const SUPPORTED_LANGUAGES = ["zh-CN", "en-US"] as const;
export type SupportedLanguage = (typeof SUPPORTED_LANGUAGES)[number];

export const DEFAULT_LANGUAGE: SupportedLanguage = "zh-CN";
export const LANGUAGE_STORAGE_KEY = "rag-language";
const PREFERENCES_STORAGE_KEY = "rag-workbench-preferences";

type LocaleBundle = Record<string, unknown>;

const localeLoaders: Record<SupportedLanguage, () => Promise<LocaleBundle>> = {
  "zh-CN": () => import("./locales/zh-CN").then((mod) => mod.default),
  "en-US": () => import("./locales/en-US").then((mod) => mod.default),
};

const inFlightLoads = new Map<SupportedLanguage, Promise<LocaleBundle>>();
let languageChangeSeq = 0;

export function normalizeLanguage(language: string | null | undefined): SupportedLanguage {
  if (language === "en-US" || language?.toLowerCase().startsWith("en")) {
    return "en-US";
  }
  return DEFAULT_LANGUAGE;
}

function readStoredLanguage(): SupportedLanguage {
  try {
    const direct = globalThis.localStorage?.getItem(LANGUAGE_STORAGE_KEY);
    if (direct) return normalizeLanguage(direct);
    const persisted = globalThis.localStorage?.getItem(PREFERENCES_STORAGE_KEY);
    if (persisted) {
      const parsed = JSON.parse(persisted) as { state?: { language?: string } };
      if (parsed.state?.language) return normalizeLanguage(parsed.state.language);
    }
  } catch {
    // Ignore storage errors in restricted environments.
  }
  return DEFAULT_LANGUAGE;
}

async function fetchLocaleBundle(language: SupportedLanguage): Promise<LocaleBundle> {
  if (i18n.isInitialized && i18n.hasResourceBundle(language, "translation")) {
    return i18n.getResourceBundle(language, "translation") as LocaleBundle;
  }
  let pending = inFlightLoads.get(language);
  if (!pending) {
    pending = localeLoaders[language]()
      .then((bundle) => {
        if (i18n.isInitialized) {
          i18n.addResourceBundle(language, "translation", bundle, true, true);
        }
        return bundle;
      })
      .finally(() => {
        inFlightLoads.delete(language);
      });
    inFlightLoads.set(language, pending);
  }
  return pending;
}

export async function ensureLanguageLoaded(language: string): Promise<SupportedLanguage> {
  const target = normalizeLanguage(language);
  await fetchLocaleBundle(target);
  return target;
}

export async function setLanguage(language: string): Promise<SupportedLanguage> {
  const target = normalizeLanguage(language);
  const seq = ++languageChangeSeq;
  await fetchLocaleBundle(target);
  if (seq !== languageChangeSeq) {
    return normalizeLanguage(i18n.language);
  }
  try {
    globalThis.localStorage?.setItem(LANGUAGE_STORAGE_KEY, target);
  } catch {
    // Ignore storage errors in restricted environments.
  }
  await baseChangeLanguage(target);
  return target;
}

const lazyLocaleBackend: BackendModule = {
  type: "backend",
  callbackApi: true,
  init() {},
  read(language, namespace, callback) {
    if (namespace !== "translation") {
      callback(null, {});
      return;
    }
    const target = normalizeLanguage(language);
    fetchLocaleBundle(target)
      .then((bundle) => callback(null, bundle as ResourceKey))
      .catch((error: unknown) => callback(error instanceof Error ? error : new Error(String(error)), null));
  },
};

const initialLanguage = readStoredLanguage();
const initialResources: Record<string, { translation: LocaleBundle }> = {};

if (import.meta.env.MODE === "test") {
  // Preload both locales in Vitest so synchronous enum/translation assertions
  // across existing test suites work without changing every caller.
  const [zhBundle, enBundle] = await Promise.all([
    localeLoaders["zh-CN"](),
    localeLoaders["en-US"](),
  ]);
  initialResources["zh-CN"] = { translation: zhBundle };
  initialResources["en-US"] = { translation: enBundle };
} else {
  initialResources[initialLanguage] = {
    translation: await localeLoaders[initialLanguage](),
  };
}

await i18n
  .use(lazyLocaleBackend)
  .use(initReactI18next)
  .init({
    resources: initialResources,
    lng: initialLanguage,
    fallbackLng: false,
    supportedLngs: [...SUPPORTED_LANGUAGES],
    load: "currentOnly",
    partialBundledLanguages: true,
    interpolation: { escapeValue: false },
  });

const baseChangeLanguage = i18n.changeLanguage.bind(i18n);
i18n.changeLanguage = (async (
  lng?: string,
  callback?: Parameters<typeof i18n.changeLanguage>[1],
) => {
  const target = normalizeLanguage(lng ?? i18n.language);
  const seq = ++languageChangeSeq;
  try {
    await fetchLocaleBundle(target);
  } catch (error) {
    if (seq === languageChangeSeq) {
      callback?.(error as Error, i18n.t);
    }
    throw error;
  }
  if (seq !== languageChangeSeq) {
    callback?.(null, i18n.t);
    return i18n.t;
  }
  return baseChangeLanguage(target, callback);
}) as typeof i18n.changeLanguage;

export default i18n;
