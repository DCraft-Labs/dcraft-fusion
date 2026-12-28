import { Link } from "react-router-dom";
import { ArrowGlyph, AuthHeading, AuthShell } from "@/components/auth/AuthShell";

/** The control plane has no password-reset API, so this explains what to do instead. */
export function ForgotPasswordPage() {
  return (
    <AuthShell>
      <AuthHeading title="Password reset isn't available in this version">
        Fusion CDC can't email you a reset link. Ask an administrator in your organization to reset your password.
      </AuthHeading>
      <Link to="/login" className="auth-button">
        Back to sign in
        <ArrowGlyph />
      </Link>
    </AuthShell>
  );
}
