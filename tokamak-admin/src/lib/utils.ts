import { clsx, type ClassValue } from "clsx";
import { twMerge } from "tailwind-merge";

// The customer app's utils module also carries chat helpers — conversation
// item flattening, tool-call parsing, streaming plumbing. None of it belongs
// in an administrative console, and pulling it in would drag the AI SDK into
// this bundle. `cn` is the only export the admin surfaces use.
export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs));
}

// Initials for an avatar fallback, used by the directory and usage tables.
export const getInitialsAvatar = (name: string | null | undefined) => {
  if (!name) return "?";
  // For email addresses, use the local part.
  const local = name.includes("@") ? name.split("@")[0] : name;
  const parts = local.split(/[\s._-]+/).filter(Boolean);
  if (parts.length >= 2) {
    return (parts[0][0] + parts[1][0]).toUpperCase();
  }
  return local.slice(0, 2).toUpperCase() || "?";
};
