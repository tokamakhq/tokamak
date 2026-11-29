import { createFileRoute } from "@tanstack/react-router";
import { ModelsList } from "@/components/admin/models/models-list";

export const Route = createFileRoute("/models/")({ component: ModelsList });
