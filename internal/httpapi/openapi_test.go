package httpapi

import (
	"os"
	"sort"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// expectedV1Paths is the full set of documented /v1 paths. If a register* call
// is dropped from OpenAPIDoc (or added without updating it), this fails —
// guarding the generated spec against silent drift from the handlers.
var expectedV1Paths = []string{
	"/v1/account/remote-addrs",
	"/v1/admin/relay-nodes",
	"/v1/admin/relay-nodes/{id}",
	"/v1/admin/relay-nodes/{id}/retire",
	"/v1/auth/anonymous",
	"/v1/auth/custom-token",
	"/v1/auth/delete",
	"/v1/auth/delete/cancel",
	"/v1/auth/disable",
	"/v1/auth/link",
	"/v1/auth/link/steam",
	"/v1/auth/login",
	"/v1/auth/logout",
	"/v1/auth/password",
	"/v1/auth/password-reset",
	"/v1/auth/password-reset/confirm",
	"/v1/auth/refresh",
	"/v1/auth/signup",
	"/v1/auth/steam",
	"/v1/auth/verify",
	"/v1/auth/verify/resend",
	"/v1/config",
	"/v1/fleets/heartbeat",
	"/v1/fleets/{fleet}/servers",
	"/v1/friends",
	"/v1/friends/accounts/{account_id}",
	"/v1/friends/accounts/{account_id}/accept",
	"/v1/friends/accounts/{account_id}/block",
	"/v1/friends/accounts/{account_id}/reject",
	"/v1/friends/accounts/{account_id}/unblock",
	"/v1/friends/{player_id}",
	"/v1/friends/{player_id}/accept",
	"/v1/friends/{player_id}/block",
	"/v1/friends/{player_id}/reject",
	"/v1/friends/{player_id}/remote-addrs",
	"/v1/friends/{player_id}/request",
	"/v1/friends/{player_id}/unblock",
	"/v1/game-session",
	"/v1/game-session/{id}",
	"/v1/game-session/{id}/heartbeat",
	"/v1/game-session/{id}/join",
	"/v1/game-session/{id}/signals",
	"/v1/game-sessions",
	"/v1/healthz",
	"/v1/invite",
	"/v1/invite/{id}",
	"/v1/leaderboards",
	"/v1/leaderboards/{id}/around-me",
	"/v1/leaderboards/{id}/friends",
	"/v1/leaderboards/{id}/periods",
	"/v1/leaderboards/{id}/periods/{period}/top",
	"/v1/leaderboards/{id}/scores",
	"/v1/leaderboards/{id}/top",
	"/v1/parties",
	"/v1/parties/current",
	"/v1/parties/{id}",
	"/v1/parties/{id}/members/me",
	"/v1/parties/{id}/members/{player_id}",
	"/v1/parties/{id}/members/me/ready",
	"/v1/parties/{id}/heartbeat",
	"/v1/parties/{id}/invites",
	"/v1/party-invites",
	"/v1/party-invites/{id}/accept",
	"/v1/party-invites/{id}",
	"/v1/parties/{id}/invite-codes",
	"/v1/parties/{id}/invite-codes/{code_id}",
	"/v1/parties/join",
	"/v1/parties/{id}/queue",
	"/v1/parties/{id}/rematch",
	"/v1/matchmaker/tickets",
	"/v1/matchmaker/tickets/{id}",
	"/v1/players",
	"/v1/players/by-code/{code}",
	"/v1/players/{id}",
	"/v1/presence",
	"/v1/project/allocations",
	"/v1/project/allocations/{allocation_id}",
	"/v1/project/allocations/{allocation_id}/deallocate",
	"/v1/project/allocations/{allocation_id}/events",
	"/v1/project/allowed-origins",
	"/v1/project/api-keys",
	"/v1/project/api-keys/{api_key_id}/features",
	"/v1/project/api-keys/{api_key_id}/label",
	"/v1/project/api-keys/{api_key_id}/revoke",
	"/v1/project/fleet-connections",
	"/v1/project/fleet-connections/{connection_id}/health",
	"/v1/project/fleet-connections/{connection_id}/test",
	"/v1/project/fleets",
	"/v1/project/fleets/{fleet_id}",
	"/v1/project/fleets/{fleet_id}/restore",
	"/v1/project/health",
	"/v1/project/leaderboards",
	"/v1/project/leaderboards/{leaderboard_id}",
	"/v1/project/leaderboards/{leaderboard_id}/restore",
	"/v1/project/leaderboards/{leaderboard_id}/rollback",
	"/v1/project/limits",
	"/v1/project/limits/invites",
	"/v1/project/limits/storage",
	"/v1/project/matchmaking/queue",
	"/v1/project/matchmaking/ticket-trace",
	"/v1/project/players",
	"/v1/project/players/invite",
	"/v1/project/players/{player_id}",
	"/v1/project/players/{player_id}/delete-request",
	"/v1/project/players/{player_id}/disabled",
	"/v1/project/players/{player_id}/link",
	"/v1/project/remote-config",
	"/v1/project/remote-config/rollback",
	"/v1/project/revisions",
	"/v1/project/secret-api-keys",
	"/v1/project/steam-auth",
	"/v1/project/token",
	"/v1/profile",
	"/v1/profile/friend-code",
	"/v1/relay/credentials",
	"/v1/server/leaderboards/{id}/scores",
	"/v1/server/player-sessions/verify",
	"/v1/server/players/{player_id}/remote-addrs",
	"/v1/server/players/{player_id}/storage/objects",
	"/v1/server/players/{player_id}/storage/objects/{key}",
	"/v1/storage/objects",
	"/v1/storage/objects/{key}",
	"/v1/ws",
	"/v1/ws/ticket",
}

func TestOpenAPIDoc_covers_expected_paths(t *testing.T) {
	doc := OpenAPIDoc("1.0.0")
	require.NotNil(t, doc)

	got := make([]string, 0, len(doc.Paths))
	for p := range doc.Paths {
		got = append(got, p)
	}
	sort.Strings(got)

	want := append([]string(nil), expectedV1Paths...)
	sort.Strings(want)

	assert.Equal(t, want, got, "documented /v1 paths drifted from OpenAPIDoc registrations")
}

func TestOpenAPIDoc_never_documents_internal_surface(t *testing.T) {
	doc := OpenAPIDoc("1.0.0")
	require.NotNil(t, doc)

	for p := range doc.Paths {
		assert.NotContains(t, p, "/internal",
			"the entitlement API must stay out of the generated spec")
	}
}

// TestOpenAPIDoc_committed_spec_is_current fails when the checked-in
// openapi.yaml no longer matches what the handlers generate. The path-set test
// above only guards the in-memory doc, so a route (or a schema field like
// Credentials.stun_urls) can be added without regenerating the committed file
// that SDKs are generated from. This regenerates and diffs, telling the
// contributor to run `make openapi`. specVersion mirrors cmd/openapi-dump.
func TestOpenAPIDoc_committed_spec_is_current(t *testing.T) {
	const specVersion = "1.0.0"
	want, err := OpenAPIDoc(specVersion).YAML()
	require.NoError(t, err)

	got, err := os.ReadFile("../../openapi.yaml")
	require.NoError(t, err)

	assert.Equal(t, string(want), string(got),
		"committed openapi.yaml is stale; run `make openapi` and commit the result")
}

// TestOpenAPIDoc_schemas_carry_examples spot-checks that the wire structs
// document example values. Redoc composes response samples from these
// per-property examples; without them the docs render empty or null samples.
func TestOpenAPIDoc_schemas_carry_examples(t *testing.T) {
	doc := OpenAPIDoc("1.0.0")
	schemas := doc.Components.Schemas.Map()

	cases := []struct{ schema, property string }{
		{"AnonymousResponse", "access_token"},
		{"SessionResponse", "refresh_token"},
		{"StorageObjectResponse", "value"},
		{"StorageObjectListItemResponse", "key"},
		{"GameSessionResponse", "join_code"},
		{"PublicGameSessionEntry", "player_count"},
		{"GameSessionSignalEntry", "kind"},
		{"GameInviteEntry", "join_code"},
		{"LeaderboardEntry", "score"},
		{"FriendEntry", "status"},
		{"MatchmakerTicketResponse", "status"},
		{"Credentials", "urls"},
		{"RemoteAddrEntry", "address"},
		{"Server", "address"},
		{"ProfileResponse", "external_id"},
		{"PublicPlayerResponse", "display_name"},
		{"PlayerVerifyResponse", "external_id"},
		{"HealthzResult", "version"},
	}
	for _, tc := range cases {
		s := schemas[tc.schema]
		require.NotNil(t, s, tc.schema)
		p := s.Properties[tc.property]
		require.NotNil(t, p, "%s.%s", tc.schema, tc.property)
		assert.NotEmpty(t, p.Examples, "%s.%s must document an example", tc.schema, tc.property)
	}
}

func TestOpenAPIDoc_remote_config_documents_example_and_revalidation(t *testing.T) {
	doc := OpenAPIDoc("1.0.0")
	item := doc.Paths["/v1/config"]
	require.NotNil(t, item)
	require.NotNil(t, item.Get)

	require.Len(t, item.Get.Security, 1)
	_, hasAPIKey := item.Get.Security[0]["PublishableKey"]
	_, hasPlayer := item.Get.Security[0]["PlayerSession"]
	assert.True(t, hasAPIKey)
	assert.False(t, hasPlayer, "remote config must work before player login")

	ok := item.Get.Responses["200"]
	require.NotNil(t, ok)
	media := ok.Content["application/json"]
	require.NotNil(t, media)
	require.NotNil(t, media.Schema)
	assert.NotEmpty(t, media.Schema.Examples)
	assert.Contains(t, item.Get.Responses, "304")
}

// TestOpenAPIDoc_storage_put_body_documents_example guards the storage PUT
// request body, whose value is arbitrary JSON. Without a hand-set schema the
// generator emits `schema: {}` and the docs show a null request sample.
func TestOpenAPIDoc_storage_put_body_documents_example(t *testing.T) {
	doc := OpenAPIDoc("1.0.0")
	item := doc.Paths["/v1/storage/objects/{key}"]
	require.NotNil(t, item)
	require.NotNil(t, item.Put)
	require.NotNil(t, item.Put.RequestBody)

	mt := item.Put.RequestBody.Content["application/json"]
	require.NotNil(t, mt)
	require.NotNil(t, mt.Schema)
	assert.NotEmpty(t, mt.Schema.Description)
	assert.NotEmpty(t, mt.Schema.Examples, "storage put body must not render as a null sample")
}

// TestOpenAPIDoc_server_tier_ops_are_api_key_only guards the trust boundary of
// the /v1/server/ subtree: every operation authenticates with the secret key
// alone (the caller is a game-server workload, not a player) and must never
// document a player-session requirement.
func TestOpenAPIDoc_server_tier_ops_are_api_key_only(t *testing.T) {
	doc := OpenAPIDoc("1.0.0")

	paths := []string{
		"/v1/server/leaderboards/{id}/scores",
		"/v1/server/players/{player_id}/storage/objects",
		"/v1/server/players/{player_id}/storage/objects/{key}",
	}
	for _, p := range paths {
		item := doc.Paths[p]
		require.NotNil(t, item, p)
		for method, op := range map[string]*huma.Operation{"get": item.Get, "put": item.Put, "post": item.Post} {
			if op == nil {
				continue
			}
			require.Len(t, op.Security, 1, "%s %s", method, p)
			_, hasAPIKey := op.Security[0]["SecretKey"]
			_, hasPlayer := op.Security[0]["PlayerSession"]
			assert.True(t, hasAPIKey, "%s %s must require the secret key", method, p)
			assert.False(t, hasPlayer, "%s %s must not require a player session", method, p)
		}
	}
}

func TestOpenAPIDoc_verify_stays_api_key_only_and_documented(t *testing.T) {
	doc := OpenAPIDoc("1.0.0")
	item := doc.Paths["/v1/server/player-sessions/verify"]
	require.NotNil(t, item)
	require.NotNil(t, item.Post)

	// Opaque-401 endpoint: api-key auth only, and the body-callback op is
	// enriched with request + 200/401 response schemas.
	require.Len(t, item.Post.Security, 1)
	_, hasAPIKey := item.Post.Security[0]["SecretKey"]
	_, hasPlayer := item.Post.Security[0]["PlayerSession"]
	assert.True(t, hasAPIKey)
	assert.False(t, hasPlayer, "verify must not require a player session")

	require.NotNil(t, item.Post.RequestBody)
	assert.Contains(t, item.Post.Responses, "200")
	assert.Contains(t, item.Post.Responses, "401")
}

func TestOpenAPIDoc_error_detail_value_says_it_is_left_out(t *testing.T) {
	doc := OpenAPIDoc("test")

	value := doc.Components.Schemas.Map()["ErrorDetail"].Properties["value"]

	assert.Equal(t, errorDetailValueDescription, value.Description)
}
