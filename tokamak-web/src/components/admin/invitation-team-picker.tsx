import type { OrgTeam } from "@/services/admin-service";

export function InvitationTeamPicker({ teams, selected, onChange, disabled = false, label = "Teams to join (optional)" }: {
  teams: OrgTeam[]; selected: number[]; onChange: (ids: number[]) => void; disabled?: boolean; label?: string;
}) {
  return <fieldset disabled={disabled} className="min-w-0 space-y-2 rounded-md border p-3">
    <legend className="px-1 text-sm font-medium">{label}</legend>
    <p className="text-xs text-muted-foreground">The person joins the organization first, then these teams as a member. Existing roles are preserved.</p>
    {teams.length === 0 ? <p className="text-sm text-muted-foreground">No teams yet. You can add this person to a team later.</p> :
      <div className="grid max-h-48 gap-2 overflow-y-auto sm:grid-cols-2">{teams.map((team) => <label key={team.id} className="flex min-w-0 items-start gap-2 text-sm">
        <input type="checkbox" className="mt-1" checked={selected.includes(team.internal_id)} onChange={(event) => onChange(event.target.checked ? [...selected, team.internal_id] : selected.filter((id) => id !== team.internal_id))} />
        <span className="break-words">{team.name}</span>
      </label>)}</div>}
  </fieldset>;
}
