import { Link } from "react-router-dom";
import { ArrowGlyph, AuthHeading, AuthShell } from "@/components/auth/AuthShell";

/**
 * Public registration is disabled on the control plane, so this route explains
 * how access works instead of rendering a form that can only fail.
 */
export function RegisterPage() {
  return (
    <AuthShell>
      <AuthHeading title="Accounts are created by your administrator">
        Fusion CDC doesn't offer self sign-up. Ask an administrator in your organization to create your account,
        then sign in with the username and password they share with you.
      </AuthHeading>
      <Link to="/login" className="auth-button">
        Back to sign in
        <ArrowGlyph />
      </Link>
    </AuthShell>
  );
}
