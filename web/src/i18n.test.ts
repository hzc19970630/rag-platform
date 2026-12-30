import { afterEach, describe, expect, it } from "vitest";
import i18n, {
  DEFAULT_LANGUAGE,
  LANGUAGE_STORAGE_KEY,
  ensureLanguageLoaded,
  normalizeLanguage,
  setLanguage,
} from "./i18n";
import enUS from "./locales/en-US";
import zhCN from "./locales/zh-CN";

function keyPaths(value: unknown, prefix = ""): string[] {
  if (!value || typeof value !== "object") return [prefix];
  return Object.entries(value as Record<string, unknown>).flatMap(([key, child]) => (
    keyPaths(child, prefix ? `${prefix}.${key}` : key)
  ));
}

function bundle(language: string): unknown {
  return i18n.getResourceBundle(language, "translation") ?? {};
}

describe("translation resources", () => {
  afterEach(async () => {
    localStorage.removeItem(LANGUAGE_STORAGE_KEY);
    await ensureLanguageLoaded("zh-CN");
    await ensureLanguageLoaded("en-US");
    await i18n.changeLanguage(DEFAULT_LANGUAGE);
  });

  it("keeps the zh-CN and en-US locale modules and loaded bundles in 100% key parity", () => {
    const zhKeys = keyPaths(zhCN).sort();
    const enKeys = keyPaths(enUS).sort();
    expect(zhKeys.length).toBeGreaterThan(1000);
    expect(enKeys).toEqual(zhKeys);
    expect(keyPaths(bundle("en-US")).sort()).toEqual(keyPaths(bundle("zh-CN")).sort());
  });

  it("normalizes supported and fallback language identifiers", () => {
    expect(normalizeLanguage("zh-CN")).toBe("zh-CN");
    expect(normalizeLanguage("en-US")).toBe("en-US");
    expect(normalizeLanguage("en")).toBe("en-US");
    expect(normalizeLanguage("fr-FR")).toBe(DEFAULT_LANGUAGE);
    expect(normalizeLanguage(null)).toBe(DEFAULT_LANGUAGE);
    expect(normalizeLanguage(undefined)).toBe(DEFAULT_LANGUAGE);
  });

  it("dynamically loads an unloaded locale when changeLanguage is called", async () => {
    i18n.removeResourceBundle("en-US", "translation");
    expect(i18n.hasResourceBundle("en-US", "translation")).toBe(false);

    await i18n.changeLanguage("en-US");

    expect(i18n.hasResourceBundle("en-US", "translation")).toBe(true);
    expect(i18n.language).toBe("en-US");
    expect(i18n.t("brand")).toBe(enUS.brand);
  });

  it("loads via setLanguage and deduplicates concurrent ensureLanguageLoaded calls", async () => {
    i18n.removeResourceBundle("en-US", "translation");
    expect(i18n.hasResourceBundle("en-US", "translation")).toBe(false);

    const [first, second] = await Promise.all([
      ensureLanguageLoaded("en-US"),
      ensureLanguageLoaded("en-US"),
    ]);
    expect(first).toBe("en-US");
    expect(second).toBe("en-US");
    expect(i18n.hasResourceBundle("en-US", "translation")).toBe(true);

    i18n.removeResourceBundle("zh-CN", "translation");
    expect(i18n.hasResourceBundle("zh-CN", "translation")).toBe(false);

    const active = await setLanguage("zh-CN");
    expect(active).toBe("zh-CN");
    expect(localStorage.getItem(LANGUAGE_STORAGE_KEY)).toBe("zh-CN");
    expect(i18n.hasResourceBundle("zh-CN", "translation")).toBe(true);
    expect(i18n.t("brand")).toBe(zhCN.brand);
  });

  it("loads an unloaded locale through the i18next backend plugin on reloadResources", async () => {
    i18n.removeResourceBundle("en-US", "translation");
    expect(i18n.hasResourceBundle("en-US", "translation")).toBe(false);

    await i18n.reloadResources("en-US", "translation");

    expect(i18n.hasResourceBundle("en-US", "translation")).toBe(true);
    expect(i18n.t("brand", { lng: "en-US" })).toBe(enUS.brand);
  });

  it("keeps the latest language when rapid language switches resolve out of order", async () => {
    i18n.removeResourceBundle("en-US", "translation");
    expect(i18n.language).toBe("zh-CN");

    const first = i18n.changeLanguage("en-US");
    const second = i18n.changeLanguage("zh-CN");
    await Promise.all([first, second]);

    expect(i18n.language).toBe("zh-CN");
    expect(i18n.t("brand")).toBe(zhCN.brand);
  });
});
