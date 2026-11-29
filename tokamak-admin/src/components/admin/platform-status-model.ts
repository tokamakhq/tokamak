import type { StatusFeature } from "@/services/platform-status-service";

export type StatusFilter = "attention" | "enabled" | "all" | "disabled";

export function needsAttention(feature: StatusFeature): boolean {
  return ["degraded", "misconfigured", "failing"].includes(feature.status) ||
    (feature.status === "unknown" && feature.enabled === "yes");
}

export function filterFeatures(features: StatusFeature[], filter: StatusFilter, search: string): StatusFeature[] {
  const query = search.trim().toLowerCase();
  return features.filter((feature) => {
    if (filter === "attention" && !needsAttention(feature)) return false;
    if (filter === "enabled" && feature.enabled !== "yes") return false;
    if (filter === "disabled" && feature.enabled !== "no") return false;
    if (!query) return true;
    return [feature.name, feature.id, feature.group, feature.summary, ...feature.services, ...feature.settings]
      .some((text) => text.toLowerCase().includes(query));
  });
}

// groupFeatures keeps the server's order: groups by first appearance.
export function groupFeatures(features: StatusFeature[]): [string, StatusFeature[]][] {
  const groups = new Map<string, StatusFeature[]>();
  for (const feature of features) groups.set(feature.group, [...(groups.get(feature.group) ?? []), feature]);
  return [...groups.entries()];
}
