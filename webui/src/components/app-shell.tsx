/**
 * Application shell.
 *
 * Three navigation variants over one router:
 *  - desktop: a quiet sidebar (brand, two labelled nav groups, status footer);
 *  - mobile: a compact top bar plus a bottom dock (four destinations + "more");
 *  - watch: the same dock, icon-only and tighter.
 *
 * The chrome is one hairline border and a value step; it never competes with the
 * page content. No decorative layers, no coloured active pill.
 */

import { useCallback, useEffect, useRef, useState } from "react";
import { NavLink, Outlet, useLocation, useNavigate } from "react-router-dom";
import {
  Archive,
  Bot,
  CalendarClock,
  Cctv,
  ChevronRight,
  Download,
  LogOut,
  MonitorSmartphone,
  Moon,
  MoreHorizontal,
  PackageCheck,
  ScrollText,
  ServerCog,
  Settings as SettingsIcon,
  Sun,
  SunMoon,
  UserRound,
  UsersRound,
} from "lucide-react";

import { Button, buttonVariants } from "@/components/ui/button";
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from "@/components/ui/sheet";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { useViewport } from "@/hooks/use-viewport";
import { THEME_LABEL, useTheme, type ThemeMode } from "@/lib/theme";
import { cn } from "@/lib/utils";
import { canAccessFeature, useAuth } from "@/store/auth";
import { useLive } from "@/store/live";

type Icon = typeof MonitorSmartphone;

interface NavEntry {
  to: string;
  label: string;
  hint: string;
  icon: Icon;
  feature?: string;
}

const NAV_GROUPS: Array<{ label: string; items: NavEntry[] }> = [
  {
    label: "监控",
    items: [
      { to: "/wall", label: "设备墙", hint: "全部受控端", icon: MonitorSmartphone, feature: "wall" },
      { to: "/dss", label: "视频监控", hint: "校园监控", icon: Cctv, feature: "dss" },
      { to: "/recordings", label: "录制中心", hint: "后台录制与回放", icon: CalendarClock, feature: "dss" },
      { to: "/transfers", label: "文件取回", hint: "服务器暂存", icon: Download, feature: "transfers" },
      { to: "/backup", label: "归档", hint: "远端备份", icon: Archive, feature: "backup" },
      { to: "/updates", label: "更新", hint: "受控端版本", icon: PackageCheck, feature: "updates" },
      { to: "/audit", label: "审计", hint: "操作留痕", icon: ScrollText, feature: "audit" },
    ],
  },
  {
    label: "管理",
    items: [
      { to: "/users", label: "用户管理", hint: "账号与功能授权", icon: UsersRound, feature: "__admin__" },
      { to: "/system", label: "系统", hint: "服务端状态", icon: ServerCog, feature: "__admin__" },
      { to: "/settings", label: "设置", hint: "全局配置", icon: SettingsIcon, feature: "__admin__" },
      { to: "/agent-access", label: "Agent 接入", hint: "本地自动化", icon: Bot, feature: "__admin__" },
    ],
  },
];

/** The first four granted destinations live in the dock; the rest behind "more". */
const DOCK_ROUTES = ["/dss", "/wall", "/transfers", "/backup", "/updates", "/audit"];

function useVisibleGroups() {
  const role = useAuth((s) => s.role);
  const permissions = useAuth((s) => s.permissions);
  return NAV_GROUPS.map((g) => ({
    ...g,
    items: g.items.filter((entry) => !entry.feature || canAccessFeature({ role, permissions }, entry.feature)),
  })).filter((g) => g.items.length > 0);
}

function useVisibleNav() {
  return useVisibleGroups().flatMap((g) => g.items);
}

const THEME_ICON: Record<ThemeMode, Icon> = {
  system: SunMoon,
  light: Sun,
  dark: Moon,
};

function useActivePath() {
  const { pathname } = useLocation();
  return useCallback(
    (to: string) =>
      pathname === to ||
      pathname.startsWith(`${to}/`) ||
      (to === "/wall" && pathname.startsWith("/device/")),
    [pathname],
  );
}

function LiveDot({ className }: { className?: string }) {
  const connected = useLive((state) => state.connected);
  const version = useLive((state) => state.version);
  const authVersion = useAuth((state) => state.version);
  return (
    <div className={cn("flex min-w-0 items-center gap-1.5 text-xs", className)}>
      <span
        className={cn("size-1 shrink-0 rounded-full", connected ? "bg-success" : "bg-warning")}
        aria-hidden
      />
      <span className={connected ? "text-muted-foreground" : "text-warning"}>
        {connected ? "实时" : "轮询"}
      </span>
      <span className="ml-auto tnum shrink-0 text-faint">v{version || authVersion || "—"}</span>
    </div>
  );
}

function BrandMark({ compact = false }: { compact?: boolean }) {
  return (
    <div className="flex min-w-0 items-center gap-3">
      <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-md border text-xs font-bold">
        Ob
      </div>
      {compact ? null : (
        <div className="flex min-w-0 flex-col">
          <span className="truncate text-sm leading-tight font-semibold">Observatory</span>
          <span className="mt-0.5 truncate text-[10px] tracking-widest text-muted-foreground uppercase">
            Mission Control
          </span>
        </div>
      )}
    </div>
  );
}

function IconAction({
  label,
  onClick,
  children,
  className,
}: {
  label: string;
  onClick?: () => void;
  children: React.ReactNode;
  className?: string;
}) {
  return (
    <Tooltip>
      <TooltipTrigger
        render={
          <Button
            type="button"
            variant="ghost"
            size="icon-sm"
            aria-label={label}
            onClick={onClick}
            className={className}
          />
        }
      >
        {children}
      </TooltipTrigger>
      <TooltipContent>{label}</TooltipContent>
    </Tooltip>
  );
}

function ThemeButton() {
  const { mode, cycle } = useTheme();
  const Icon = THEME_ICON[mode];
  return (
    <IconAction label={THEME_LABEL[mode]} onClick={cycle} className="size-8 rounded-md p-2">
      <Icon className="size-4 stroke-[1.5]" />
    </IconAction>
  );
}

function LogoutButton({ className }: { className?: string }) {
  const logout = useAuth((state) => state.logout);
  return (
    <IconAction
      label="退出登录"
      onClick={() => void logout()}
      className={cn("size-8 rounded-md p-2", className)}
    >
      <LogOut className="size-4 stroke-[1.5]" />
    </IconAction>
  );
}

function NavItem({
  entry,
  active,
}: {
  entry: NavEntry;
  active: (to: string) => boolean;
}) {
  const Icon = entry.icon;
  const isActive = active(entry.to);
  return (
    <li>
      <NavLink
        to={entry.to}
        aria-current={isActive ? "page" : undefined}
        className={cn(
          "relative flex h-9 items-center gap-2.5 rounded-md px-2.5 text-sm no-underline transition-colors",
          isActive
            ? "bg-secondary font-medium text-secondary-foreground before:absolute before:top-1/2 before:left-0 before:h-4 before:w-0.5 before:[transform:translateY(-50%)] before:rounded-full before:bg-foreground"
            : "text-muted-foreground hover:bg-muted hover:text-foreground",
        )}
      >
        <Icon
          className={cn(
            "h-4 w-4 shrink-0 stroke-[1.5]",
            isActive ? "text-foreground" : "text-muted-foreground",
          )}
          aria-hidden
        />
        <span className="truncate">{entry.label}</span>
      </NavLink>
    </li>
  );
}

function SidebarStatus() {
  const connected = useLive((state) => state.connected);
  const version = useLive((state) => state.version);
  const authVersion = useAuth((state) => state.version);
  return (
    <div className="flex items-center justify-between px-4 py-3 text-xs text-muted-foreground">
      <div className="flex items-center gap-1.5">
        <span
          className={cn("h-1.5 w-1.5 rounded-full", connected ? "bg-success" : "bg-warning")}
          aria-hidden
        />
        <span>{connected ? "实时" : "轮询"}</span>
      </div>
      <span className="font-mono text-[10px]">v{version || authVersion || "—"}</span>
    </div>
  );
}

function DesktopSidebar({ active }: { active: (to: string) => boolean }) {
  const groups = useVisibleGroups();
  return (
    <aside className="hidden w-[240px] shrink-0 flex-col border-r border-border bg-background lg:flex">
      <div className="flex items-center gap-3 px-4 py-5">
        <BrandMark />
      </div>

      <nav aria-label="主导航" className="min-h-0 flex-1 overflow-y-auto hide-scrollbar px-3 pb-4">
        {groups.map((group, index) => (
          <div key={group.label} className={index > 0 ? "mt-6" : undefined}>
            <div className="px-2 py-2 text-xs font-semibold text-muted-foreground">{group.label}</div>
            <ul className="flex flex-col gap-0.5">
              {group.items.map((entry) => (
                <NavItem key={entry.to} entry={entry} active={active} />
              ))}
            </ul>
          </div>
        ))}
      </nav>

      <div className="mt-auto flex flex-col border-t">
        <SidebarStatus />

        <div className="flex items-center justify-between px-4 pb-4">
          <Tooltip>
            <TooltipTrigger
              render={
                <NavLink
                  to="/account"
                  aria-label="账户与安全"
                  className={cn(
                    buttonVariants({ variant: "ghost", size: "icon-sm" }),
                    "size-8 rounded-md p-2 no-underline",
                  )}
                />
              }
            >
              <UserRound className="size-4 stroke-[1.5]" />
            </TooltipTrigger>
            <TooltipContent>账户与安全</TooltipContent>
          </Tooltip>
          <ThemeButton />
          <LogoutButton />
        </div>
      </div>
    </aside>
  );
}

function MobileTopBar({ watch }: { watch: boolean }) {
  return (
    <header
      className={cn(
        // Watch scrolls the document, so the bar must stick to stay visible.
        "z-20 flex shrink-0 items-center border-b border-border bg-background px-3 pt-safe",
        watch ? "sticky top-0 h-11" : "relative h-12",
      )}
    >
      <BrandMark compact={watch} />
      <div className="min-w-0 flex-1" />
      <div className="flex shrink-0 items-center gap-1.5">
        <LiveDot className="mr-1" />
        {watch ? null : <ThemeButton />}
      </div>
    </header>
  );
}

function MoreSheet({
  open,
  onOpenChange,
  active,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  active: (to: string) => boolean;
}) {
  const navigate = useNavigate();
  const logout = useAuth((state) => state.logout);
  const version = useAuth((state) => state.version);
  const liveVersion = useLive((state) => state.version);
  const { mode, set } = useTheme();
  const navItems = useVisibleNav();
  const dockKeys = navItems.filter((entry) => DOCK_ROUTES.includes(entry.to)).slice(0, 4).map((e) => e.to);

  const go = (to: string) => {
    onOpenChange(false);
    navigate(to);
  };

  const modeOptions: ThemeMode[] = ["system", "light", "dark"];

  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent side="bottom" className="pb-[calc(1rem+env(safe-area-inset-bottom))]">
        <SheetHeader>
          <SheetTitle>更多</SheetTitle>
          <SheetDescription>系统状态、设置、账户与显示偏好</SheetDescription>
        </SheetHeader>

        <div className="flex flex-col gap-0.5 px-3">
          {navItems.filter((entry) => !dockKeys.includes(entry.to)).map((entry) => {
            const Icon = entry.icon;
            const isActive = active(entry.to);
            return (
              <button
                key={entry.to}
                type="button"
                onClick={() => go(entry.to)}
                className={cn(
                  "tap-row flex w-full items-center gap-3 rounded-md px-3 text-left transition-colors",
                  isActive ? "bg-accent text-foreground" : "text-foreground hover:bg-accent",
                )}
              >
                <Icon className="size-4 shrink-0 text-muted-foreground" />
                <span className="min-w-0 flex-1">
                  <span className="block text-sm font-medium">{entry.label}</span>
                  <span className="block text-xs text-muted-foreground">{entry.hint}</span>
                </span>
                <ChevronRight className="size-4 shrink-0 text-faint" />
              </button>
            );
          })}
          <button
            type="button"
            onClick={() => go("/account")}
            className="tap-row flex w-full items-center gap-3 rounded-md px-3 text-left text-foreground hover:bg-accent"
          >
            <UserRound className="size-4 shrink-0 text-muted-foreground" />
            <span className="min-w-0 flex-1">
              <span className="block text-sm font-medium">账户与安全</span>
              <span className="block text-xs text-muted-foreground">密码 · 二次验证</span>
            </span>
            <ChevronRight className="size-4 shrink-0 text-faint" />
          </button>
        </div>

        <div className="px-3">
          <p className="eyebrow mb-2">主题</p>
          <div className="grid grid-cols-3 gap-1.5">
            {modeOptions.map((option) => {
              const Icon = THEME_ICON[option];
              return (
                <button
                  key={option}
                  type="button"
                  onClick={() => set(option)}
                  className={cn(
                    "tap-row flex flex-col items-center justify-center gap-1 rounded-md border py-2 text-xs transition-colors",
                    mode === option
                      ? "border-foreground bg-foreground text-background"
                      : "border-border bg-card text-muted-foreground hover:bg-accent",
                  )}
                >
                  <Icon className="size-4" />
                  {THEME_LABEL[option].replace("主题：", "")}
                </button>
              );
            })}
          </div>
        </div>

        <div className="mx-3 flex items-center justify-between border-t border-border pt-3">
          <span className="tnum text-xs text-faint">
            v{liveVersion || version || "—"}
          </span>
          <Button
            variant="outline"
            size="sm"
            onClick={() => {
              onOpenChange(false);
              void logout();
            }}
          >
            <LogOut className="size-4" />
            退出登录
          </Button>
        </div>
      </SheetContent>
    </Sheet>
  );
}

function BottomDock({ active }: { active: (to: string) => boolean }) {
  const viewport = useViewport();
  const watch = viewport === "watch";
  const [moreOpen, setMoreOpen] = useState(false);
  const navItems = useVisibleNav();
  const dockItems = navItems.filter((entry) => DOCK_ROUTES.includes(entry.to)).slice(0, 4);
  const hasMore = navItems.length > dockItems.length;

  return (
    <>
      <nav
        aria-label="主导航"
        className="fixed right-0 bottom-0 left-0 z-20 flex items-stretch border-t border-border bg-background pb-safe"
      >
        {dockItems.map((entry) => {
          const Icon = entry.icon;
          const isActive = active(entry.to);
          return (
            <NavLink
              key={entry.to}
              to={entry.to}
              aria-current={isActive ? "page" : undefined}
              className={cn(
                "flex min-w-0 flex-1 flex-col items-center justify-center gap-0.5 no-underline transition-colors",
                watch ? "min-h-11 py-1" : "min-h-14 py-1.5",
                isActive
                  ? "font-medium text-foreground"
                  : "text-muted-foreground hover:text-foreground",
              )}
            >
              <Icon className={cn(watch ? "size-4" : "size-[1.15rem]")} aria-hidden />
              <span className={cn("truncate", watch ? "text-[0.58rem]" : "text-xs")}>
                {entry.label}
              </span>
            </NavLink>
          );
        })}
        {hasMore ? (
        <button
          type="button"
          onClick={() => setMoreOpen(true)}
          aria-label="更多"
          className={cn(
            "flex min-w-0 flex-1 flex-col items-center justify-center gap-0.5 text-muted-foreground transition-colors hover:text-foreground",
            watch ? "min-h-11 py-1" : "min-h-14 py-1.5",
          )}
        >
          <MoreHorizontal className={cn(watch ? "size-4" : "size-[1.15rem]")} aria-hidden />
          <span className={cn("truncate", watch ? "text-[0.58rem]" : "text-xs")}>更多</span>
        </button>
        ) : null}
      </nav>
      <MoreSheet open={moreOpen} onOpenChange={setMoreOpen} active={active} />
    </>
  );
}

export function AppShell() {
  const viewport = useViewport();
  const active = useActivePath();
  const watch = viewport === "watch";
  const desktop = viewport === "desktop";
  const { pathname } = useLocation();
  const mainRef = useRef<HTMLElement | null>(null);

  // The content area is the scroll container (desktop and mobile both), so a
  // client-side route change does not reset window scroll. Reset it explicitly
  // or a deep page leaves the next page half-scrolled.
  //
  // Watch is the exception: it scrolls the *document*. The Chromium 81 WebView
  // on the watch pans only the visual viewport during a pinch zoom and never
  // hands the gesture to an inner `overflow-y-auto` container — after zooming
  // in, the page could neither scroll nor be tapped reliably. With the root
  // scroller the zoom + pan chain is native browser behavior again.
  useEffect(() => {
    if (watch) window.scrollTo({ top: 0, behavior: "auto" });
    else mainRef.current?.scrollTo({ top: 0, behavior: "auto" });
  }, [pathname, watch]);

  return (
    <div
      className={cn(
        "relative flex w-full flex-col bg-background",
        // Only the watch drops the fixed-viewport shell; desktop/mobile keep
        // the inner scroll container (and with it the no-scroll-reset routes).
        watch ? null : "app-vh overflow-hidden",
      )}
    >
      <div className="relative z-10 flex min-h-0 w-full flex-1">
        {desktop ? <DesktopSidebar active={active} /> : null}

        <div className={cn("flex min-w-0 flex-1 flex-col", watch ? null : "min-h-0")}>
          {desktop ? null : <MobileTopBar watch={watch} />}

          <main
            ref={mainRef}
            className={cn(
              "min-w-0 flex-1",
              watch ? null : "min-h-0 overflow-y-auto overscroll-contain",
              desktop ? null : "pb-dock",
            )}
          >
            <div
              key={pathname}
              className={cn(
                "page-enter mx-auto w-full min-w-0",
                watch
                  ? "max-w-none px-2.5 pt-3 pb-4"
                  : desktop
                    ? pathname === "/dss" || pathname === "/dss/"
                      ? "h-full p-4"
                      : cn(
                          "max-w-[1440px] px-6 py-5 xl:px-8 xl:py-6",
                          /^\/devices?\/[^/]+\/files\/?$/.test(pathname) && "h-full",
                          (pathname === "/recordings" || pathname === "/recordings/") && "flex min-h-full flex-col",
                        )
                    : "max-w-3xl px-4 pt-4 pb-6",
              )}
            >
              <Outlet />
            </div>
          </main>
        </div>
      </div>

      {desktop ? null : <BottomDock active={active} />}
    </div>
  );
}
