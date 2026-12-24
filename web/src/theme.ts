import { theme, type ThemeConfig } from "antd";
import { useEffect, useMemo, useState } from "react";
import { usePreferences } from "./store/preferences";

const brand = {
  primary: "#056D37",
  hover: "#045C2E",
  active: "#034B25",
  bright: "#10B981",
  light: "rgba(5, 109, 55, 0.10)",
  focus: "rgba(5, 109, 55, 0.20)",
  disabled: "#8CE0AF",
};

const sharedToken = {
  colorPrimary: brand.primary,
  colorLink: brand.primary,
  colorSuccess: "#047857",
  colorWarning: "#B45309",
  colorError: "#B42318",
  colorInfo: brand.primary,
  borderRadiusXS: 6,
  borderRadiusSM: 8,
  borderRadius: 10,
  borderRadiusLG: 16,
  controlHeight: 38,
  fontSize: 14,
  fontFamily:
    '"SF Pro Text", "SF Pro Display", -apple-system, BlinkMacSystemFont, "Inter", "Plus Jakarta Sans", "PingFang SC", "Noto Sans SC", "Hiragino Sans GB", "Microsoft YaHei", sans-serif',
  fontFamilyCode:
    '"SF Mono", "JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
  wireframe: false,
};

function buildAntdTheme(dark: boolean): ThemeConfig {
  return {
    algorithm: dark ? theme.darkAlgorithm : theme.defaultAlgorithm,
    token: {
      ...sharedToken,
      colorPrimary: dark ? "#34D399" : brand.primary,
      colorPrimaryHover: dark ? "#6EE7B7" : brand.hover,
      colorPrimaryActive: dark ? "#10B981" : brand.active,
      colorBgLayout: dark ? "#0C0D0E" : "#F5F5F7",
      colorBgContainer: dark ? "#161719" : "#FFFFFF",
      colorBgElevated: dark ? "#1E2023" : "#FFFFFF",
      colorBorder: dark ? "rgba(255, 255, 255, 0.15)" : "rgba(0, 0, 0, 0.11)",
      colorBorderSecondary: dark ? "rgba(255, 255, 255, 0.08)" : "rgba(0, 0, 0, 0.06)",
      colorText: dark ? "rgba(255, 255, 255, 0.92)" : "#1D1D1F",
      colorTextSecondary: dark ? "#B8B8BE" : "#424245",
      colorTextTertiary: dark ? "#9E9EA4" : "#55555A",
      colorTextDescription: dark ? "#A1A1A6" : "#4B4B50",
      colorTextQuaternary: dark ? "rgba(255, 255, 255, 0.38)" : "rgba(29, 29, 31, 0.36)",
      colorFillAlter: dark ? "#222428" : "#F2F2F5",
      colorLink: dark ? "#34D399" : brand.primary,
      colorLinkHover: dark ? "#6EE7B7" : brand.hover,
      colorInfo: dark ? "#34D399" : brand.primary,
      colorSuccess: dark ? "#4ADE80" : "#047857",
      colorWarning: dark ? "#FBBF24" : "#B45309",
      colorError: dark ? "#F87171" : "#B42318",
      boxShadow: dark
        ? "0 1px 2px rgba(0, 0, 0, 0.45), 0 8px 24px -6px rgba(0, 0, 0, 0.42)"
        : "0 1px 2px rgba(0, 0, 0, 0.03), 0 8px 24px -10px rgba(0, 0, 0, 0.07)",
      boxShadowSecondary: dark
        ? "0 0 0 1px rgba(255, 255, 255, 0.08), 0 20px 44px -8px rgba(0, 0, 0, 0.65)"
        : "0 2px 8px rgba(0, 0, 0, 0.05), 0 20px 44px -12px rgba(0, 0, 0, 0.14)",
    },
    components: {
      Layout: {
        siderBg: dark ? "#141517" : "#EFEFF2",
        headerBg: dark ? "rgba(18, 19, 21, 0.78)" : "rgba(245, 245, 247, 0.78)",
        bodyBg: dark ? "#0C0D0E" : "#F5F5F7",
      },
      Menu: {
        itemBg: "transparent",
        itemSelectedBg: dark ? "rgba(52, 211, 153, 0.15)" : "rgba(5, 109, 55, 0.10)",
        itemSelectedColor: dark ? "#6EE7B7" : brand.primary,
        itemHoverBg: dark ? "rgba(255, 255, 255, 0.06)" : "rgba(0, 0, 0, 0.045)",
        itemBorderRadius: 10,
        itemHeight: 38,
        itemMarginInline: 4,
      },
      Card: {
        borderRadiusLG: 16,
        paddingLG: 22,
      },
      Table: {
        headerBg: dark ? "#1B1C1F" : "#F9F9FB",
        headerColor: dark ? "#A1A1A6" : "#6E6E73",
        rowHoverBg: dark ? "rgba(255, 255, 255, 0.035)" : "rgba(0, 0, 0, 0.02)",
        borderColor: dark ? "rgba(255, 255, 255, 0.07)" : "rgba(0, 0, 0, 0.05)",
        cellPaddingBlock: 13,
        cellPaddingInline: 14,
      },
      Button: {
        borderRadius: 10,
        controlHeight: 36,
        primaryColor: dark ? "#032215" : "#FFFFFF",
        dangerColor: dark ? "#450A0A" : "#FFFFFF",
        defaultShadow: "none",
        primaryShadow: dark
          ? "0 1px 2px rgba(0, 0, 0, 0.4)"
          : "0 1px 2px rgba(5, 109, 55, 0.18)",
      },
      Input: {
        borderRadius: 10,
        controlHeight: 38,
      },
      Select: {
        borderRadius: 10,
        controlHeight: 38,
      },
      Modal: {
        borderRadiusLG: 18,
      },
      Drawer: {
        paddingLG: 24,
      },
      Tabs: {
        itemSelectedColor: dark ? "#6EE7B7" : brand.primary,
        inkBarColor: dark ? "#34D399" : brand.primary,
        horizontalItemPadding: "10px 4px",
        horizontalItemGutter: 26,
      },
    },
  };
}

export function useResolvedTheme() {
  const mode = usePreferences((state) => state.themeMode);
  const [systemDark, setSystemDark] = useState(
    () => window.matchMedia?.("(prefers-color-scheme: dark)").matches ?? false,
  );

  useEffect(() => {
    const media = window.matchMedia?.("(prefers-color-scheme: dark)");
    if (!media) return;
    const listener = (event: MediaQueryListEvent) => setSystemDark(event.matches);
    media.addEventListener("change", listener);
    return () => media.removeEventListener("change", listener);
  }, []);

  const dark = mode === "dark" || (mode === "system" && systemDark);
  const config = useMemo(() => buildAntdTheme(dark), [dark]);

  useEffect(() => {
    document.documentElement.dataset.theme = dark ? "dark" : "light";
    document.documentElement.style.colorScheme = dark ? "dark" : "light";
    const meta = document.querySelector('meta[name="theme-color"]');
    if (meta) {
      meta.setAttribute("content", dark ? "#0C0D0E" : "#F5F5F7");
    }
  }, [dark]);

  return { dark, config, mode };
}
