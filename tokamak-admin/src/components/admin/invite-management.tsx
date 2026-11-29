import { useEffect, useState } from "react";
import {
  ChevronLeft,
  ChevronRight,
  Check,
  X,
  Trash2,
  Loader2,
  Mail,
  MoreVertical,
  Search,
} from "lucide-react";
import { inviteManagementService } from "@/services/admin-service";
import type { InviteRequest } from "@/services/admin-service";
import { Badge, Button, Input, PageHeader } from "@tokamak/ui";
import { cn } from "@/lib/utils";

const statusStyles: Record<string, { bg: string; text: string; label: string }> = {
  pending: { bg: "bg-yellow-100 dark:bg-yellow-900/30", text: "text-yellow-700 dark:text-yellow-400", label: "Pending" },
  approved: { bg: "bg-green-100 dark:bg-green-900/30", text: "text-green-700 dark:text-green-400", label: "Approved" },
  rejected: { bg: "bg-red-100 dark:bg-red-900/30", text: "text-red-700 dark:text-red-400", label: "Rejected" },
  used: { bg: "bg-blue-100 dark:bg-blue-900/30", text: "text-blue-700 dark:text-blue-400", label: "Used" },
  expired: { bg: "bg-gray-100 dark:bg-gray-800", text: "text-gray-600 dark:text-gray-400", label: "Expired" },
};

export function InviteManagement() {
  const [invites, setInvites] = useState<InviteRequest[]>([]);
  const [isLoading, setIsLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [searchQuery, setSearchQuery] = useState("");
  const [statusFilter, setStatusFilter] = useState<string>("");
  const [page, setPage] = useState(0);
  const [totalInvites, setTotalInvites] = useState(0);
  const [pendingCount, setPendingCount] = useState(0);
  const [openMenuId, setOpenMenuId] = useState<string | null>(null);
  const [isSubmitting, setIsSubmitting] = useState(false);

  const limit = 20;

  useEffect(() => {
    loadInvites();
    loadPendingCount();
  }, [page, searchQuery, statusFilter]);

  async function loadInvites() {
    try {
      setIsLoading(true);
      setError(null);
      const response = await inviteManagementService.listInvites({
        limit,
        offset: page * limit,
        search: searchQuery || undefined,
        status: statusFilter || undefined,
      });
      setInvites(response.invites || []);
      setTotalInvites(response.total || 0);
    } catch (err) {
      console.error("Failed to load invites:", err);
      setError("Failed to load invites");
    } finally {
      setIsLoading(false);
    }
  }

  async function loadPendingCount() {
    try {
      const response = await inviteManagementService.countPending();
      setPendingCount(response.count);
    } catch (err) {
      console.error("Failed to load pending count:", err);
    }
  }

  async function handleApprove(id: string) {
    try {
      setIsSubmitting(true);
      await inviteManagementService.approveInvite(id);
      loadInvites();
      loadPendingCount();
    } catch (err) {
      console.error("Failed to approve invite:", err);
      setError("Failed to approve invite");
    } finally {
      setIsSubmitting(false);
      setOpenMenuId(null);
    }
  }

  async function handleReject(id: string) {
    try {
      setIsSubmitting(true);
      await inviteManagementService.rejectInvite(id);
      loadInvites();
      loadPendingCount();
    } catch (err) {
      console.error("Failed to reject invite:", err);
      setError("Failed to reject invite");
    } finally {
      setIsSubmitting(false);
      setOpenMenuId(null);
    }
  }

  async function handleDelete(id: string) {
    if (!confirm("Are you sure you want to delete this invite request?")) return;
    try {
      setIsSubmitting(true);
      await inviteManagementService.deleteInvite(id);
      loadInvites();
      loadPendingCount();
    } catch (err) {
      console.error("Failed to delete invite:", err);
      setError("Failed to delete invite");
    } finally {
      setIsSubmitting(false);
      setOpenMenuId(null);
    }
  }

  function formatDate(dateString?: string): string {
    if (!dateString) return "-";
    return new Date(dateString).toLocaleDateString(undefined, {
      year: "numeric",
      month: "short",
      day: "numeric",
      hour: "2-digit",
      minute: "2-digit",
    });
  }

  const totalPages = Math.ceil(totalInvites / limit);

  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Invites"
        description="Access requests waiting for a decision, and the ones already made."
        actions={pendingCount > 0 ? <Badge variant="secondary">{pendingCount} pending</Badge> : undefined}
      />

      {/* Filters */}
      <div className="flex flex-wrap gap-4 items-center">
        <div className="relative flex-1 min-w-[200px] max-w-md">
          <Search className="absolute left-3 top-1/2 -translate-y-1/2 w-4 h-4 text-muted-foreground" />
          <Input
            placeholder="Search by email..."
            value={searchQuery}
            onChange={(e) => {
              setSearchQuery(e.target.value);
              setPage(0);
            }}
            className="pl-9"
          />
        </div>
        <select
          value={statusFilter}
          onChange={(e) => {
            setStatusFilter(e.target.value);
            setPage(0);
          }}
          className="h-10 px-3 rounded-md border bg-background text-sm"
        >
          <option value="">All Statuses</option>
          <option value="pending">Pending</option>
          <option value="approved">Approved</option>
          <option value="rejected">Rejected</option>
          <option value="used">Used</option>
          <option value="expired">Expired</option>
        </select>
      </div>

      {/* Error */}
      {error && (
        <div className="rounded-md bg-destructive/10 p-4 text-sm text-destructive">
          {error}
        </div>
      )}

      {/* Table */}
      <div className="border rounded-lg overflow-hidden">
        <div className="overflow-x-auto">
          <table className="w-full text-sm">
            <thead className="bg-muted/50 border-b">
              <tr>
                <th className="px-4 py-3 text-left font-medium">Email</th>
                <th className="px-4 py-3 text-left font-medium">Status</th>
                <th className="px-4 py-3 text-left font-medium">Requested</th>
                <th className="px-4 py-3 text-left font-medium">Reviewed</th>
                <th className="px-4 py-3 text-right font-medium">Actions</th>
              </tr>
            </thead>
            <tbody className="divide-y">
              {isLoading ? (
                <tr>
                  <td colSpan={5} className="px-4 py-8 text-center">
                    <Loader2 className="w-6 h-6 animate-spin mx-auto text-muted-foreground" />
                  </td>
                </tr>
              ) : invites.length === 0 ? (
                <tr>
                  <td colSpan={5} className="px-4 py-8 text-center text-muted-foreground">
                    <Mail className="w-8 h-8 mx-auto mb-2 opacity-50" />
                    No invite requests found
                  </td>
                </tr>
              ) : (
                invites.map((invite) => {
                  const status = statusStyles[invite.status] || statusStyles.pending;
                  return (
                    <tr key={invite.id} className="hover:bg-muted/30">
                      <td className="px-4 py-3">
                        <div className="font-medium">{invite.email}</div>
                      </td>
                      <td className="px-4 py-3">
                        <span
                          className={cn(
                            "inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium",
                            status.bg,
                            status.text
                          )}
                        >
                          {status.label}
                        </span>
                      </td>
                      <td className="px-4 py-3 text-muted-foreground">
                        {formatDate(invite.requested_at)}
                      </td>
                      <td className="px-4 py-3 text-muted-foreground">
                        {formatDate(invite.reviewed_at)}
                      </td>
                      <td className="px-4 py-3">
                        <div className="flex items-center justify-end gap-2">
                          {invite.status === "pending" && (
                            <>
                              <Button
                                size="sm"
                                variant="outline"
                                onClick={() => handleApprove(invite.id)}
                                disabled={isSubmitting}
                                className="text-green-600 hover:text-green-700 hover:bg-green-50"
                              >
                                <Check className="w-4 h-4 mr-1" />
                                Approve
                              </Button>
                              <Button
                                size="sm"
                                variant="outline"
                                onClick={() => handleReject(invite.id)}
                                disabled={isSubmitting}
                                className="text-red-600 hover:text-red-700 hover:bg-red-50"
                              >
                                <X className="w-4 h-4 mr-1" />
                                Reject
                              </Button>
                            </>
                          )}
                          <div className="relative">
                            <Button
                              size="sm"
                              variant="ghost"
                              onClick={() =>
                                setOpenMenuId(openMenuId === invite.id ? null : invite.id)
                              }
                            >
                              <MoreVertical className="w-4 h-4" />
                            </Button>
                            {openMenuId === invite.id && (
                              <>
                                <div
                                  className="fixed inset-0 z-10"
                                  onClick={() => setOpenMenuId(null)}
                                />
                                <div className="absolute right-0 top-full mt-1 z-20 w-48 bg-popover border rounded-md shadow-lg">
                                  {invite.invite_url && (
                                    <button
                                      className="w-full px-4 py-2 text-left text-sm hover:bg-muted flex items-center gap-2"
                                      onClick={() => {
                                        navigator.clipboard.writeText(invite.invite_url!);
                                        setOpenMenuId(null);
                                      }}
                                    >
                                      <Mail className="w-4 h-4" />
                                      Copy Invite URL
                                    </button>
                                  )}
                                  <button
                                    className="w-full px-4 py-2 text-left text-sm hover:bg-muted flex items-center gap-2 text-destructive"
                                    onClick={() => handleDelete(invite.id)}
                                  >
                                    <Trash2 className="w-4 h-4" />
                                    Delete
                                  </button>
                                </div>
                              </>
                            )}
                          </div>
                        </div>
                      </td>
                    </tr>
                  );
                })
              )}
            </tbody>
          </table>
        </div>
      </div>

      {/* Pagination */}
      {totalPages > 1 && (
        <div className="flex items-center justify-between">
          <p className="text-sm text-muted-foreground">
            Showing {page * limit + 1} to {Math.min((page + 1) * limit, totalInvites)} of{" "}
            {totalInvites} invites
          </p>
          <div className="flex items-center gap-2">
            <Button
              variant="outline"
              size="sm"
              onClick={() => setPage(page - 1)}
              disabled={page === 0}
            >
              <ChevronLeft className="w-4 h-4 mr-1" />
              Previous
            </Button>
            <span className="text-sm">
              Page {page + 1} of {totalPages}
            </span>
            <Button
              variant="outline"
              size="sm"
              onClick={() => setPage(page + 1)}
              disabled={page >= totalPages - 1}
            >
              Next
              <ChevronRight className="w-4 h-4 ml-1" />
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}
