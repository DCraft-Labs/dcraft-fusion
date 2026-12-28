import { useRef, useState, type FormEvent, type KeyboardEvent } from "react";
import { useNavigate, useLocation, Link } from "react-router-dom";
import { useAuthStore } from "@/stores/auth-store";
import { Eye, EyeOff } from "lucide-react";
import {
  ArrowGlyph,
  AuthAlert,
  AuthHeading,
  AuthShell,
  AuthSpinner,
} from "@/components/auth/AuthShell";
import { forgetReturnTo, returnToAfterSignIn } from "./return-to";

function describeLoginError(err: unknown): string {
  const response = (err as { response?: { status?: number; data?: { detail?: unknown } } })?.response;
  if (!response) return "Can't reach the Fusion CDC server. Check your connection and try again.";
  const status = response.status ?? 0;
  const detail = typeof response.data?.detail === "string" ? response.data.detail : "";

  // The server gives the same answer for a locked account, so that nobody can find out which ones exist.
  if (status === 401)
    return "That username and password don't match. Check both and try again. After 5 wrong passwords an account is locked for 30 minutes.";
  if (status === 403 && /inactive/i.test(detail)) {
    return "This account has been deactivated. Ask an administrator to reactivate it.";
  }
  if (status === 429) return "Too many failed sign-ins from your network. Try again in 15 minutes.";
  if (status >= 500) return "The sign-in service isn't responding. Try again in a moment.";
  return detail || "Sign-in didn't go through. Check your details and try again.";
}

export function LoginPage() {
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [showPassword, setShowPassword] = useState(false);
  const [capsLock, setCapsLock] = useState(false);
  const [passwordFocused, setPasswordFocused] = useState(false);
  const [error, setError] = useState<{ message: string; key: number } | null>(null);
  const { login, isLoading } = useAuthStore();
  const navigate = useNavigate();
  const from = (useLocation().state as { from?: unknown } | null)?.from;
  const passwordRef = useRef<HTMLInputElement>(null);

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (isLoading || !email || !password) return;
    setError(null);
    try {
      await login(email, password);
      const to = returnToAfterSignIn(from);
      forgetReturnTo();
      navigate(to, { replace: true });
    } catch (err) {
      const message = describeLoginError(err);
      setError((prev) => ({ message, key: (prev?.key ?? 0) + 1 }));
      requestAnimationFrame(() => {
        passwordRef.current?.focus();
        passwordRef.current?.select();
      });
    }
  };

  const trackCapsLock = (e: KeyboardEvent<HTMLFormElement>) => {
    if (typeof e.getModifierState === "function") setCapsLock(e.getModifierState("CapsLock"));
  };

  const showCaps = capsLock && passwordFocused;
  const describedBy = [showCaps && "login-caps", error && "login-error"].filter(Boolean).join(" ") || undefined;

  return (
    <AuthShell>
      <AuthHeading title="Sign in">Use the account your administrator set up for you.</AuthHeading>

      <form className="auth-form" onSubmit={handleSubmit} onKeyDown={trackCapsLock} onKeyUp={trackCapsLock} noValidate>
        <div className="auth-field">
          <label htmlFor="login-username" className="auth-label">
            Username or email
          </label>
          <div className="auth-control">
            <input
              id="login-username"
              name="username"
              type="text"
              className="auth-input"
              autoComplete="username"
              autoCapitalize="none"
              autoCorrect="off"
              spellCheck={false}
              enterKeyHint="next"
              autoFocus
              required
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              aria-invalid={error ? true : undefined}
              aria-describedby={error ? "login-error" : undefined}
            />
          </div>
        </div>

        <div className="auth-field">
          <label htmlFor="login-password" className="auth-label">
            Password
          </label>
          <div className="auth-control">
            <input
              ref={passwordRef}
              id="login-password"
              name="password"
              type={showPassword ? "text" : "password"}
              className="auth-input auth-input-pw"
              autoComplete="current-password"
              autoCapitalize="none"
              autoCorrect="off"
              spellCheck={false}
              enterKeyHint="go"
              required
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              onFocus={() => setPasswordFocused(true)}
              onBlur={() => setPasswordFocused(false)}
              aria-invalid={error ? true : undefined}
              aria-describedby={describedBy}
            />
            <button
              type="button"
              className="auth-toggle"
              aria-label={showPassword ? "Hide password" : "Show password"}
              aria-pressed={showPassword}
              aria-controls="login-password"
              onClick={() => setShowPassword((v) => !v)}
            >
              {showPassword ? <EyeOff aria-hidden="true" /> : <Eye aria-hidden="true" />}
            </button>
          </div>
          <p id="login-caps" className="auth-hint" aria-live="polite">
            {showCaps && (
              <span className="auth-hint auth-hint-enter">
                <svg viewBox="0 0 16 16" aria-hidden="true">
                  <path
                    d="M8 2.5 2.75 8.25H5.5v3h5v-3h2.75L8 2.5Z M5.5 13.5h5"
                    fill="none"
                    stroke="currentColor"
                    strokeWidth="1.5"
                    strokeLinejoin="round"
                    strokeLinecap="round"
                  />
                </svg>
                Caps Lock is on
              </span>
            )}
          </p>
          <Link to="/forgot-password" className="auth-link auth-link-sm auth-aside">
            Forgot password?
          </Link>
        </div>

        {error && (
          <AuthAlert key={error.key} id="login-error">
            {error.message}
          </AuthAlert>
        )}

        <button
          type="submit"
          className="auth-button"
          disabled={isLoading || !email || !password}
          aria-busy={isLoading || undefined}
        >
          {isLoading ? (
            <>
              <AuthSpinner />
              Signing in…
            </>
          ) : (
            <>
              Sign in
              <ArrowGlyph />
            </>
          )}
        </button>
      </form>
    </AuthShell>
  );
}
