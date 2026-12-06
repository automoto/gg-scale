import { expect, type Page } from '@playwright/test';
import { longProjectName } from './pages';

// Walks every visible element once and returns one line per broken design rule.
// Token values are read from the page, so no hex is hard-coded here.
// signedIn marks a signed-in control panel or player page: it must have the sidebar on desktop and the drawer on phone.
// within limits the scan to the elements inside one selector (for example an htmx fragment); it skips the shell and page-level checks.
export async function scanPage(page: Page, opts: { phone: boolean; signedIn?: boolean; within?: string }): Promise<string[]> {
  const shell: string[] = [];
  // The phone menu is a closed <details>; open it so its links are scanned. Leave an open one open.
  const drawer = page.locator('.nav-drawer > summary');
  const hasDrawer = (await drawer.count()) > 0 && (await drawer.first().isVisible());
  if (!opts.within && opts.phone && hasDrawer && (await page.locator('.nav-drawer[open]').count()) === 0) {
    await drawer.first().click();
    await page.locator('.nav-drawer[open]').first().waitFor();
  }
  if (opts.signedIn && opts.phone && !hasDrawer) shell.push('missing-drawer: .nav-drawer > summary');
  if (opts.signedIn && !opts.phone && !(await page.locator('.sidebar').first().isVisible())) shell.push('missing-sidebar: .sidebar');
  const scanned = await page.evaluate(({ phone, within }) => {
    const ctx = document.createElement('canvas').getContext('2d', { willReadFrequently: true })!;
    // Any CSS color (rgb, color(srgb ...) from color-mix) to "r,g,b,a". An unparsable value
    // stays on the sentinel, so it never equals a real token.
    const rgba = (value: string) => {
      // Computed rgb()/rgba() is read exactly; canvas premultiplies translucent colors and loses precision.
      const m = value.match(/^rgba?\(\s*(\d+),\s*(\d+),\s*(\d+)(?:,\s*([\d.]+))?/);
      if (m) return [+m[1], +m[2], +m[3], m[4] === undefined ? 255 : Math.round(+m[4] * 255)];
      ctx.clearRect(0, 0, 1, 1);
      ctx.fillStyle = '#fe01fd';
      ctx.fillStyle = value;
      ctx.fillRect(0, 0, 1, 1);
      return Array.from(ctx.getImageData(0, 0, 1, 1).data);
    };
    const key = (value: string) => rgba(value).join(',');
    const found = new Map<string, string[]>();
    const add = (rule: string, el: Element, detail = '') => {
      const id = el.tagName.toLowerCase() + (el.className && typeof el.className === 'string' ? '.' + el.className.trim().split(/\s+/).join('.') : '');
      const list = found.get(rule) ?? [];
      list.push(detail ? `${id} ${detail}` : id);
      found.set(rule, list);
    };

    const tokenKey = (name: string) => {
      const value = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
      if (value === '') add('missing-token', document.documentElement, name);
      return key(value);
    };
    const indigo = ['129,140,248', '99,102,241', '79,70,229', '165,180,252'];
    const canvasColor = tokenKey('--canvas');
    const linkColor = tokenKey('--link');

    const skip = new Set(['HTML', 'HEAD', 'SCRIPT', 'STYLE', 'SVG', 'META', 'LINK', 'TITLE', 'NOSCRIPT']);
    const corners = ['top-left', 'top-right', 'bottom-right', 'bottom-left'];
    const sides = ['top', 'right', 'bottom', 'left'];
    const radiusOk = (v: string, el: Element) => {
      // A corner can be "8px 18px" (horizontal and vertical radius); check each part.
      return v.split(/\s+/).every((part) => {
        if (part.endsWith('%')) return part === '50%' && el.matches('input[type=radio]');
        const n = parseFloat(part);
        return n === 0 || n === 8 || n === 18 || n >= 999;
      });
    };
    const touch = 'button, summary, input:not([type=hidden]):not([type=checkbox]):not([type=radio]), select, .sidebar a, .nav-drawer a';
    // A checkbox or radio is tappable through its label, so measure input and labels together.
    const tapSize = (el: Element) => {
      const rects = [el.getBoundingClientRect(), ...Array.from((el as HTMLInputElement).labels ?? []).map((l) => l.getBoundingClientRect())];
      const left = Math.min(...rects.map((r) => r.left));
      const right = Math.max(...rects.map((r) => r.right));
      const top = Math.min(...rects.map((r) => r.top));
      const bottom = Math.max(...rects.map((r) => r.bottom));
      return { width: right - left, height: bottom - top };
    };

    // The nearest ancestor of a table that clips or scrolls it; null means the viewport.
    const clipBox = (table: Element) => {
      let clip = table.parentElement;
      while (clip && clip !== document.body && getComputedStyle(clip).overflowX === 'visible') clip = clip.parentElement;
      return clip && clip !== document.body ? clip : null;
    };
    const scrolled = new Set<Element>();

    for (const el of Array.from(document.querySelectorAll('*'))) {
      if (skip.has(el.tagName.toUpperCase()) || el.closest('svg') || el.closest('head')) continue;
      if (within && !el.closest(within)) continue;
      const box = el.getBoundingClientRect();
      if (box.width === 0 || box.height === 0 || !el.checkVisibility({ visibilityProperty: true })) continue;
      const cs = getComputedStyle(el);

      // Pico's idle focus ring is a zero-size shadow ("rgba(0,0,0,0) 0 0 0 0"); it draws nothing.
      const drawsShadow = cs.boxShadow.replace(/rgba?\([^)]*\)|inset|,/g, '').split(/\s+/).some((t) => t && t !== '0px');
      if (cs.boxShadow !== 'none' && drawsShadow) add('box-shadow', el, cs.boxShadow);
      if (cs.fontWeight !== '400' && cs.fontWeight !== '600') add('font-weight', el, cs.fontWeight);

      for (const c of corners) {
        const v = cs.getPropertyValue(`border-${c}-radius`);
        if (!radiusOk(v, el)) add('radius', el, `${c} ${v}`);
      }

      const colors: [string, string][] = [['color', cs.color], ['background-color', cs.backgroundColor], ['outline-color', cs.outlineColor]];
      for (const s of sides) colors.push([`border-${s}-color`, cs.getPropertyValue(`border-${s}-color`)]);
      for (const [prop, value] of colors) {
        const [r, g, b, a] = rgba(value);
        if (a !== 0 && indigo.includes([r, g, b].join(','))) add('indigo', el, `${prop} ${value}`);
      }

      const first = cs.fontFamily.split(',')[0].replace(/["']/g, '').trim().toLowerCase();
      const mono = !!el.closest('code, pre, kbd, samp');
      const want = mono ? /^jetbrains mono$/ : /^inter( variable)?$/;
      if (!want.test(first)) add('font-family', el, first);

      if (el.matches('main a:not([role=button])') && key(cs.color) !== linkColor) add('link-color', el, cs.color);

      if (phone && el.matches(touch) && (box.width < 44 || box.height < 44)) {
        add('touch-target', el, `${Math.round(box.width)}x${Math.round(box.height)}`);
      }
      if (phone && el.matches('input[type=checkbox], input[type=radio]')) {
        const size = tapSize(el);
        if (size.width < 44 || size.height < 44) add('touch-target', el, `${Math.round(size.width)}x${Math.round(size.height)} with labels`);
      }

      // A phone table cell must sit inside the box that clips or scrolls its table (or the viewport).
      if (phone && el.tagName === 'TD') {
        const clip = clipBox(el.closest('table')!);
        const outer = clip ? clip.getBoundingClientRect() : { left: 0, right: window.innerWidth };
        if (box.left < outer.left - 1 || box.right > outer.right + 1) add('table-clipped', el, `${Math.round(box.left)}..${Math.round(box.right)} outside ${Math.round(outer.left)}..${Math.round(outer.right)}`);
      }
      // Text that runs out of a stacked cell leaves the cell box in place but scrolls the clip box
      // (the page when no ancestor clips).
      if (phone && el.tagName === 'TABLE') {
        const clip = clipBox(el) ?? document.documentElement;
        if (clip && !scrolled.has(clip) && clip.scrollWidth > clip.clientWidth + 1) {
          scrolled.add(clip);
          add('table-clipped', clip, `scrolls ${clip.scrollWidth} > ${clip.clientWidth}`);
        }
      }
    }

    if (!within && key(getComputedStyle(document.body).backgroundColor) !== canvasColor) {
      add('body-background', document.body, getComputedStyle(document.body).backgroundColor);
    }
    if (!within && phone && document.documentElement.scrollWidth > window.innerWidth) {
      add('sideways-scroll', document.documentElement, `${document.documentElement.scrollWidth} > ${window.innerWidth}`);
    }

    return Array.from(found, ([rule, list]) => `${rule} x${list.length}: ${[...new Set(list)].slice(0, 3).join(' | ')}`);
  }, { phone: opts.phone, within: opts.within });
  return [...shell, ...scanned];
}

// Opens a page and fails if it did not load: an error status or a redirect (for example to login).
// status is the expected status of a page that answers with an error code on purpose (for example 410).
export async function openPage(page: Page, path: string, status?: number): Promise<void> {
  const response = await page.goto(path);
  if (status) expect(response?.status(), `status of ${path}`).toBe(status);
  else expect(response?.status(), `status of ${path}`).toBeLessThan(400);
  expect(new URL(page.url()).pathname.replace(/\/$/, ''), `final path of ${path}`).toBe(path.split('?')[0].replace(/\/$/, ''));
}

// Returns the base path of the seeded long-name project of tenant 1, found by its name
// in the project list, so a change of seed order cannot point the tests at another project.
export async function longNameProject(page: Page): Promise<string> {
  await openPage(page, '/v1/control-panel/tenants/1/projects');
  const href = await page.locator('main a', { hasText: longProjectName }).first().getAttribute('href');
  const base = href?.match(/^\/v1\/control-panel\/tenants\/1\/projects\/\d+/)?.[0];
  expect(base, `link of ${longProjectName}`).toBeTruthy();
  return base!;
}

// Path of the seeded demo player's global account detail page, found in the player accounts list
// (the account ID is a UUID that changes on each run).
export async function playerAccountDetail(page: Page): Promise<string> {
  await openPage(page, '/v1/control-panel/admin/player-accounts');
  await page.locator('input[name=q]').fill('player@demo.ggscale');
  await page.locator('main form.filter-form button[type=submit]').click();
  await page.waitForURL(/[?&]q=/);
  const href = await page.locator('main tr', { hasText: 'player@demo.ggscale' }).getByRole('button', { name: 'View' }).getAttribute('href');
  expect(href, 'link of the demo player account').toMatch(/^\/v1\/control-panel\/admin\/player-accounts\/[0-9a-f-]+$/);
  return href!;
}

// Path of the demo player's unlink or delete data page for the first linked game, found from the
// account home page (the player ID depends on the seed).
export async function playerGamePath(page: Page, action: 'unlink' | 'delete'): Promise<string> {
  await openPage(page, '/v1/players/account/');
  const href = await page.locator(`main table a[href$="/${action}"]`).first().getAttribute('href');
  expect(href, `${action} link of the demo player`).toMatch(new RegExp(`^/v1/players/account/projects/\\d+/${action}$`));
  return href!;
}

// The seed's fixed clock (`-now` in the Makefile ui-seed target). Seeded dates are on or before this day,
// so they stay the same between runs and stay visible in the screenshots.
const SEED_DAY = Date.UTC(2026, 0, 15);

// Full-page screenshot. Only run-time values after the seed day (for example last login) and "N ago" text
// are replaced, by a fixed value in the same format, so a screenshot is the same on each run and nothing is
// hidden. Seeded dates are on or before the seed day and are not touched.
// Pass fullPage false for an open drawer: its dim layer is fixed, so a full-page capture dims only the first screen.
export async function snap(page: Page, name: string, fullPage = true): Promise<void> {
  await page.evaluate((seedDay) => {
    const date = /(\d{2}:\d{2} )?(\d{4})([-/])(\d{2})\3(\d{2})( UTC)?/g;
    const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      const text = node.nodeValue ?? '';
      const next = text
        .replace(date, (m, time, y, sep, mo, d, utc) =>
          Date.UTC(+y, +mo - 1, +d) > seedDay ? `${time ? '12:00 ' : ''}2026${sep}01${sep}15${utc ?? ''}` : m)
        .replace(/\b\d+ \w+ ago\b/g, '1 hour ago');
      if (next !== text) node.nodeValue = next;
    }
  }, SEED_DAY);
  await expect(page).toHaveScreenshot(`${name}.png`, { fullPage, animations: 'disabled' });
}
