import type { Page, TestInfo } from '@playwright/test';
import { test, expect } from '../lib/guard';
import { pages, longProjectName as longName } from '../lib/pages';
import { openPage, scanPage } from '../lib/design';

const players = '/v1/control-panel/tenants/1/projects/1/players';
// With fleet on, every project page shows the Fleets, Allocations and Matchmaker links: the longest project nav.
const fleets = '/v1/control-panel/tenants/1/projects/1/fleets';

const isPhone = (info: TestInfo) => info.project.name.endsWith('phone');

// Returns the copy of the nav that the viewport shows, opening the drawer on phone.
async function visibleNav(page: Page, phone: boolean) {
  if (!phone) return page.locator('.sidebar');
  await page.locator('.nav-drawer > summary').click();
  return page.locator('.nav-drawer');
}

const rgb = (hex: string) => {
  const n = parseInt(hex.replace('#', ''), 16);
  return `rgb(${(n >> 16) & 255}, ${(n >> 8) & 255}, ${n & 255})`;
};

// The computed form of an rgba() token: "rgba(0,0,0,0.55)" -> "rgba(0, 0, 0, 0.55)".
const rgbaOf = (value: string) => value.replace(/\s*,\s*/g, ', ');

const token = (page: Page, name: string) =>
  page.evaluate((n) => getComputedStyle(document.documentElement).getPropertyValue(n).trim(), name);

test.describe('admin', () => {
  test.use({ storageState: '.auth/admin.json' });

  test('should list every sidebar link in the page list @nav', async ({ page }) => {
    await page.goto(players);

    const hrefs = await page.locator('.sidebar a').evaluateAll((as) => as.map((a) => a.getAttribute('href')));

    const known = new Set(pages.map((p) => p.path.replace(/\/$/, '')));
    const missing = hrefs.filter((h) => !known.has(h!.replace(/\/$/, '')));
    expect(hrefs.length).toBeGreaterThan(10);
    expect(missing).toEqual([]);
  });

  test('should mark the tenant list in the context box without a filled row @nav', async ({ page }, info) => {
    await openPage(page, '/v1/control-panel');

    const current = (await visibleNav(page, isPhone(info))).locator('a[aria-current="page"]');
    const got = await current.evaluate((el) => ({
      inContext: !!el.closest('.nav-context'),
      background: getComputedStyle(el).backgroundColor,
      caption: getComputedStyle(el.querySelector('.nav-caption')!).fontWeight,
      name: getComputedStyle(el.querySelector('.nav-name')!).fontWeight,
    }));

    expect(got).toEqual({ inContext: true, background: 'rgba(0, 0, 0, 0)', caption: '400', name: '600' });
  });
});

// The account block stays pinned at the bottom of the nav; the links above it scroll.
// Admin on a fleet page has the most links. Viewports: 1280x800 desktop, 390x844 phone.
const signOutCases = [
  { role: 'owner', path: players },
  { role: 'admin', path: fleets },
  { role: 'player', path: '/v1/players/account/' },
] as const;

for (const c of signOutCases) {
  test.describe(`${c.role} sign out`, () => {
    test.use({ storageState: `.auth/${c.role}.json` });

    test('should keep Sign out fully on screen @nav', async ({ page }, info) => {
      const phone = isPhone(info);
      const viewport = phone ? { width: 390, height: 844 } : { width: 1280, height: 800 };
      await page.setViewportSize(viewport);
      await openPage(page, c.path);

      const button = (await visibleNav(page, phone)).getByRole('button', { name: 'Sign out' });
      const box = (await button.boundingBox())!;

      expect({ top: box.y >= 0, bottom: box.y + box.height <= viewport.height }).toEqual({ top: true, bottom: true });
    });
  });
}

test.describe('owner compact sidebar', () => {
  test.use({ storageState: '.auth/owner.json' });

  test('should fit the whole sidebar on a 1280x800 laptop with fleet links @nav', async ({ page }, info) => {
    test.skip(isPhone(info), 'desktop only');
    await page.setViewportSize({ width: 1280, height: 800 });
    await openPage(page, fleets);

    const got = await page.locator('.sidebar').evaluate((nav) => {
      const scroll = nav.querySelector('.nav-scroll')!;
      const links = Array.from(nav.querySelectorAll('a'));
      const button = nav.querySelector('.nav-account button')!.getBoundingClientRect();
      return {
        fleetLinks: ['Fleets', 'Allocations', 'Matchmaker'].filter((t) => links.some((a) => a.textContent!.trim() === t)),
        scrolls: scroll.scrollHeight > scroll.clientHeight,
        cut: links.filter((a) => {
          const r = a.getBoundingClientRect();
          return r.top < 0 || r.bottom > innerHeight;
        }).map((a) => a.textContent!.trim()),
        signOut: button.top >= 0 && button.bottom <= innerHeight,
      };
    });

    expect(got).toEqual({ fleetLinks: ['Fleets', 'Allocations', 'Matchmaker'], scrolls: false, cut: [], signOut: true });
  });
});

test.describe('owner fleet links', () => {
  test.use({ storageState: '.auth/owner.json' });

  test('should show the fleet links on a project page that is not a fleet page @nav', async ({ page }, info) => {
    await openPage(page, players);

    const links = (await visibleNav(page, isPhone(info))).locator('a');
    const texts = await links.evaluateAll((as) => as.map((a) => a.textContent!.trim()));

    expect(['Fleets', 'Allocations', 'Matchmaker'].filter((t) => texts.includes(t))).toEqual(['Fleets', 'Allocations', 'Matchmaker']);
  });
});

// Both products share one sidebar and phone drawer shape.
const shells = [
  { role: 'owner', path: players, current: 'Players', drawerLink: 'Leaderboards' },
  { role: 'player', path: '/v1/players/account/', current: 'Account', drawerLink: 'Security' },
] as const;

for (const shell of shells) {
  test.describe(`${shell.role} shell`, () => {
    test.use({ storageState: `.auth/${shell.role}.json` });

    test('should show sidebar and hide Menu on desktop @nav', async ({ page }, info) => {
      test.skip(isPhone(info), 'desktop only');
      await openPage(page, shell.path);

      await expect(page.locator('.sidebar')).toBeVisible();
      await expect(page.locator('.nav-drawer > summary')).toBeHidden();
    });

    test('should hide sidebar and show Menu on phone @nav', async ({ page }, info) => {
      test.skip(!isPhone(info), 'phone only');
      await openPage(page, shell.path);

      await expect(page.locator('.sidebar')).toBeHidden();
      await expect(page.locator('.nav-drawer > summary')).toHaveText('Menu');
    });

    test('should not tab into hidden sidebar links on phone @nav', async ({ page }, info) => {
      test.skip(!isPhone(info), 'phone only');
      await openPage(page, shell.path);

      const focused: { tag: string; inSidebar: boolean }[] = [];
      for (let i = 0; i < 5; i++) {
        await page.keyboard.press('Tab');
        focused.push(await page.evaluate(() => ({
          tag: document.activeElement?.tagName ?? '',
          inSidebar: !!document.activeElement?.closest('.sidebar'),
        })));
      }

      expect(focused.map((f) => f.tag), 'focus reached the Menu button').toContain('SUMMARY');
      expect(focused.filter((f) => f.inSidebar)).toEqual([]);
    });

    test('should mark the current page in the sidebar @nav', async ({ page }, info) => {
      await openPage(page, shell.path);
      const raised = await page.evaluate(() => getComputedStyle(document.documentElement).getPropertyValue('--surface-raised').trim());

      const current = (await visibleNav(page, isPhone(info))).locator('a[aria-current="page"]');

      await expect(current).toHaveText(shell.current);
      await expect(current).toHaveCSS('background-color', rgb(raised));
      await expect(current).toHaveCSS('font-weight', '600');
    });

    test('should reach each sidebar link in order with a focus ring @nav', async ({ page }, info) => {
      test.skip(isPhone(info), 'desktop only');
      await openPage(page, shell.path);
      const expected = await page.locator('.sidebar').locator('a, button').evaluateAll((els) => els.map((e) => e.textContent!.trim()));

      const seen: { text: string; style: string; width: number }[] = [];
      for (let i = 0; i < expected.length + 5 && seen.length < expected.length; i++) {
        await page.keyboard.press('Tab');
        const f = await page.evaluate(() => {
          // Firefox also stops on the sidebar itself when it scrolls; count only its links and buttons.
          const el = document.activeElement;
          if (!el?.matches('.sidebar a, .sidebar button')) return null;
          const cs = getComputedStyle(el);
          return { text: el.textContent!.trim(), style: cs.outlineStyle, width: parseFloat(cs.outlineWidth) };
        });
        if (f) seen.push(f);
      }

      expect(seen.map((s) => s.text)).toEqual(expected);
      expect(seen.filter((s) => s.style === 'none' || s.width < 2)).toEqual([]);
    });
  });

  test.describe(`${shell.role} drawer`, () => {
    test.use({ storageState: `.auth/${shell.role}.json` });

    test('should dim the page behind the open drawer but not the top bar @nav', async ({ page }, info) => {
      test.skip(!isPhone(info), 'phone only');
      await openPage(page, shell.path);
      const overlay = await token(page, '--overlay');

      await page.locator('.nav-drawer > summary').click();

      const got = await page.evaluate(() => {
        const panel = document.querySelector('.nav-drawer .drawer-panel')!.getBoundingClientRect();
        const brand = document.querySelector('.topbar .brand')!.getBoundingClientRect();
        const summary = document.querySelector('.nav-drawer > summary')!;
        return {
          below: document.elementFromPoint(innerWidth / 2, (panel.bottom + innerHeight) / 2)?.tagName,
          brand: !!document.elementFromPoint(brand.left + brand.width / 2, brand.top + brand.height / 2)?.closest('.brand'),
          dim: getComputedStyle(summary, '::before').backgroundColor,
        };
      });
      expect(got).toEqual({ below: 'SUMMARY', brand: true, dim: rgbaOf(overlay) });
    });

    test('should close the drawer on Escape and focus Menu @nav', async ({ page }, info) => {
      test.skip(!isPhone(info), 'phone only');
      test.skip(!shell.path.startsWith('/v1/control-panel'), 'player pages run no script');
      await openPage(page, shell.path);
      const summary = page.locator('.nav-drawer > summary');
      await summary.click();

      await page.keyboard.press('Escape');

      await expect(page.locator('.nav-drawer')).not.toHaveAttribute('open');
      await expect(summary).toBeFocused();
    });
  });

  test.describe(`${shell.role} no script`, () => {
    test.use({ storageState: `.auth/${shell.role}.json`, javaScriptEnabled: false });

    test('should open the drawer with no script @nav', async ({ page }, info) => {
      test.skip(!isPhone(info), 'phone only');
      await page.goto(shell.path);
      const link = page.locator('.nav-drawer a', { hasText: shell.drawerLink });
      await expect(link).toBeHidden();

      await page.locator('.nav-drawer > summary').click();

      await expect(link).toBeVisible();
    });
  });
}

test.describe('owner', () => {
  test.use({ storageState: '.auth/owner.json' });

  test('should cut a long project name @nav', async ({ page }, info) => {
    const phone = isPhone(info);
    await openPage(page, '/v1/control-panel/tenants/1/projects');
    const href = await page.locator('main a', { hasText: longName }).first().getAttribute('href');
    await openPage(page, href!);
    // Open the drawer first: scanPage must leave an open drawer open.
    const nameBox = (await visibleNav(page, phone)).locator('.nav-context .nav-name', { hasText: longName });

    const problems = await scanPage(page, { phone });
    await expect(nameBox).toBeVisible();

    expect(problems.filter((p) => p.startsWith('sideways-scroll'))).toEqual([]);
    expect(await nameBox.evaluate((el) => el.scrollWidth > el.clientWidth)).toBe(true);
  });

  test('should show the context block as a box, not as nav rows @nav', async ({ page }, info) => {
    await openPage(page, players);
    const want = { surface: rgb(await token(page, '--surface')), hairline: rgb(await token(page, '--hairline')), muted: rgb(await token(page, '--text-muted')) };

    const box = (await visibleNav(page, isPhone(info))).locator('.nav-context');
    const got = await box.evaluate((el) => {
      const cs = getComputedStyle(el);
      return {
        background: cs.backgroundColor,
        border: `${cs.borderTopWidth} ${cs.borderTopStyle} ${cs.borderTopColor}`,
        radius: cs.borderTopLeftRadius,
        current: el.querySelectorAll('[aria-current]').length,
        captions: Array.from(el.querySelectorAll('.nav-caption'), (c) => `${c.textContent} ${getComputedStyle(c).color}`),
        nameWeights: Array.from(el.querySelectorAll('.nav-name'), (n) => getComputedStyle(n).fontWeight),
      };
    });

    expect(got).toEqual({
      background: want.surface,
      border: `1px solid ${want.hairline}`,
      radius: '8px',
      current: 0,
      captions: [`Account Tenant ${want.muted}`, `Game Project ${want.muted}`],
      nameWeights: ['400', '400'],
    });
  });

  test('should scroll a long drawer inside the viewport with an edge @nav', async ({ page }, info) => {
    test.skip(!isPhone(info), 'phone only');
    await page.setViewportSize({ width: 390, height: 500 });
    await openPage(page, players);
    const hairline = rgb(await token(page, '--hairline'));

    await page.locator('.nav-drawer > summary').click();

    const got = await page.locator('.nav-drawer .drawer-panel').evaluate((el) => {
      const cs = getComputedStyle(el);
      const links = el.querySelector('.nav-scroll')!;
      const signOut = el.querySelector('.nav-account button')!.getBoundingClientRect();
      return {
        fits: el.getBoundingClientRect().bottom <= innerHeight,
        linksScroll: links.scrollHeight > links.clientHeight,
        signOutShown: signOut.top >= 0 && signOut.bottom <= innerHeight,
        edge: `${cs.borderBottomWidth} ${cs.borderBottomStyle} ${cs.borderBottomColor}`,
      };
    });
    expect(got).toEqual({ fits: true, linksScroll: true, signOutShown: true, edge: `1px solid ${hairline}` });
  });

  test('should show tenant and project in the breadcrumb only on phone @nav', async ({ page }, info) => {
    await openPage(page, players);

    const scope = page.locator('.breadcrumb .breadcrumb-scope');

    if (isPhone(info)) await expect(scope).toBeVisible();
    else await expect(scope).toBeHidden();
  });
});
