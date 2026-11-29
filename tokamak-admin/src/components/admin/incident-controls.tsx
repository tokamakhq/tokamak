import { Link } from '@tanstack/react-router';

const controls = [
  ['INFERENCE_TRAFFIC_POLICY', 'Traffic enforcement'],
  ['INFERENCE_COOLDOWN_MAX', 'Upstream cooldown ceiling'],
  ['STREAM_TIMEOUT', 'Whole-exchange ceiling'],
  ['STREAM_IDLE_TIMEOUT', 'Upstream idle ceiling'],
  ['STREAM_KEEPALIVE_INTERVAL', 'Stream keep-alives'],
  ['STREAM_EARLY_COMMIT_AFTER', 'Stream early response'],
] as const;

export function IncidentControls({ entries }: { entries: AdminConfigEntry[] }) {
  return (
    <section aria-labelledby="incident-controls-heading" className="space-y-3 rounded-lg border p-4">
      <h2 id="incident-controls-heading" className="font-semibold">Incident controls</h2>
      <p className="text-sm text-muted-foreground">
        This core replica's applied settings, not proof of convergence across replicas.
        Edit traffic enforcement in <Link className="underline" to="/traffic-limits">Traffic limits</Link>;
        use the typed settings below for stream controls.
      </p>
      <div className="overflow-x-auto">
        <table className="w-full text-left text-sm">
          <thead><tr><th className="p-2">Control</th><th className="p-2">Applied value</th><th className="p-2">Last stored change</th></tr></thead>
          <tbody>{controls.map(([key, label]) => {
            const entry = entries.find(candidate => candidate.service === 'core' && candidate.config_key === key);
            const appliedValue = key === 'INFERENCE_TRAFFIC_POLICY' && entry?.applied_value === ''
              ? 'Default policy (all enforcement on)'
              : entry?.applied_value || 'Unavailable';
            return <tr key={key} className="border-t align-top">
              <th scope="row" className="p-2 font-medium">{label}<code className="block text-xs text-muted-foreground">{key}</code></th>
              <td className="max-w-lg break-all p-2"><code>{appliedValue}</code>{entry?.pending_restart && <p>Stored change awaits restart</p>}</td>
              <td className="p-2">{!entry ? 'Unavailable' : entry.source === 'admin' ? <>{entry.updated_by || 'Actor unavailable'}<br />{entry.updated_at || 'Time unavailable'}</> : 'Deployment baseline'}</td>
            </tr>;
          })}</tbody>
        </table>
      </div>
      <p className="text-sm text-muted-foreground">
        AZ-29 billing-breaker reset and active-cooldown release are not available here.
        Disabling cooldown enforcement does not delete active cooldowns. Money admission,
        usage budgets and traffic limits are separate controls; never bypass billing to clear a traffic incident.
      </p>
    </section>
  );
}
