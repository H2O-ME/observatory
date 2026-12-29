import type { ComponentType, ReactNode } from "react";
import { Link } from "react-router-dom";
import { ArrowLeft } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { buttonVariants } from "@/components/ui/button";
import { cn } from "@/lib/utils";

interface PageHeaderProps {
  title: ReactNode;
  eyebrow?: ReactNode;
  description?: ReactNode;
  subtitle?: ReactNode;
  actions?: ReactNode;
  toolbar?: ReactNode;
  inlineAction?: boolean;
  icon?: ComponentType<{ className?: string }>;
  backTo?: string;
  backLabel?: string;
  meta?: ReactNode;
  className?: string;
}

/** The title and view selector belong together; actions stay at the far edge. */
export function PageHeader({
  title, eyebrow, description, subtitle, actions, toolbar, inlineAction = false,
  backTo, backLabel = "返回", meta, className,
}: PageHeaderProps) {
  const detail = description ?? subtitle;
  return (
    <header className={cn("flex w-full min-w-0 flex-col gap-2", className)}>
      <div className="flex min-w-0 flex-wrap items-center gap-x-4 gap-y-2">
        <div className="flex min-w-0 items-center gap-2">
          {backTo ? (
            <Link to={backTo} aria-label={backLabel} className={buttonVariants({ variant: "outline", size: "icon-sm" })}>
              <ArrowLeft aria-hidden />
            </Link>
          ) : null}
          <div className="min-w-0">
            {eyebrow ? <p className="mb-1 text-xs text-muted-foreground">{eyebrow}</p> : null}
            <h1 className="break-words text-lg leading-7 font-semibold text-foreground">{title}</h1>
          </div>
        </div>
        {toolbar ? (
          <div className="order-last flex w-full min-w-0 items-center lg:order-none lg:w-auto">{toolbar}</div>
        ) : null}
        {actions ? (
          <div className={cn(
            "flex min-w-0 max-w-full flex-wrap items-center gap-2 sm:ml-auto sm:w-auto sm:justify-end",
            inlineAction ? "ml-auto justify-end" : "w-full",
          )}>{actions}</div>
        ) : null}
      </div>
      {detail || meta ? (
        <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-sm text-muted-foreground">
          {detail ? <div className="min-w-0 break-words">{detail}</div> : null}
          {meta}
        </div>
      ) : null}
    </header>
  );
}

export function MetaChip({ children, tone = "default", className }: {
  children: ReactNode;
  tone?: "default" | "ok" | "warn" | "danger" | "brand";
  className?: string;
}) {
  const variant = { ok: "success", warn: "warning", danger: "destructive", brand: "outline", default: "neutral" } as const;
  return <Badge variant={variant[tone]} className={cn("gap-1.5", className)}>{children}</Badge>;
}
