import AxeBuilder from '@axe-core/playwright';
import { test, expect } from '../lib/guard';
import { pages } from '../lib/pages';
import { longNameProject, openPage, playerAccountDetail, playerGamePath, scanPage } from '../lib/design';

for (const role of ['anon', 'owner', 'admin', 'player'] as const) {
  test.describe(role, () => {
    if (role !== 'anon') test.use({ storageState: `.auth/${role}.json` });

    for (const p of pages.filter((p) => p.role === role)) {
      test(`should match design rules on ${p.name} @design`, async ({ page }, info) => {
        await openPage(page, p.path, p.status);

        const problems = await scanPage(page, { phone: info.project.name.endsWith('phone'), signedIn: role !== 'anon' });

        expect(problems).toEqual([]);
      });

      test(`should pass color contrast on ${p.name} @design`, async ({ page, browserName }) => {
        test.skip(browserName !== 'chromium', 'axe runs on Chromium only');
        await openPage(page, p.path, p.status);

        const results = await new AxeBuilder({ page }).withRules(['color-contrast']).analyze();

        expect(results.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).slice(0, 3).join(' | ')}`)).toEqual([]);
      });
    }
  });
}

// The long-name project's empty pages. Its ID is looked up by name, so these are not in pages.ts.
test.describe('long name project', () => {
  test.use({ storageState: '.auth/owner.json' });

  for (const sub of ['players', 'leaderboards']) {
    test(`should match design rules on long name ${sub} @design`, async ({ page }, info) => {
      await openPage(page, `${await longNameProject(page)}/${sub}`);

      expect(await scanPage(page, { phone: info.project.name.endsWith('phone'), signedIn: true })).toEqual([]);
    });

    test(`should pass color contrast on long name ${sub} @design`, async ({ page, browserName }) => {
      test.skip(browserName !== 'chromium', 'axe runs on Chromium only');
      await openPage(page, `${await longNameProject(page)}/${sub}`);

      const results = await new AxeBuilder({ page }).withRules(['color-contrast']).analyze();

      expect(results.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).slice(0, 3).join(' | ')}`)).toEqual([]);
    });
  }
});

// The demo player's account detail page (Linked games table). Its ID is looked up in the list.
test.describe('player account detail', () => {
  test.use({ storageState: '.auth/admin.json' });

  test('should match design rules on player account detail @design', async ({ page }, info) => {
    await openPage(page, await playerAccountDetail(page));

    expect(await scanPage(page, { phone: info.project.name.endsWith('phone'), signedIn: true })).toEqual([]);
  });

  test('should pass color contrast on player account detail @design', async ({ page, browserName }) => {
    test.skip(browserName !== 'chromium', 'axe runs on Chromium only');
    await openPage(page, await playerAccountDetail(page));

    const results = await new AxeBuilder({ page }).withRules(['color-contrast']).analyze();

    expect(results.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).slice(0, 3).join(' | ')}`)).toEqual([]);
  });
});

// The demo player's unlink and delete data pages. The player ID comes from the account home page.
test.describe('player game pages', () => {
  test.use({ storageState: '.auth/player.json' });

  for (const action of ['unlink', 'delete'] as const) {
    test(`should match design rules on player ${action} game page @design`, async ({ page }, info) => {
      await openPage(page, await playerGamePath(page, action));

      expect(await scanPage(page, { phone: info.project.name.endsWith('phone'), signedIn: true })).toEqual([]);
    });

    test(`should pass color contrast on player ${action} game page @design`, async ({ page, browserName }) => {
      test.skip(browserName !== 'chromium', 'axe runs on Chromium only');
      await openPage(page, await playerGamePath(page, action));

      const results = await new AxeBuilder({ page }).withRules(['color-contrast']).analyze();

      expect(results.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).slice(0, 3).join(' | ')}`)).toEqual([]);
    });
  }
});

test.describe('phone tables', () => {
  test.use({ storageState: '.auth/owner.json' });

  // Playwright reads roles from tags and ARIA attributes, not from the browser's accessibility
  // tree, so this cannot see a display change. The role attributes are checked in Go
  // (TestTenantTables_should_stack_on_phones). This guards the hidden header row: hidden
  // only visually, so screen readers still get the column names.
  test('should keep the column headers for screen readers on the api keys table @design', async ({ page }) => {
    await openPage(page, '/v1/control-panel/tenants/1/api-keys');
    const thead = page.locator('main table thead').first();

    const header = await thead.evaluate((el) => {
      const cs = getComputedStyle(el);
      return { display: cs.display, visibility: cs.visibility, headers: el.querySelectorAll('th').length };
    });

    expect(header.display !== 'none' && header.visibility !== 'hidden' && header.headers > 1, JSON.stringify(header)).toBe(true);
  });

  // A check of the check: text that cannot wrap runs out of its row card and scrolls the card.
  test('should flag a stacked cell whose text runs out of its card @design', async ({ page }, info) => {
    test.skip(!info.project.name.endsWith('phone'), 'phone only');
    await openPage(page, '/v1/control-panel/tenants/1/api-keys');
    await page.locator('main td[data-label="Type"]').first().evaluate((td) => {
      td.textContent = 'x'.repeat(120);
      (td as HTMLElement).style.whiteSpace = 'nowrap';
    });

    const problems = await scanPage(page, { phone: true, signedIn: true });

    expect(problems.filter((p) => p.startsWith('table-clipped'))).toHaveLength(1);
  });
});

// Each value of a label and value list must show. A long label once took all the width on phones.
test.describe('value lists', () => {
  test.use({ storageState: '.auth/admin.json' });

  test('should show every value on server settings @design', async ({ page }) => {
    await openPage(page, '/v1/control-panel/admin/settings');

    const cut = await page.locator('main dl.kv dd').evaluateAll((values) =>
      values.filter((dd) => {
        const card = dd.closest('section')!.getBoundingClientRect();
        const range = document.createRange();
        range.selectNodeContents(dd);
        const text = range.getBoundingClientRect();
        return text.width < 1 || text.right > card.right || dd.getBoundingClientRect().width < 40;
      }).map((dd) => `${dd.previousElementSibling?.textContent}: ${dd.textContent}`));

    expect(cut).toEqual([]);
  });
});

// The text of the chosen option must fit: a cut one hid what a key type means.
test.describe('select boxes', () => {
  test.use({ storageState: '.auth/owner.json' });

  for (const path of ['api-keys/new', 'team/invite', 'settings/plan', 'projects/1/leaderboards/new', 'projects/1/fleets/new']) {
    test(`should not cut the chosen option on ${path} @design`, async ({ page }, info) => {
      test.skip(info.project.name.endsWith('phone'), 'desktop only: phones cut long options');
      await openPage(page, `/v1/control-panel/tenants/1/${path}`);

      const cut = await page.locator('main select').evaluateAll((selects) =>
        (selects as HTMLSelectElement[]).filter((s) => {
          const cs = getComputedStyle(s);
          const ctx = document.createElement('canvas').getContext('2d')!;
          ctx.font = `${cs.fontWeight} ${cs.fontSize} ${cs.fontFamily}`;
          const room = s.clientWidth - parseFloat(cs.paddingLeft) - parseFloat(cs.paddingRight);
          return ctx.measureText(s.selectedOptions[0]?.text ?? '').width > room + 1;
        }).map((s) => s.name));

      expect(cut).toEqual([]);
    });
  }
});

test.describe('desktop tables', () => {
  test.use({ storageState: '.auth/owner.json' });

  // At 1280px the players table fits its card: no sideways scroll, the row buttons are fully
  // inside, and each External ID stays on one line (a long one is cut, with the full value in title).
  test('should fit the players table in its card at 1280px @design', async ({ page }, info) => {
    test.skip(info.project.name.endsWith('phone'), 'desktop only');
    await openPage(page, '/v1/control-panel/tenants/1/projects/1/players');

    const got = await page.locator('main table.players-table').evaluate((table) => {
      const card = table.closest('section.card')!;
      const right = card.getBoundingClientRect().right;
      const ids = Array.from(table.querySelectorAll<HTMLElement>('td[data-label="External ID"] code'));
      return {
        scrolls: card.scrollWidth > card.clientWidth + 1,
        cutButtons: Array.from(table.querySelectorAll('.actions-cell :is(a, button)')).filter((b) => b.getBoundingClientRect().right > right + 1).length,
        wrappedIds: ids.filter((c) => {
          const height = c.getBoundingClientRect().height;
          c.style.whiteSpace = 'nowrap';
          const oneLine = c.getBoundingClientRect().height;
          c.style.whiteSpace = '';
          return height > oneLine + 1;
        }).length,
        ids: ids.length,
      };
    });

    expect(got).toEqual({ scrolls: false, cutButtons: 0, wrappedIds: 0, ids: 25 });
  });
});

// Tenant 1 has no config revisions and no management tokens, so these tables are made on
// tenant 2 (tests that write data use tenant 2; tenant 1 data feeds the screenshots).
test.describe('tenant 2 project tables', () => {
  test.use({ storageState: '.auth/admin.json' });
  const project = '/v1/control-panel/tenants/2/projects/2';

  test('should match design rules on the revision history with a snapshot open @design', async ({ page }, info) => {
    for (const value of ['{"ui_test": 1}', '{"ui_test": 2}']) {
      await openPage(page, `${project}/settings/remote-config`);
      await page.locator('#remote-config').fill(value);
      await page.locator('form[action$="/config"] button[type=submit]').click();
      await page.locator('.flash-success').waitFor();
    }
    await openPage(page, `${project}/settings/remote-config`);

    await page.locator('main table summary').first().click();

    expect(await scanPage(page, { phone: info.project.name.endsWith('phone'), signedIn: true })).toEqual([]);
  });

  test('should match design rules on the management tokens table @design', async ({ page }, info) => {
    await openPage(page, `${project}/management-tokens`);
    await page.locator('input[name=label]').fill(`ui test ${info.project.name}`);
    await page.locator('form.token-form button[type=submit]').click();
    await page.locator('main .token-table').waitFor();

    expect(await scanPage(page, { phone: info.project.name.endsWith('phone'), signedIn: true })).toEqual([]);
  });
});

test.describe('focus ring', () => {
  test.use({ storageState: '.auth/owner.json' });

  test('should show a visible focus ring @design', async ({ page }) => {
    await openPage(page, '/v1/control-panel');
    for (let i = 0; i < 60; i++) {
      await page.keyboard.press('Tab');
      if (await page.evaluate(() => !!document.activeElement?.matches('main a'))) break;
    }

    const ring = await page.evaluate(() => {
      const el = document.activeElement!;
      const cs = getComputedStyle(el);
      const ctx = document.createElement('canvas').getContext('2d', { willReadFrequently: true })!;
      const rgba = (v: string) => {
        ctx.clearRect(0, 0, 1, 1);
        ctx.fillStyle = '#fe01fd';
        ctx.fillStyle = v;
        ctx.fillRect(0, 0, 1, 1);
        return Array.from(ctx.getImageData(0, 0, 1, 1).data).join(',');
      };
      return {
        inMain: el.matches('main a'),
        style: cs.outlineStyle,
        width: parseFloat(cs.outlineWidth),
        color: rgba(cs.outlineColor),
        linkValue: getComputedStyle(document.documentElement).getPropertyValue('--link').trim(),
        link: rgba(getComputedStyle(document.documentElement).getPropertyValue('--link').trim()),
      };
    });

    expect(ring.linkValue, '--link token').not.toBe('');
    expect(ring.inMain, 'a link in main took focus').toBe(true);
    expect(ring.style).not.toBe('none');
    expect(ring.width).toBeGreaterThanOrEqual(2);
    expect(ring.color).toBe(ring.link);
  });
});

test.describe('product accent', () => {
  const primary = (page: import('@playwright/test').Page) =>
    page.evaluate(() => getComputedStyle(document.documentElement).getPropertyValue('--pico-primary').trim());

  test('should use teal on player pages and blue on control panel @design', async ({ page }) => {
    await openPage(page, '/v1/control-panel/login');
    const panel = await primary(page);
    await openPage(page, '/v1/players/account/login');
    const player = await primary(page);
    const playerLink = await page.evaluate(() => getComputedStyle(document.documentElement).getPropertyValue('--link').trim());

    expect(playerLink).not.toBe('');
    expect(player).toBe(playerLink);
    expect(panel).not.toBe(player);
  });

  test('should draw primary submit buttons as pills and contrast buttons compact @design', async ({ page }) => {
    await openPage(page, '/v1/control-panel/login');

    const radii = await page.evaluate(() => {
      const probe = (cls: string) => {
        const b = document.createElement('button');
        b.type = 'submit';
        b.className = cls;
        document.body.append(b);
        const r = getComputedStyle(b).borderTopLeftRadius;
        b.remove();
        return r;
      };
      const real = document.querySelector('button[type=submit], input[type=submit]')!;
      return { real: getComputedStyle(real).borderTopLeftRadius, pill: getComputedStyle(document.documentElement).getPropertyValue('--radius-pill').trim(), contrast: probe('contrast'), compact: getComputedStyle(document.documentElement).getPropertyValue('--radius-compact').trim() };
    });

    expect([radii.real, radii.contrast]).toEqual([radii.pill, radii.compact]);
  });
});
