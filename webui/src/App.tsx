import type { ReactNode } from "react";
import { useEffect } from "react";
import { Navigate, Route, Routes } from "react-router-dom";
import { RadioTower, RefreshCw } from "lucide-react";

import { AppShell } from "@/components/app-shell";
import { LiveBridge } from "@/components/live-bridge";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Spinner } from "@/components/ui/spinner";
import { AccountPage } from "@/pages/account";
import { AgentAccessPage } from "@/pages/agent-access";
import { AuditPage } from "@/pages/audit";
import { BackupPage } from "@/pages/backup";
import { DevicePage } from "@/pages/device";
import { DssPage } from "@/pages/dss";
import { RecordingsPage } from "@/pages/recordings";
import { LoginPage } from "@/pages/login";
import { SettingsPage } from "@/pages/settings";
import { SystemPage } from "@/pages/system";
import { TransfersPage } from "@/pages/transfers";
import { UpdatesPage } from "@/pages/updates";
import { UsersPage } from "@/pages/users";
import { WallPage } from "@/pages/wall";
import { useAuth } from "@/store/auth";
import { canAccessFeature, defaultRouteFor } from "@/store/auth";

function RequireFeature({ feature, children }: { feature: string; children: ReactNode }) {
  const role = useAuth((s) => s.role);
  const permissions = useAuth((s) => s.permissions);
  const state = { role, permissions };
  if (!canAccessFeature(state, feature)) {
    return <Navigate to={defaultRouteFor(state)} replace />;
  }
  return <>{children}</>;
}

/**
 * Route table. 0.2.x bookmarks (`/` and `/devices/:uid`) keep resolving to the
 * same element so nobody's saved link breaks.
 */
export function App() {
  const { status, error, version, bootstrap, refresh } = useAuth();

  useEffect(() => {
    void bootstrap();
  }, [bootstrap]);

  if (status === "boot") {
    return (
      <div className="flex app-vh flex-col items-center justify-center bg-background px-4">
        <Card className="w-full max-w-xs">
          <CardHeader className="items-center text-center">
            <span className="mx-auto flex size-10 items-center justify-center rounded-md border border-border bg-muted text-primary">
              <RadioTower className="size-5" />
            </span>
            <CardTitle className="mt-2 text-base">正在连接 Observatory</CardTitle>
            <CardDescription className="flex items-center justify-center gap-1.5">
              <Spinner className="size-3.5 text-primary" />
              读取服务端会话…
            </CardDescription>
          </CardHeader>
        </Card>
      </div>
    );
  }

  if (status === "error") {
    return (
      <div className="flex app-vh items-center justify-center bg-background px-4">
        <Card className="w-full max-w-sm">
          <CardHeader>
            <CardTitle className="text-base">{error}</CardTitle>
            <CardDescription>
              控制台无法读取服务端会话。网络恢复后可以继续使用，登录状态会保留。
            </CardDescription>
          </CardHeader>
          <CardContent>
            <Button className="w-full" onClick={() => void refresh()}>
              <RefreshCw className="size-4" />
              重试
            </Button>
          </CardContent>
        </Card>
      </div>
    );
  }

  if (status === "anonymous") {
    return <LoginPage version={version} />;
  }

  return (
    <>
      <LiveBridge />
      <Routes>
        <Route element={<AppShell />}>
          <Route index element={<IndexRedirect />} />
          <Route path="wall" element={<RequireFeature feature="wall"><WallPage /></RequireFeature>} />
          <Route path="dss" element={<RequireFeature feature="dss"><DssPage /></RequireFeature>} />
          <Route path="recordings" element={<RequireFeature feature="dss"><RecordingsPage /></RequireFeature>} />
          <Route path="device/:uid/*" element={<RequireFeature feature="wall"><DevicePage /></RequireFeature>} />
          {/* 0.2.x bookmark compatibility: same page, no redirect. */}
          <Route path="devices/:uid/*" element={<RequireFeature feature="wall"><DevicePage /></RequireFeature>} />
          <Route path="backup" element={<RequireFeature feature="backup"><BackupPage /></RequireFeature>} />
          <Route path="transfers" element={<RequireFeature feature="transfers"><TransfersPage /></RequireFeature>} />
          <Route path="updates" element={<RequireFeature feature="updates"><UpdatesPage /></RequireFeature>} />
          <Route path="audit" element={<RequireFeature feature="audit"><AuditPage /></RequireFeature>} />
          <Route path="users" element={<RequireFeature feature="__admin__"><UsersPage /></RequireFeature>} />
          <Route path="settings" element={<RequireFeature feature="__admin__"><SettingsPage /></RequireFeature>} />
          <Route path="agent-access" element={<RequireFeature feature="__admin__"><AgentAccessPage /></RequireFeature>} />
          <Route path="system" element={<RequireFeature feature="__admin__"><SystemPage /></RequireFeature>} />
          <Route path="account" element={<AccountPage />} />
          <Route path="login" element={<IndexRedirect />} />
          <Route path="*" element={<IndexRedirect />} />
        </Route>
      </Routes>
    </>
  );
}

function IndexRedirect() {
  const role = useAuth((s) => s.role);
  const permissions = useAuth((s) => s.permissions);
  return <Navigate to={defaultRouteFor({ role, permissions })} replace />;
}
