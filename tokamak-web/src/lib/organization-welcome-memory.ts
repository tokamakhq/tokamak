// Remembers, per user on this device, that the post-login organization popup
// has been answered. The active organization itself is remembered by auth and
// restored by the login bootstrap, so a returning user lands in it directly
// and changes it from the organization switcher. Kept outside auth-storage so
// signing out does not forget it.
const STORAGE_KEY = "organization-welcome-seen";

function read(): string[] {
  try {
    const value: unknown = JSON.parse(localStorage.getItem(STORAGE_KEY) ?? "[]");
    return Array.isArray(value) ? value.filter((id): id is string => typeof id === "string") : [];
  } catch {
    return [];
  }
}

export function hasSeenOrganizationWelcome(userId: string | number | null | undefined): boolean {
  if (userId === null || userId === undefined || userId === "") return false;
  return read().includes(String(userId));
}

export function rememberOrganizationWelcome(userId: string | number | null | undefined): void {
  if (userId === null || userId === undefined || userId === "") return;
  const seen = read();
  const id = String(userId);
  if (seen.includes(id)) return;
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify([...seen, id]));
  } catch {
    // Storage unavailable (private mode, quota): the popup shows again next login.
  }
}
