import { expect, test } from '@playwright/test';

for (const theme of ['light', 'dark'] as const) {
  test(`CLI payer selection remains readable in ${theme} theme`, async ({ page }) => {
    await page.emulateMedia({ colorScheme: theme });
    await page.addInitScript((theme) => {
      localStorage.setItem('auth-storage', JSON.stringify({ state: { user: { id: '7', name: 'Test', email: 'test@example.invalid', pro: false }, isAuthenticated: true, accessToken: 'synthetic-session', refreshToken: null }, version: 0 }));
      localStorage.setItem('theme', theme);
    }, theme);
    await page.route('**/*', async (route) => {
      const url = new URL(route.request().url());
      if (url.origin !== 'http://127.0.0.1:3127') return route.abort();
      if (!url.pathname.startsWith('/v1/') && !url.pathname.startsWith('/auth/')) return route.continue();
      const send = (data: unknown) => route.fulfill({ contentType: 'application/json', body: JSON.stringify(data) });
      if (url.pathname === '/auth/me') return send({ id: '7', name: 'Test', email: 'test@example.invalid', enabled: true, roles: [] });
      if (url.pathname === '/v1/auth-config') return send({ auth_mode: 'oauth' });
      if (url.pathname === '/v1/me/organizations') return send({ data: [{ id: 42, name: 'Example One', role: 'owner', active: true }, { id: 43, name: 'Example Two', role: 'member' }] });
      if (url.pathname === '/auth/cli/sessions/lookup') return send({ user_code: 'ABCD-2345', client_name: 'Test CLI', status: 'pending' });
      if (url.pathname.includes('api-keys')) return send({ items: [] });
      if (url.pathname === '/v1/me/permissions') return send({ data: { assignments: [], permissions: {} } });
      return route.fulfill({ status: 503, body: '{}' });
    });
    await page.goto('/cli/authorize?code=ABCD2345');
    const picker = page.getByRole('combobox', { name: 'Organization paying for requests' });
    await expect(picker).toBeVisible();
    // Force the inherited theme too, so the regression cannot pass just because
    // this browser's theme-storage preference differs from the application.
    await page.evaluate((theme) => { document.documentElement.classList.toggle('dark', theme === 'dark'); }, theme);
    await expect(picker).toHaveCSS('color', 'rgb(3, 3, 2)');
    await expect(picker).toHaveCSS('background-color', 'rgb(255, 255, 255)');
    await expect(picker).toHaveCSS('color-scheme', 'light');
    await expect(page.locator('label[for="cli-organization"]')).toHaveCSS('color', 'rgb(3, 3, 2)');
    await expect(page.getByText('All keys for this organization', { exact: false })).toHaveCSS('color', 'rgb(3, 3, 2)');
    await expect(page.getByRole('button', { name: 'Approve', exact: true })).toBeDisabled();
    await picker.selectOption('43');
    await expect(picker).toHaveValue('43');
    await expect(page.getByRole('button', { name: 'Approve', exact: true })).toBeEnabled();
  });
}
