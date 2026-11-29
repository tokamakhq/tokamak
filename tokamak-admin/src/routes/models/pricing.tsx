import { createFileRoute } from "@tanstack/react-router";
import { ModelPricing } from "@/components/admin/model-pricing";

export const Route = createFileRoute("/models/pricing")({ component: ModelPricing });
