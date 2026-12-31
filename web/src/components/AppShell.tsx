import {
  AppstoreOutlined,
  CheckOutlined,
  ControlOutlined,
  DesktopOutlined,
  GlobalOutlined,
  LinkOutlined,
  LogoutOutlined,
  MenuFoldOutlined,
  MenuOutlined,
  MenuUnfoldOutlined,
  MessageOutlined,
  MoonOutlined,
  SafetyCertificateOutlined,
  SearchOutlined,
  SunOutlined,
} from "@ant-design/icons";
import { useQueryClient } from "@tanstack/react-query";
import { Avatar, Button, Drawer, Dropdown, Flex, Grid, Input, Layout, Menu, Modal, Spin, Tooltip, Typography, type MenuProps } from "antd";
import { Suspense, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { Outlet, useLocation, useNavigate } from "react-router-dom";
import { api } from "../api/client";
import { useKnowledgeBases } from "../api/hooks";
import { usePermissions } from "../session";
import { clampSidebarWidth, SIDEBAR_MAX_WIDTH, SIDEBAR_MIN_WIDTH, usePreferences, type Language, type ThemeMode } from "../store/preferences";

const { Sider, Content } = Layout;

export function useNavigation() {
  const { canChat, canAdmin } = usePermissions();
  const { t } = useTranslation();
  return useMemo<MenuProps["items"]>(() => {
    const items: MenuProps["items"] = [{ key: "knowledge-bases", icon: <AppstoreOutlined />, label: t("nav.knowledgeBases") }];
    if (canChat) items.push({ key: "chat", icon: <MessageOutlined />, label: t("nav.chat") });
    if (canAdmin) items.push({ key: "admin", icon: <SafetyCertificateOutlined />, label: t("nav.admin") });
    if (canAdmin) items.push({ key: "ops", icon: <ControlOutlined />, label: t("nav.ops") });
    if (canAdmin) items.push({ key: "mcp", icon: <LinkOutlined />, label: t("nav.mcp") });
    return items;
  }, [canChat, canAdmin, t]);
}

function SidebarContent({ collapsed, onNavigate }: { collapsed: boolean; onNavigate?: () => void }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const location = useLocation();
  const queryClient = useQueryClient();
  const { me, canChat, canAdmin } = usePermissions();
  const flatItems = useNavigation();
  const themeMode = usePreferences((state) => state.themeMode);
  const setThemeMode = usePreferences((state) => state.setThemeMode);
  const language = usePreferences((state) => state.language);
  const setLanguage = usePreferences((state) => state.setLanguage);

  const groupedItems = useMemo<MenuProps["items"]>(() => {
    const workspaceChildren: MenuProps["items"] = [
      { key: "knowledge-bases", icon: <AppstoreOutlined />, label: t("nav.knowledgeBases") },
      ...(canChat ? [{ key: "chat", icon: <MessageOutlined />, label: t("nav.chat") }] : []),
    ];
    const sections: MenuProps["items"] = [
      { type: "group", label: t("nav.workspace", { defaultValue: "工作台" }), children: workspaceChildren },
    ];
    if (canAdmin) {
      sections.push({
        type: "group",
        label: t("nav.administration", { defaultValue: "系统与接入" }),
        children: [
          { key: "admin", icon: <SafetyCertificateOutlined />, label: t("nav.admin") },
          { key: "ops", icon: <ControlOutlined />, label: t("nav.ops") },
          { key: "mcp", icon: <LinkOutlined />, label: t("nav.mcp") },
        ],
      });
    }
    return sections;
  }, [canChat, canAdmin, t]);

  const selected = location.pathname.startsWith("/chat")
    ? "chat"
    : location.pathname.startsWith("/admin")
      ? "admin"
      : location.pathname.startsWith("/ops")
        ? "ops"
        : location.pathname.startsWith("/mcp")
          ? "mcp"
          : "knowledge-bases";

  async function logout() {
    try {
      await api("/auth/logout", { method: "POST" });
    } catch {
      // A dead session is indistinguishable from a successful logout here.
    }
    queryClient.clear();
    navigate("/login", { replace: true });
  }

  const themeIcon = themeMode === "dark" ? <MoonOutlined /> : themeMode === "light" ? <SunOutlined /> : <DesktopOutlined />;
  const initials = (me.principal.subjectId?.trim()[0] ?? "U").toUpperCase();

  return (
    <Flex vertical className="sidebar-inner" justify="space-between">
      <div>
        <div className={collapsed ? "brand brand-collapsed" : "brand"}>
          <span className="brand-mark" aria-hidden="true">R</span>
          {!collapsed && <span className="brand-name">{t("brand")}</span>}
        </div>
        <Menu
          mode="inline"
          selectedKeys={[selected]}
          items={collapsed ? flatItems : groupedItems}
          onClick={({ key }) => {
            navigate(`/${key}`);
            onNavigate?.();
          }}
          className="sidebar-menu"
          inlineCollapsed={collapsed}
        />
      </div>
      <div className="sidebar-footer">
        {!collapsed && (
          <div className="sidebar-identity">
            <Avatar className="sidebar-avatar" size={30}>{initials}</Avatar>
            <div className="sidebar-identity-text">
              <Typography.Text strong ellipsis>{me.principal.subjectId}</Typography.Text>
              <Typography.Text type="secondary" className="tabular-nums" ellipsis>{me.principal.tenantId}</Typography.Text>
            </div>
          </div>
        )}
        <div className={collapsed ? "sidebar-actions sidebar-actions-collapsed" : "sidebar-actions"}>
          <Dropdown
            trigger={["click"]}
            placement={collapsed ? "rightBottom" : "topLeft"}
            menu={{
              items: [
                { key: "light", icon: <SunOutlined />, label: t("theme.light", { defaultValue: "浅色" }), extra: themeMode === "light" ? <CheckOutlined aria-hidden="true" /> : undefined },
                { key: "dark", icon: <MoonOutlined />, label: t("theme.dark", { defaultValue: "深色" }), extra: themeMode === "dark" ? <CheckOutlined aria-hidden="true" /> : undefined },
                { key: "system", icon: <DesktopOutlined />, label: t("theme.system", { defaultValue: "跟随系统" }), extra: themeMode === "system" ? <CheckOutlined aria-hidden="true" /> : undefined },
              ],
              onClick: ({ key }) => setThemeMode(key as ThemeMode),
            }}
          >
            {collapsed ? (
              <Tooltip placement="right" title={t("theme.label", { defaultValue: "外观主题" })}>
                <Button type="text" size="small" aria-label={t("theme.label", { defaultValue: "Theme" })} icon={themeIcon} />
              </Tooltip>
            ) : (
              <Button
                type="text"
                size="small"
                className="sidebar-utility-btn"
                aria-label={`${t("theme.label", { defaultValue: "Theme" })}: ${t(`theme.${themeMode}`, { defaultValue: themeMode })}`}
                icon={themeIcon}
              >
                {t(`theme.${themeMode}`, { defaultValue: themeMode })}
              </Button>
            )}
          </Dropdown>
          <Dropdown
            trigger={["click"]}
            placement={collapsed ? "rightBottom" : "topRight"}
            menu={{
              items: [
                { key: "zh-CN", label: "简体中文", extra: language === "zh-CN" ? <CheckOutlined aria-hidden="true" /> : undefined },
                { key: "en-US", label: "English", extra: language === "en-US" ? <CheckOutlined aria-hidden="true" /> : undefined },
              ],
              onClick: ({ key }) => setLanguage(key as Language),
            }}
          >
            {collapsed ? (
              <Tooltip placement="right" title={t("language.label", { defaultValue: "切换语言" })}>
                <Button type="text" size="small" aria-label={t("language.label", { defaultValue: "Language" })} icon={<GlobalOutlined />} />
              </Tooltip>
            ) : (
              <Button
                type="text"
                size="small"
                className="sidebar-utility-btn"
                aria-label={`${t("language.label", { defaultValue: "Language" })}: ${language === "zh-CN" ? "中文" : "EN"}`}
                icon={<GlobalOutlined />}
              >
                {language === "zh-CN" ? "中文" : "EN"}
              </Button>
            )}
          </Dropdown>
          {!me.developmentIdentity && (
            <Tooltip placement={collapsed ? "right" : "top"} title={t("auth.logout")}>
              <Button type="text" size="small" aria-label={t("auth.logout")} icon={<LogoutOutlined />} onClick={() => void logout()} />
            </Tooltip>
          )}
        </div>
      </div>
    </Flex>
  );
}

export function AppShell() {
  const { t } = useTranslation();
  const screens = Grid.useBreakpoint();
  const navigate = useNavigate();
  const collapsed = usePreferences((state) => state.sidebarCollapsed);
  const setCollapsed = usePreferences((state) => state.setSidebarCollapsed);
  const width = usePreferences((state) => state.sidebarWidth);
  const setWidth = usePreferences((state) => state.setSidebarWidth);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [searchOpen, setSearchOpen] = useState(false);
  const [search, setSearch] = useState("");
  const dragging = useRef(false);
  const prevLg = useRef<boolean | undefined>(undefined);
  const compact = screens.md === false;
  const knowledgeBases = useKnowledgeBases();

  useEffect(() => {
    if (typeof screens.lg !== "boolean") return;
    const enteredTablet = (prevLg.current === undefined || prevLg.current === true)
      && screens.lg === false
      && screens.md !== false;
    prevLg.current = screens.lg;
    if (enteredTablet) {
      setCollapsed(true);
    }
  }, [screens.lg, screens.md, setCollapsed]);

  useEffect(() => {
    const listener = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        setSearchOpen(true);
      }
    };
    window.addEventListener("keydown", listener);
    return () => window.removeEventListener("keydown", listener);
  }, []);

  useEffect(() => {
    const move = (event: PointerEvent) => {
      if (!dragging.current) return;
      setWidth(clampSidebarWidth(event.clientX));
    };
    const stop = () => { dragging.current = false; document.body.classList.remove("resizing"); };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", stop);
    window.addEventListener("pointercancel", stop);
    return () => {
      dragging.current = false;
      document.body.classList.remove("resizing");
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", stop);
      window.removeEventListener("pointercancel", stop);
    };
  }, [setWidth]);

  const filtered = (knowledgeBases.data ?? []).filter((kb) => {
    const needle = search.trim().toLowerCase();
    return !needle || kb.name.toLowerCase().includes(needle) || kb.description.toLowerCase().includes(needle);
  });

  function selectKnowledgeBase(kbId: string) {
    setSearchOpen(false);
    setSearch("");
    navigate(`/knowledge-bases/${encodeURIComponent(kbId)}`);
  }

  return (
    <Layout className="app-shell">
      <a className="skip-link" href="#main-content">
        {t("nav.skipToContent", { defaultValue: "跳转到正文" })}
      </a>
      {compact ? (
        <Drawer
          open={drawerOpen}
          placement="left"
          size={260}
          onClose={() => setDrawerOpen(false)}
          styles={{ body: { padding: 0 } }}
          title={null}
        >
          <SidebarContent collapsed={false} onNavigate={() => setDrawerOpen(false)} />
        </Drawer>
      ) : (
        <Sider
          className="app-sider"
          theme="light"
          width={width}
          collapsedWidth={56}
          collapsed={collapsed}
          trigger={null}
        >
          <SidebarContent collapsed={collapsed} />
          {!collapsed && (
            <div
              className="sidebar-resizer"
              role="separator"
              aria-orientation="vertical"
              aria-label="Resize sidebar"
              aria-valuemin={SIDEBAR_MIN_WIDTH}
              aria-valuemax={SIDEBAR_MAX_WIDTH}
              aria-valuenow={width}
              tabIndex={0}
              onPointerDown={() => {
                dragging.current = true;
                document.body.classList.add("resizing");
              }}
              onKeyDown={(event) => {
                if (event.key === "ArrowLeft") setWidth(width - 8);
                if (event.key === "ArrowRight") setWidth(width + 8);
              }}
            />
          )}
        </Sider>
      )}
      <Layout className="app-main">
        <header className="app-topbar">
          <Flex align="center">
            <Button
              type="text"
              aria-label={compact ? "open navigation" : collapsed ? "expand navigation" : "collapse navigation"}
              icon={compact ? <MenuOutlined /> : collapsed ? <MenuUnfoldOutlined /> : <MenuFoldOutlined />}
              onClick={() => (compact ? setDrawerOpen(true) : setCollapsed(!collapsed))}
            />
          </Flex>
          <div className="app-topbar-center">
            <Button type="text" className="global-search-trigger" onClick={() => setSearchOpen(true)}>
              <span className="global-search-trigger-label">
                <SearchOutlined aria-hidden="true" />
                <span>{t("nav.search")}</span>
              </span>
              <kbd aria-hidden="true">⌘K</kbd>
            </Button>
          </div>
          <Flex align="center" gap={8}>
            <span className="topbar-status-pill">
              <span className="topbar-status-dot" aria-hidden="true" />
              <span>{t("auth.verified")}</span>
            </span>
          </Flex>
        </header>
        <Content id="main-content" tabIndex={-1} className="app-content">
          <Suspense fallback={<div className="route-pending" role="status"><Spin size="large" /></div>}>
            <Outlet />
          </Suspense>
        </Content>
      </Layout>

      <Modal
        open={searchOpen}
        footer={null}
        onCancel={() => { setSearchOpen(false); setSearch(""); }}
        title={t("nav.search")}
        width={580}
        className="spotlight-modal"
      >
        <Input
          autoFocus
          className="spotlight-input"
          prefix={<SearchOutlined />}
          value={search}
          onChange={(event) => setSearch(event.target.value)}
          onKeyDown={(event) => {
            if (event.key !== "Enter" || event.shiftKey || event.ctrlKey || event.metaKey || event.altKey) return;
            if (event.nativeEvent.isComposing || event.keyCode === 229) return;
            if (filtered.length === 1) {
              event.preventDefault();
              selectKnowledgeBase(filtered[0].id);
            }
          }}
          placeholder={t("nav.searchHint", { defaultValue: t("knowledgeBase.searchPlaceholder") })}
          aria-label={t("nav.search")}
        />
        {filtered.length === 0 ? (
          <Typography.Paragraph type="secondary" style={{ marginTop: 14, marginBottom: 4 }}>
            {search ? t("knowledgeBase.noMatch") : t("knowledgeBase.empty")}
          </Typography.Paragraph>
        ) : (
          <ul className="search-results">
            {filtered.map((kb) => (
              <li key={kb.id} className="search-result">
                <button
                  type="button"
                  className="search-result-btn"
                  onClick={() => selectKnowledgeBase(kb.id)}
                >
                  <span className="search-result-main">
                    <span className="search-result-title">{kb.name}</span>
                    <span className="search-result-desc">{kb.description || kb.id}</span>
                  </span>
                  <span className="search-result-enter" aria-hidden="true">↵</span>
                </button>
              </li>
            ))}
          </ul>
        )}
      </Modal>
    </Layout>
  );
}
