import { createFileRoute } from "@tanstack/react-router";
import { ModelRouter } from "@/components/admin/model-router/model-router";

export const Route = createFileRoute("/models/router")({ component: ModelRouter });
