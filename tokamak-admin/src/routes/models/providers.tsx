import { createFileRoute } from "@tanstack/react-router";
import { ProvidersManagement } from "@/components/admin/providers-management";

export const Route = createFileRoute("/models/providers")({ component: ProvidersManagement });
