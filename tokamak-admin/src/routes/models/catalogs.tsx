import { createFileRoute } from "@tanstack/react-router";
import { CatalogsManagement } from "@/components/admin/catalogs-management";

export const Route = createFileRoute("/models/catalogs")({ component: CatalogsManagement });
