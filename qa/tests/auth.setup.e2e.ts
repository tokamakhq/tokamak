import { test } from '@e2e-dev/web';
import { expect } from 'e2e';
import { ownerBearer, whoami } from './_api.js';

// Signs in the way seed.spec.ts does today: a bearer (API key on dev, the
// preview login on a local stack) is seeded as the SPA's own persisted
// session, so no password is typed and screenshots stay available to every
// flow that restores this session.
test.setup('owner session from a bearer', { sessions: ['owner'] }, async ({ app, browser, session }) => {
  const bearer = await ownerBearer();
  const me = await whoami(bearer); // refuse to run blind, as the DoD requires
  expect(me.email, 'the bearer identifies an owner').toBeTruthy();

  // The shape the SPA's zustand `persist` middleware writes under
  // `auth-storage`. A drift there shows up here as the app landing on /login.
  await browser.addInitScript(
    (s: { user: { id: string; name: string; email: string; pro: boolean }; accessToken: string }) => {
      window.localStorage.setItem(
        'auth-storage',
        JSON.stringify({
          state: { user: s.user, isAuthenticated: true, accessToken: s.accessToken, refreshToken: null, isImpersonating: false, originalAdmin: null },
          version: 0,
        }),
      );
    },
    { user: { id: me.id, name: me.name ?? me.email, email: me.email, pro: false }, accessToken: bearer },
  );
  await app.open('/account');
  await expect(browser).toHaveURL('/account');
  await expect(browser.locator('a[href="/people"]').first()).toBeVisible();
  await session.save('owner');
});
