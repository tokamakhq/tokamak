/**
 * Loopback-redirect validation for CLI flows.
 *
 * Only plain-HTTP loopback origins with an explicit port qualify — the shape
 * a local CLI listener uses. Parsing with URL (instead of a regex) closes the
 * userinfo bypass where `http://localhost:1234@evil.com` reads as host
 * `evil.com` with userinfo `localhost:1234`.
 */
export function isAllowedExternalRedirect(value: string): boolean {
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    return false;
  }
  return (
    url.protocol === "http:" &&
    (url.hostname === "localhost" || url.hostname === "127.0.0.1") &&
    url.port !== "" &&
    url.username === "" &&
    url.password === ""
  );
}
