import { clsx, type ClassValue } from "clsx";
import { twMerge } from "tailwind-merge";

/**
 * cn() — class-name composition helper used by every @tokamak/ui component.
 *
 * Wraps clsx (conditional class joining) and tailwind-merge (conflict
 * resolution for Tailwind utilities — e.g. `cn("p-2", "p-4")` yields
 * `"p-4"`, not `"p-2 p-4"`). Standard shadcn-style helper.
 */
export function cn(...inputs: ClassValue[]): string {
  return twMerge(clsx(inputs));
}
