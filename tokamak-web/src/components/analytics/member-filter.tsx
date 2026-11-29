import { useState } from "react";
import { Check, ChevronsUpDown, UsersRound } from "lucide-react";
import {
  Button, Command, CommandEmpty, CommandGroup, CommandInput, CommandItem,
  CommandList, Popover, PopoverContent, PopoverTrigger,
} from "@tokamak/ui";
import { AgentBadge } from "@tokamak/analytics";

interface MemberFilterProps {
  members: { id: number; name: string }[] | null;
  /** The organization's agents, by backing principal: filterable like a member, listed apart. */
  agents?: { id: number; name: string }[];
  selectedId?: string;
  failed: boolean;
  onRetry: () => void;
  onChange: (id?: string) => void;
}

export function MemberFilter({ members, agents = [], selectedId, failed, onRetry, onChange }: MemberFilterProps) {
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState("");
  const selected = members?.find((member) => String(member.id) === selectedId)
    ?? agents.find((agent) => String(agent.id) === selectedId);
  const label = selectedId
    ? selected?.name.trim() || `Name unavailable (#${selectedId})`
    : "All members";
  const choose = (id?: string) => {
    onChange(id);
    setOpen(false);
    setSearch("");
  };

  return (
    <Popover open={open} onOpenChange={(next) => { setOpen(next); setSearch(""); }}>
      <PopoverTrigger asChild>
        <Button variant="outline" size="sm" role="combobox" aria-expanded={open}
          aria-label={`Filter by member: ${label}`} className="max-w-full gap-2">
          <UsersRound className="size-4 shrink-0" aria-hidden />
          <span className="max-w-[240px] truncate" title={label}>{label}</span>
          <ChevronsUpDown className="size-4 shrink-0 text-muted-foreground" aria-hidden />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="w-80 max-w-[calc(100vw-2rem)] p-0">
        <Command>
          <CommandInput value={search} onValueChange={setSearch} placeholder="Search members…" aria-label="Search members" />
          <CommandList aria-label="Members">
            <CommandEmpty>{failed ? "Member names are unavailable." : members === null ? "Loading members…" : "No matching members."}</CommandEmpty>
            <CommandGroup>
              <CommandItem value="all-members" onSelect={() => choose()}>
                <span className="flex-1">All members</span>
                {!selectedId && <Check className="size-4" aria-hidden />}
              </CommandItem>
              {members?.map((member) => (
                <CommandItem key={member.id} value={String(member.id)} keywords={[member.name]}
                  onSelect={() => choose(String(member.id))}>
                  <span className="min-w-0 flex-1 break-words">{member.name.trim() || `Name unavailable (#${member.id})`}</span>
                  {selectedId === String(member.id) && <Check className="size-4" aria-hidden />}
                </CommandItem>
              ))}
            </CommandGroup>
            {agents.length > 0 && (
              <CommandGroup heading="Agents">
                {agents.map((agent) => (
                  <CommandItem key={agent.id} value={String(agent.id)} keywords={[agent.name, "agent"]}
                    onSelect={() => choose(String(agent.id))}>
                    <span className="min-w-0 flex-1 break-words">{agent.name}</span>
                    <AgentBadge />
                    {selectedId === String(agent.id) && <Check className="size-4" aria-hidden />}
                  </CommandItem>
                ))}
              </CommandGroup>
            )}
          </CommandList>
        </Command>
        {failed ? (
          <div className="border-t p-3 text-sm">
            <p>Member names could not be loaded.</p>
            <Button variant="link" size="sm" onClick={onRetry}>Retry member names</Button>
          </div>
        ) : members === null ? (
          <p role="status" className="border-t p-3 text-sm text-muted-foreground">Loading members…</p>
        ) : (
          <p className="border-t p-3 text-xs text-muted-foreground">Includes members with no usage in this period.</p>
        )}
      </PopoverContent>
    </Popover>
  );
}
