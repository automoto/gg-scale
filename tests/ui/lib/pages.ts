// Same value as longProjectName in scripts/ggscale-seed/main.go. The project has no
// players and no leaderboards.
export const longProjectName = 'An Extremely Long Named Game Project That Checks How Narrow Menus Cut Long Names';

export type PageDef = {
  name: string;
  path: string;
  role: 'admin' | 'owner' | 'player' | 'anon';
  group: 'auth' | 'tenant' | 'project' | 'admin' | 'player';
  visual: boolean;
  // Expected status when the page answers with an error code on purpose.
  status?: number;
};

const cp = '/v1/control-panel';
const tenant = `${cp}/tenants/1`;
const project = `${tenant}/projects/1`;
const pl = '/v1/players/account';

const page = (
  name: string,
  path: string,
  role: PageDef['role'],
  group: PageDef['group'],
  visual = true,
  status?: number,
): PageDef => ({ name, path, role, group, visual, status });

// Pages that need a one-time token, or a disabled feature, are left out.
// Paths use the fixed seed data: tenant 1, project 1, player 1.
export const pages: PageDef[] = [
  page('control panel login', `${cp}/login`, 'anon', 'auth'),
  page('control panel forgot password', `${cp}/forgot-password`, 'anon', 'auth', false),
  // No token: renders the invalid-link page with status 410.
  page('control panel reset password', `${cp}/reset-password`, 'anon', 'auth', false, 410),
  page('control panel request access', `${cp}/request-access`, 'anon', 'auth'),

  // The key features dialog is an htmx fragment: see fragments.spec.ts.
  page('tenant list', cp, 'owner', 'tenant'),
  page('help', `${cp}/help`, 'owner', 'tenant', false),
  page('new tenant', `${cp}/tenants/new`, 'admin', 'tenant', false),
  page('account password', `${cp}/account/password`, 'owner', 'tenant', false),
  page('project list', `${tenant}/projects`, 'owner', 'tenant', false),
  page('new project', `${tenant}/projects/new`, 'owner', 'tenant'),
  page('api keys', `${tenant}/api-keys`, 'owner', 'tenant'),
  page('new api key', `${tenant}/api-keys/new`, 'owner', 'tenant', false),
  page('team', `${tenant}/team`, 'owner', 'tenant', false),
  page('invite teammate', `${tenant}/team/invite`, 'owner', 'tenant', false),
  // Owner view. The plan tab has the change request forms and the "Your requests" table (seeded on tenant 1).
  page('tenant settings', `${tenant}/settings`, 'owner', 'tenant'),
  page('tenant custom token', `${tenant}/settings/custom-token`, 'owner', 'tenant', false),
  page('tenant plan', `${tenant}/settings/plan`, 'owner', 'tenant'),
  // Admin view: tier form and the feature grants table.
  page('tenant settings as admin', `${tenant}/settings`, 'admin', 'tenant', false),
  // Owner view: read-only quota table. Admin view: the limit forms.
  page('rate limits', `${tenant}/rate-limits`, 'owner', 'tenant', false),
  page('rate limits as admin', `${tenant}/rate-limits`, 'admin', 'tenant', false),

  // The link player dialog is an htmx fragment: see fragments.spec.ts and visual.spec.ts.
  // The UI stack has project fleet plugins (FLEET_PROJECT_PLUGINS) but no default fleet backend,
  // so the fleet pages show the configured state and no fleet is active. The seed has no
  // allocation, so the allocation detail page answers 404.
  page('players', `${project}/players`, 'owner', 'project'),
  page('player detail', `${project}/players/1`, 'owner', 'project'),
  page('bans', `${project}/players/bans`, 'owner', 'project', false),
  page('invite player', `${project}/players/invite`, 'owner', 'project', false),
  page('leaderboards', `${project}/leaderboards`, 'owner', 'project'),
  page('new leaderboard', `${project}/leaderboards/new`, 'owner', 'project'),
  page('leaderboard detail', `${project}/leaderboards/1`, 'owner', 'project', false),
  page('project settings', `${project}/settings`, 'owner', 'project', false),
  page('remote config', `${project}/settings/remote-config`, 'owner', 'project', false),
  page('browser origins', `${project}/settings/browser-origins`, 'owner', 'project', false),
  page('steam sign-in', `${project}/settings/steam`, 'owner', 'project', false),
  page('players without a match', `${project}/players?q=zzzz`, 'owner', 'project', false),
  page('players page 2', `${project}/players?page=2`, 'owner', 'project', false),
  page('management tokens', `${project}/management-tokens`, 'owner', 'project', false),
  page('fleets', `${project}/fleets`, 'owner', 'project', false),
  page('fleet detail', `${project}/fleets/1`, 'owner', 'project', false),
  page('new fleet', `${project}/fleets/new`, 'owner', 'project', false),
  page('allocations', `${project}/allocations`, 'owner', 'project', false),
  page('allocation detail', `${project}/allocations/1`, 'owner', 'project', false, 404),
  page('new allocation', `${project}/allocations/new`, 'owner', 'project', false),
  page('matchmaker', `${project}/matchmaker`, 'owner', 'project', false),
  // The long-name project's players and leaderboards pages (empty states) are in
  // design.spec.ts and visual.spec.ts: its ID is looked up by name (longNameProject).

  // The player account detail page has a run-time ID: see design.spec.ts (playerAccountDetail).
  // The plugins page needs a plugin fleet backend, so it is covered by a Go test only.
  page('platform users', `${cp}/admin/users`, 'admin', 'admin'),
  page('tenant signups', `${cp}/admin/tenant-signups`, 'admin', 'admin'),
  page('change requests', `${cp}/admin/change-requests`, 'admin', 'admin'),
  page('platform player accounts', `${cp}/admin/player-accounts`, 'admin', 'admin', false),
  page('platform team', `${cp}/admin/team`, 'admin', 'admin', false),
  page('invite platform admin', `${cp}/admin/team/invite`, 'admin', 'admin', false),
  page('server settings', `${cp}/admin/settings`, 'admin', 'admin', false),
  // The seed has no allocation, so the list reads no plugin field list.
  page('server release', `${cp}/admin/fleet-release`, 'admin', 'admin', false),

  page('player login', `${pl}/login`, 'anon', 'auth'),
  page('player signup', `${pl}/signup`, 'anon', 'auth'),
  page('player forgot password', `${pl}/forgot-password`, 'anon', 'auth', false),
  page('player home', `${pl}/`, 'player', 'player'),
  page('player friends', `${pl}/friends`, 'player', 'player'),
  page('player remote addresses', `${pl}/remote-addrs`, 'player', 'player'),
  page('player new remote address', `${pl}/remote-addrs/new`, 'player', 'player', false),
  page('player two-factor', `${pl}/2fa`, 'player', 'player'),
  page('player edit remote address', `${pl}/remote-addrs/ip-lan/edit`, 'player', 'player', false),
  page('player remove remote address', `${pl}/remote-addrs/ip-lan/delete`, 'player', 'player', false),
  // The unlink and delete data pages have a seed-dependent player ID: see design.spec.ts (playerGamePath).
];
