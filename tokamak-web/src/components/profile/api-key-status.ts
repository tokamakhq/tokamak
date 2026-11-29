export function keyStatus(key: ApiKey): string {
  if (key.revoked_at || key.status === "revoked") return "revoked";
  if (key.disabled_at || key.status === "disabled") return "disabled";
  if (
    key.status === "expired" ||
    (key.expires_at && new Date(key.expires_at).getTime() <= Date.now())
  )
    return "expired";
  return key.status ?? "active";
}
