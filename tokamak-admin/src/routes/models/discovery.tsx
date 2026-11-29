import { createFileRoute } from "@tanstack/react-router";
import { DiscoveryInbox } from "@/components/admin/models/discovery-inbox";

export const Route = createFileRoute("/models/discovery")({ component: DiscoveryInbox });
