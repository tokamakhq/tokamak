import { describe, expect, it, vi } from 'vitest';
import type { ReactNode } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { IncidentControls } from './incident-controls';

vi.mock('@tanstack/react-router', () => ({
  Link: ({ to, children, className }: { to: string; children: ReactNode; className?: string }) =>
    <a href={to} className={className}>{children}</a>,
}));

const entry: AdminConfigEntry = {
  id: 1, config_key: 'STREAM_TIMEOUT', config_value: '2h', env_value: '1h',
  source: 'admin', is_sensitive: false, category: 'Inference', description: '',
  updated_by: 'operator@example.invalid', created_at: '', updated_at: '2026-10-05T00:00:00Z',
  service: 'core', runtime_name: 'STREAM_TIMEOUT', value_type: 'duration', default_value: '1h',
  applied_value: '1h0m0s', reload_class: 'restart', editable: true, pending_restart: true,
};

describe('incident-control overview', () => {
  it('labels an explicitly empty traffic policy as enforced defaults, but not absent metadata', () => {
    const html = renderToStaticMarkup(<IncidentControls entries={[{ ...entry, config_key: 'INFERENCE_TRAFFIC_POLICY', applied_value: '' }]} />);
    expect(html).toContain('Default policy (all enforcement on)');
    expect(html).toContain('href="/traffic-limits"');
    expect(renderToStaticMarkup(<IncidentControls entries={[]} />)).not.toContain('Default policy');
  });
  it('shows applied state separately from stored pending changes and attribution', () => {
    const html = renderToStaticMarkup(<IncidentControls entries={[entry]} />);
    expect(html).toContain('1h0m0s');
    expect(html).not.toContain('>2h<');
    expect(html).toContain('Stored change awaits restart');
    expect(html).toContain('operator@example.invalid');
  });
  it('does not guess unavailable applied values from defaults', () => {
    const html = renderToStaticMarkup(<IncidentControls entries={[{ ...entry, applied_value: '' }]} />);
    const row = html.split('<tr').find(candidate => candidate.includes('STREAM_TIMEOUT'))?.split('</tr>')[0];
    expect(row).toContain('<code>Unavailable</code>');
    expect(row).not.toContain('>2h<');
    expect(row).not.toContain('>1h<');
  });
  it('does not treat peer metadata as core state or offer financial bypasses', () => {
    const html = renderToStaticMarkup(<IncidentControls entries={[{ ...entry, service: 'gateway', applied_value: 'foreign-value' }]} />);
    expect(html).not.toContain('foreign-value');
    expect(html).toContain('reset and active-cooldown release are not available');
    expect(html).not.toContain('<button');
  });
});
