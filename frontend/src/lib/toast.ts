import { toast as baseToast } from "@/hooks/use-toast";

/**
 * notify: small helper over the toast system (hooks/use-toast.ts) so pages can
 * write `notify.success("Saved")` / `notify.error("Failed", { description })`
 * instead of repeating the toast({ title, description, variant }) shape.
 */
type Opts = { description?: string };

export const notify = {
  success(title: string, opts: Opts = {}) {
    baseToast({ title, description: opts.description, variant: "success" });
  },
  info(title: string, opts: Opts = {}) {
    baseToast({ title, description: opts.description, variant: "info" });
  },
  warning(title: string, opts: Opts = {}) {
    baseToast({ title, description: opts.description, variant: "warning" });
  },
  error(title: string, opts: Opts = {}) {
    baseToast({ title, description: opts.description, variant: "destructive" });
  },
  /** Escape hatch for the raw toast shape. */
  show: baseToast,
};
