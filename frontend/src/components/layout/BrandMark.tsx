import { cn } from "@/lib/utils";

/** Fusion mark: three change streams merging into one. */
export function BrandMark({ size = 28, className }: { size?: number; className?: string }) {
  return (
    <span
      className={cn("inline-flex shrink-0 items-center justify-center bg-accent-solid text-white", className)}
      style={{ width: size, height: size, borderRadius: Math.round(size * 0.28) }}
      aria-hidden="true"
    >
      <svg
        viewBox="0 0 24 24"
        width={Math.round(size * 0.68)}
        height={Math.round(size * 0.68)}
        fill="none"
        stroke="currentColor"
        strokeWidth={2.1}
        strokeLinecap="round"
      >
        <path d="M4 6.5c5.5 0 7 5.5 11 5.5" opacity="0.7" />
        <path d="M4 17.5c5.5 0 7-5.5 11-5.5" opacity="0.7" />
        <path d="M4 12h16" />
        <path d="M17.5 9.5 20 12l-2.5 2.5" />
      </svg>
    </span>
  );
}
