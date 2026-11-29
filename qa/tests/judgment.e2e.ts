import { test } from '@e2e-dev/web';

// A judgment needs a live model every run and cannot replay. Tagged so the
// deterministic replay excludes it (--exclude-tag judgment); a trusted
// repository's nightly judgment run picks it up with a model key.
test('the Home page reads as a signed-in workspace', { session: 'owner', tags: ['judgment'] }, async ({ app, agent }) => {
  await app.open('/');
  await agent.assert('the page greets a signed-in user and offers a navigation rail with Home, Analytics, People and Agents');
});
