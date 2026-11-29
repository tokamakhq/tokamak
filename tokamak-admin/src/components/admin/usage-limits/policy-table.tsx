import { RefreshCw, Trash2 } from "lucide-react";
import {
  Button,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@tokamak/ui";
import {
  decisionProgress,
  filterLabel,
  formatWindow,
  formatReset,
  limitLabel,
  policyScope,
  type ScopeLabelMap,
} from "./shared";

type PolicyTableProps = {
  policies: UsageLimitPolicy[];
  statusByPolicyID: Map<number, UsageLimitDecision>;
  scopeLabels: ScopeLabelMap;
  isLoading: boolean;
  mutatingPolicyID: number | null;
  onUpdate: (id: number, payload: Partial<UsageLimitPolicyPayload>) => void;
  onDelete: (id: number) => void;
  onResetWindow: (windowID: number) => void;
};

export function PolicyTable({
  policies,
  statusByPolicyID,
  scopeLabels,
  isLoading,
  mutatingPolicyID,
  onUpdate,
  onDelete,
  onResetWindow,
}: PolicyTableProps) {
  return (
    <div
      className="rounded-lg border bg-card p-5"
      data-testid="usage-limit-policies-panel"
    >
      <div className="flex items-center justify-between gap-3 mb-4">
        <div>
          <h2 className="text-sm font-semibold">Policies</h2>
          <p className="text-xs text-muted-foreground">
            {policies.length} configured
          </p>
        </div>
      </div>

      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Scope</TableHead>
            <TableHead>Limit</TableHead>
            <TableHead>Traffic</TableHead>
            <TableHead>Window</TableHead>
            <TableHead>Status</TableHead>
            <TableHead className="w-[150px] text-right">Actions</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {policies.map((policy) => {
            const decision = statusByPolicyID.get(policy.id);
            const progress = decisionProgress(decision);
            const isMutating = mutatingPolicyID === policy.id;
            return (
              <TableRow
                key={policy.id}
                data-testid={`usage-limit-policy-${policy.id}`}
              >
                <TableCell>
                  <div className="font-medium">
                    {policyScope(policy, scopeLabels)}
                  </div>
                  <div className="text-xs text-muted-foreground">
                    {policy.allocation}
                  </div>
                </TableCell>
                <TableCell>
                  <div className="font-medium">{limitLabel(policy)}</div>
                  <div className="text-xs text-muted-foreground">
                    {progress.used} / {progress.limit}
                  </div>
                </TableCell>
                <TableCell>
                  <div>{filterLabel(policy)}</div>
                  {policy.description && (
                    <div className="text-xs text-muted-foreground max-w-[240px] truncate">
                      {policy.description}
                    </div>
                  )}
                </TableCell>
                <TableCell>
                  <div>
                    {formatWindow(policy.window_seconds, policy.window_kind)}
                  </div>
                  <div className="text-xs text-muted-foreground">
                    {formatReset(decision?.window.window_end)}
                  </div>
                </TableCell>
                <TableCell>
                  <div className="flex items-center gap-2">
                    <Switch
                      checked={policy.enabled}
                      disabled={isMutating}
                      data-testid={`usage-limit-policy-enabled-${policy.id}`}
                      onCheckedChange={(checked: boolean) =>
                        onUpdate(policy.id, { enabled: checked })
                      }
                    />
                    <Select
                      value={policy.enforcement_mode}
                      disabled={isMutating}
                      onValueChange={(value: string) =>
                        onUpdate(policy.id, {
                          enforcement_mode: value as UsageLimitEnforcementMode,
                        })
                      }
                    >
                      <SelectTrigger
                        className="h-8 w-[116px]"
                        data-testid={`usage-limit-policy-mode-${policy.id}`}
                      >
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="observe">Observe</SelectItem>
                        <SelectItem value="block">Block</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                </TableCell>
                <TableCell>
                  <div className="flex items-center justify-end gap-1">
                    <Tooltip>
                      <TooltipTrigger asChild>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="h-8 w-8 p-0"
                          disabled={!decision || isMutating}
                          data-testid={`usage-limit-policy-reset-${policy.id}`}
                          onClick={() =>
                            decision && onResetWindow(decision.window.id)
                          }
                        >
                          <RefreshCw className="h-4 w-4" />
                        </Button>
                      </TooltipTrigger>
                      <TooltipContent>Reset window</TooltipContent>
                    </Tooltip>
                    <Tooltip>
                      <TooltipTrigger asChild>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="h-8 w-8 p-0 text-destructive hover:text-destructive"
                          disabled={isMutating}
                          data-testid={`usage-limit-policy-delete-${policy.id}`}
                          onClick={() => onDelete(policy.id)}
                        >
                          <Trash2 className="h-4 w-4" />
                        </Button>
                      </TooltipTrigger>
                      <TooltipContent>Delete policy</TooltipContent>
                    </Tooltip>
                  </div>
                </TableCell>
              </TableRow>
            );
          })}
          {!policies.length && !isLoading && (
            <TableRow>
              <TableCell
                colSpan={6}
                className="py-10 text-center text-muted-foreground"
              >
                No usage-limit policies
              </TableCell>
            </TableRow>
          )}
        </TableBody>
      </Table>
    </div>
  );
}
