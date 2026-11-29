import { createFileRoute } from "@tanstack/react-router";
import { TrafficLimits } from "@/components/admin/traffic-limits";

export const Route = createFileRoute("/traffic-limits")({ component: TrafficLimits });
