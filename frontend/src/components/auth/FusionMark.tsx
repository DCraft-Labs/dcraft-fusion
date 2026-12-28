interface FusionMarkProps {
  size?: number;
  className?: string;
}

/** Three source strands fuse into one ordered stream and land as a record. */
export function FusionMark({ size = 28, className }: FusionMarkProps) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 32 32"
      fill="none"
      className={className}
      aria-hidden="true"
      focusable="false"
    >
      <path d="M3.5 8.5c6 0 7.5 7.5 14 7.5" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" opacity="0.5" />
      <path d="M3.5 23.5c6 0 7.5-7.5 14-7.5" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" opacity="0.5" />
      <path d="M3.5 16h14" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" />
      <rect x="20" y="10.5" width="9.5" height="11" rx="2.25" fill="var(--auth-accent)" />
      <path d="M20 16h9.5" stroke="var(--auth-bg)" strokeWidth="1.4" opacity="0.55" />
    </svg>
  );
}

export function FusionWordmark() {
  return (
    <span className="auth-wordmark">
      <FusionMark className="auth-wordmark-mark" />
      <span className="auth-wordmark-text">
        Fusion <span className="auth-wordmark-cdc">CDC</span>
      </span>
    </span>
  );
}
