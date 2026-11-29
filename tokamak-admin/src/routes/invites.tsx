import { createFileRoute } from "@tanstack/react-router";
import { InviteManagement } from "@/components/admin/invite-management";

export const Route = createFileRoute("/invites")({ component: InviteManagement });
