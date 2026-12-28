/**
 * Where to send someone after they sign in. Kept in sessionStorage as well as router
 * state because an expired session reloads the whole page on its way to /login.
 */
const KEY = "fusion-return-to";

const isAppPath = (path: unknown): path is string =>
  typeof path === "string" && path.startsWith("/") && !path.startsWith("//") && !path.startsWith("/login");

export function rememberReturnTo(path: string) {
  if (isAppPath(path)) sessionStorage.setItem(KEY, path);
}

export function forgetReturnTo() {
  sessionStorage.removeItem(KEY);
}

export function returnToAfterSignIn(fromRouter: unknown): string {
  if (isAppPath(fromRouter)) return fromRouter;
  const stored = sessionStorage.getItem(KEY);
  return isAppPath(stored) ? stored : "/connections";
}
