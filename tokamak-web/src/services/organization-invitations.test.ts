import { beforeEach, expect, it, vi } from "vitest";
const request = vi.fn();
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: (...args: unknown[]) => request(...args) }));
import { organizationActiveService, type OrgInvite } from "./admin-service";
import { invitationDelivery, invitationStatus } from "@/components/admin/people-model";
declare const TOKAMAK_API_BASE_URL: string;
const base = `${TOKAMAK_API_BASE_URL}v1/admin/active-org/invites`;
beforeEach(() => { request.mockReset().mockResolvedValue({data: {id: "inv_1"}}); });
it("preserves selected teams when creating and permits clearing a pending selection", async () => {
 await organizationActiveService.createInvite("person@example.invalid", "member", [10, 11]);
 expect(request).toHaveBeenLastCalledWith(base, {method: "POST", body: JSON.stringify({email: "person@example.invalid", role: "member", team_ids: [10, 11]})});
 await organizationActiveService.updateInviteTeams("inv_1", []);
 expect(request).toHaveBeenLastCalledWith(`${base}/inv_1/teams`, {method: "PATCH", body: JSON.stringify({team_ids: []})});
});
it("delivery retry addresses the existing invitation without minting a new link", async () => {
 await organizationActiveService.deliverInvite("inv_1");
 expect(request).toHaveBeenCalledOnce();
 expect(request).toHaveBeenLastCalledWith(`${base}/inv_1/deliver`, {method: "POST"});
});
it("distinguishes invitation acceptance from SMTP delivery and interrupted grants", () => {
 const row: OrgInvite = {id: "1", email: "person@example.invalid", role: "member", status: "approved", created_at: "2026-09-05", delivery_status: "delivered"};
 expect(invitationDelivery(row)).toBe("Email sent");
 expect(invitationStatus(row)).toBe("Awaiting acceptance");
 expect(invitationStatus({...row, used_at: "2026-09-05"})).toBe("Joining in progress");
 expect(invitationStatus({...row, used_at: "2026-09-05", acceptance_completed_at: "2026-09-05"})).toBe("Accepted");
 expect(invitationDelivery({...row, delivery_status: "failed"})).toContain("retry");
 expect(invitationDelivery({...row, delivery_status: "not_configured"})).toContain("not configured");
});
