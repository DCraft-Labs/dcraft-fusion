import { useMemo, useState, type ReactNode } from "react";
import { WrapText } from "lucide-react";
import { cn } from "@/lib/utils";
import { Button } from "./button";
import { CopyButton } from "./copy-button";

type Language = "json" | "sql" | "text" | "yaml" | "python" | "bash";

interface CodeBlockProps {
  /** String, or any value (objects are pretty-printed as JSON). */
  code: unknown;
  language?: Language;
  /** Header label (file name, "Payload", "Generated SQL"). Defaults to the language. */
  title?: ReactNode;
  /** Max height before scrolling (CSS length). Default 320px. Use "none" to grow. */
  maxHeight?: string;
  /** Start with soft wrap on (default false; long lines scroll horizontally). */
  defaultWrap?: boolean;
  lineNumbers?: boolean;
  /** Extra header controls. */
  actions?: ReactNode;
  className?: string;
}

const LANG_LABEL: Record<Language, string> = {
  json: "JSON",
  sql: "SQL",
  text: "Text",
  yaml: "YAML",
  python: "Python",
  bash: "Shell",
};

const SQL_KEYWORDS =
  /\b(select|from|where|and|or|not|insert|into|values|update|set|delete|create|table|alter|drop|join|left|right|inner|outer|on|as|group|by|order|having|limit|offset|union|all|distinct|case|when|then|else|end|null|is|in|like|between|exists|primary|key|references|default|with|returning|cast|true|false|asc|desc)\b/gi;

type Tok = { t: string; c?: string };

function tokenizeJson(src: string): Tok[] {
  const out: Tok[] = [];
  const re = /("(?:\\.|[^"\\])*")(\s*:)?|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)|\b(true|false|null)\b|([{}[\],])/g;
  let last = 0;
  let m: RegExpExecArray | null;
  while ((m = re.exec(src))) {
    if (m.index > last) out.push({ t: src.slice(last, m.index) });
    if (m[1]) {
      out.push({ t: m[1], c: m[2] ? "var(--syntax-key)" : "var(--syntax-string)" });
      if (m[2]) out.push({ t: m[2], c: "var(--syntax-punct)" });
    } else if (m[3]) out.push({ t: m[3], c: "var(--syntax-number)" });
    else if (m[4]) out.push({ t: m[4], c: "var(--syntax-literal)" });
    else if (m[5]) out.push({ t: m[5], c: "var(--syntax-punct)" });
    last = re.lastIndex;
  }
  if (last < src.length) out.push({ t: src.slice(last) });
  return out;
}

function tokenizeSql(src: string): Tok[] {
  const out: Tok[] = [];
  const re = /('(?:''|[^'])*')|(--[^\n]*)|(\b\d+(?:\.\d+)?\b)/g;
  let last = 0;
  let m: RegExpExecArray | null;
  const pushPlain = (s: string) => {
    let i = 0;
    for (const km of s.matchAll(SQL_KEYWORDS)) {
      const at = km.index ?? 0;
      if (at > i) out.push({ t: s.slice(i, at) });
      out.push({ t: km[0], c: "var(--syntax-keyword)" });
      i = at + km[0].length;
    }
    if (i < s.length) out.push({ t: s.slice(i) });
  };
  while ((m = re.exec(src))) {
    if (m.index > last) pushPlain(src.slice(last, m.index));
    if (m[1]) out.push({ t: m[1], c: "var(--syntax-string)" });
    else if (m[2]) out.push({ t: m[2], c: "var(--text-muted)" });
    else if (m[3]) out.push({ t: m[3], c: "var(--syntax-number)" });
    last = re.lastIndex;
  }
  if (last < src.length) pushPlain(src.slice(last));
  return out;
}

/** Monospace block for JSON / SQL / text with copy, wrap toggle and bounded height. */
export function CodeBlock({
  code,
  language,
  title,
  maxHeight = "320px",
  defaultWrap = false,
  lineNumbers = false,
  actions,
  className,
}: CodeBlockProps) {
  const [wrap, setWrap] = useState(defaultWrap);
  const lang: Language = language ?? (typeof code === "string" ? "text" : "json");
  const text = useMemo(() => {
    if (typeof code === "string") {
      if (lang === "json") {
        try {
          return JSON.stringify(JSON.parse(code), null, 2);
        } catch {
          return code;
        }
      }
      return code;
    }
    try {
      return JSON.stringify(code, null, 2) ?? String(code);
    } catch {
      return String(code);
    }
  }, [code, lang]);

  const tokens = useMemo<Tok[]>(() => {
    if (text.length > 200_000) return [{ t: text }];
    if (lang === "json") return tokenizeJson(text);
    if (lang === "sql") return tokenizeSql(text);
    return [{ t: text }];
  }, [text, lang]);

  const lines = lineNumbers ? text.split("\n").length : 0;

  return (
    <div className={cn("min-w-0 overflow-hidden rounded-lg border border-border bg-surface-1", className)}>
      <div className="flex h-9 items-center justify-between gap-2 border-b border-border-subtle pl-3 pr-1.5">
        <span className="truncate text-xs font-medium text-muted-foreground">{title ?? LANG_LABEL[lang]}</span>
        <div className="flex shrink-0 items-center gap-0.5">
          {actions}
          <Button
            variant="ghost"
            size="icon-xs"
            onClick={() => setWrap((w) => !w)}
            aria-pressed={wrap}
            aria-label={wrap ? "Disable line wrap" : "Enable line wrap"}
            title={wrap ? "Disable line wrap" : "Enable line wrap"}
            className={cn(wrap && "bg-surface-3 text-foreground")}
          >
            <WrapText />
          </Button>
          <CopyButton value={text} label={typeof title === "string" ? title : LANG_LABEL[lang]} />
        </div>
      </div>
      <div className="overflow-auto overscroll-contain" style={{ maxHeight: maxHeight === "none" ? undefined : maxHeight }}>
        <div className="flex min-w-0">
          {lineNumbers && (
            <div
              aria-hidden="true"
              className="sticky left-0 shrink-0 select-none border-r border-border-subtle bg-surface-1 py-3 pl-3 pr-2 text-right font-mono text-xs leading-5 text-faint"
            >
              {Array.from({ length: lines }, (_, i) => (
                <div key={i}>{i + 1}</div>
              ))}
            </div>
          )}
          <pre
            className={cn(
              "min-w-0 flex-1 px-3 py-3 font-mono text-xs leading-5 text-foreground",
              wrap ? "whitespace-pre-wrap [overflow-wrap:anywhere]" : "whitespace-pre",
            )}
          >
            <code>
              {tokens.map((tk, i) =>
                tk.c ? (
                  <span key={i} style={{ color: tk.c }}>
                    {tk.t}
                  </span>
                ) : (
                  tk.t
                ),
              )}
            </code>
          </pre>
        </div>
      </div>
    </div>
  );
}
