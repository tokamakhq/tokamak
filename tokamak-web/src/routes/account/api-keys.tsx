import { createFileRoute } from "@tanstack/react-router";
import { ApiKeysTab } from "@/components/profile/api-keys-tab";
export const Route = createFileRoute("/account/api-keys")({
  component: ApiKeysTab,
});
