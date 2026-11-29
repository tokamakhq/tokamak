import { createFileRoute } from "@tanstack/react-router";
import { ProviderModelsManagement } from "@/components/admin/provider-models-management";

export const Route = createFileRoute("/models/provider-models")({ component: ProviderModelsManagement });
