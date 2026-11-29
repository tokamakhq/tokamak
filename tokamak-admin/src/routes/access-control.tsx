import { createFileRoute } from "@tanstack/react-router";
import { RBACManagement } from "@/components/admin/rbac-management";

export const Route = createFileRoute("/access-control")({ component: RBACManagement });
