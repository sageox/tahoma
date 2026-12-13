export function handleStudioUnauthorized(res: Response, knownAuthMode?: string): boolean {
  if (
    res.status === 401 &&
    (knownAuthMode === "oidc" || res.headers.get("X-Tahoma-Auth") === "oidc")
  ) {
    window.location.assign(
      "/auth/login?next=" + encodeURIComponent(window.location.pathname + window.location.search)
    );
    return true;
  }
  return false;
}
