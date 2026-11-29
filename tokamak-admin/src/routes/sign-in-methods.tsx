import { createFileRoute } from "@tanstack/react-router";
import { SignInMethods } from "@/components/admin/sign-in-methods";

export const Route = createFileRoute("/sign-in-methods")({ component: SignInMethods });
