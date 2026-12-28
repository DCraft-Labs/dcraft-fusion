import { CheckCircle2, CircleAlert, Info, TriangleAlert, type LucideIcon } from "lucide-react";
import {
  Toast,
  ToastClose,
  ToastDescription,
  ToastProvider,
  ToastTitle,
  ToastViewport,
} from "@/components/ui/toast";
import { useToast, type ToastVariant } from "@/hooks/use-toast";

const ICON: Partial<Record<ToastVariant, { icon: LucideIcon; color: string }>> = {
  success: { icon: CheckCircle2, color: "var(--status-healthy)" },
  info: { icon: Info, color: "var(--status-initial)" },
  warning: { icon: TriangleAlert, color: "var(--status-lagging)" },
  destructive: { icon: CircleAlert, color: "var(--status-failed)" },
  error: { icon: CircleAlert, color: "var(--status-failed)" },
};

export function Toaster() {
  const { toasts } = useToast();

  return (
    <ToastProvider swipeDirection="right">
      {toasts.map(({ id, title, description, variant, open }) => {
        const cfg = variant ? ICON[variant] : undefined;
        const Icon = cfg?.icon;
        return (
          <Toast
            key={id}
            open={open}
            variant={variant}
            type={variant === "destructive" || variant === "error" ? "foreground" : "background"}
          >
            {Icon && <Icon className="mt-0.5 size-4 shrink-0" style={{ color: cfg.color }} aria-hidden="true" />}
            <div className="grid min-w-0 gap-0.5">
              {title && <ToastTitle>{title}</ToastTitle>}
              {description && <ToastDescription>{description}</ToastDescription>}
            </div>
            <ToastClose />
          </Toast>
        );
      })}
      <ToastViewport />
    </ToastProvider>
  );
}
