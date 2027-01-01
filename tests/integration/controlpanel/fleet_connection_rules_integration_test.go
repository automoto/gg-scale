//go:build integration

// e2e:bucket b

package controlpanel_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/managementtoken"
)

// secretAgainText is the field error of a secret that a changed setting
// needs again.
const secretAgainText = "Enter this secret again, because a setting of the connection changed."

// newCAPEM is a new self-signed CA certificate in PEM.
func newCAPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "other-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// A change of a setting that the plugin does not mark not_address needs each
// secret again, not only a change of the URL: an empty secret input is a
// field error next to the secret, with no plugin call and no change.
func TestChangeForm_with_the_namespace_changed_and_an_empty_secret_should_show_the_secret_error(t *testing.T) {
	cases := map[string]string{"test only": "/test-values", "save": ""}
	for name, rest := range cases {
		t.Run(name, func(t *testing.T) {
			p := newConnPanel(t, defaultConnOptions())
			c, csrf := p.owner(t)
			id := p.create(t, c, csrf, "eu", "tok-STORED")
			before, calls := p.connState(t, id), p.plugin.calls()
			form := changeForm(csrf, 1, "eu")
			form.Set("setting_namespace", "other-games")
			form.Set("secret_token", "")

			// Act
			resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+rest), form)

			// Assert
			assert.Equal(t,
				[]any{http.StatusUnprocessableEntity, true, false, calls, before},
				[]any{resp.StatusCode, strings.Contains(body, fieldErrorHTML("secret_token", "Field token: "+secretAgainText)),
					strings.Contains(body, "tok-STORED"), p.plugin.calls(), p.connState(t, id)})
		})
	}
}

// With the real Agones plugin: a changed CA certificate (not marked
// not_address) needs the token again, for "Test only" and for the save.
func TestAgonesChange_with_a_changed_certificate_and_an_empty_token_should_show_the_secret_error(t *testing.T) {
	token := "tok-agones-cert-stored"
	w := newAgonesWorld(t, agonesWorldOptions{tokens: []string{token}})
	owner, csrf := w.owner()
	resp, body := tfPostForm(t, owner, w.connectionsURL(""), w.agonesForm(csrf, "eu", w.cluster.srv.URL, token))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	id := w.connectionID("eu")
	state := func() string {
		return w.text(`SELECT version || ' ' || settings::text || ' ' || credentials::text FROM fleet_connections WHERE id = $1`, id)
	}
	otherCA := newCAPEM(t)
	for name, rest := range map[string]string{"test only": "/test-values", "save": ""} {
		t.Run(name, func(t *testing.T) {
			before, calls := state(), w.plugin.tests.Load()
			form := w.agonesChange(csrf, 1, "eu")
			form.Set("setting_ca_certificate", otherCA)

			// Act
			resp, body := tfPostForm(t, owner, w.connectionsURL("/"+idString(id)+rest), form)

			// Assert
			assert.Equal(t,
				[]any{http.StatusUnprocessableEntity, true, false, calls, before},
				[]any{resp.StatusCode, strings.Contains(body, fieldErrorHTML("secret_service_account_token", "Field service_account_token: "+secretAgainText)),
					strings.Contains(body, token), w.plugin.tests.Load(), state()})
		})
	}
}

// Control: the namespace of Agones is marked not_address, so its change
// keeps the stored token and saves.
func TestAgonesChange_with_the_namespace_changed_and_an_empty_token_should_save(t *testing.T) {
	// Arrange
	token := "tok-agones-ns-stored"
	w := newAgonesWorld(t, agonesWorldOptions{tokens: []string{token}})
	owner, csrf := w.owner()
	resp, body := tfPostForm(t, owner, w.connectionsURL(""), w.agonesForm(csrf, "eu", w.cluster.srv.URL, token))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	id := w.connectionID("eu")
	form := w.agonesChange(csrf, 1, "eu")
	form.Set("setting_namespace", "other-ns")

	// Act
	resp, body = tfPostForm(t, owner, w.connectionsURL("/"+idString(id)), form)

	// Assert
	assert.Equal(t, []any{http.StatusSeeOther, "other-ns"},
		[]any{resp.StatusCode, w.text(`SELECT settings->>'namespace' FROM fleet_connections WHERE id = $1`, id)}, body)
}

// operatorWorld is an agonesWorld with a connection of the owner and a
// signed-in fleet operator.
type operatorWorld struct {
	*agonesWorld
	token    string
	id       int64
	operator *http.Client
	csrf     string
	opToken  string
}

// newOperatorWorld makes the world with the test budget of the project;
// 0 is no limit. The create of the connection uses one test of it.
func newOperatorWorld(t *testing.T, testsPerMinute int) operatorWorld {
	t.Helper()
	token := newMarker(t, "OPERATOR")
	w := newAgonesWorld(t, agonesWorldOptions{tokens: []string{token}, testsPerMinute: testsPerMinute})
	owner, ownerCSRF := w.owner()
	resp, body := tfPostForm(t, owner, w.connectionsURL(""), w.agonesForm(ownerCSRF, "eu", w.cluster.srv.URL, token))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	operator, csrf, operatorID := w.member("operator@example.com", "admin", true)
	return operatorWorld{
		agonesWorld: w, token: token, id: w.connectionID("eu"), operator: operator, csrf: csrf,
		opToken: w.token(operatorID, managementtoken.ScopeFleetConnectionsRead),
	}
}

// A fleet operator reads the connections on each page and in the API, and
// no answer holds the stored token.
func TestFleetOperator_should_read_the_connections_and_no_secret(t *testing.T) {
	// Arrange
	w := newOperatorWorld(t, 0)
	rec := &recorder{}
	detail := w.connectionsURL("/" + idString(w.id))

	// Act
	reads := []exchange{
		rec.get(t, w.operator, "list page", w.connectionsURL("")),
		rec.get(t, w.operator, "detail page", detail),
		rec.get(t, w.operator, "fleets page", w.srv.URL+pathControlPanel+"/tenants/"+idString(w.tenantA)+"/projects/"+idString(w.a1)+"/fleets"),
		rec.api(t, w.agonesWorld, "api list", w.opToken, http.MethodGet, "/v1/project/fleet-connections", ""),
		rec.api(t, w.agonesWorld, "api health", w.opToken, http.MethodGet, "/v1/project/fleet-connections/"+idString(w.id)+"/health", ""),
	}
	rec.get(t, w.operator, "new page", w.connectionsURL("/new"))
	rec.get(t, w.operator, "fields fragment", w.connectionsURL("/new/form?plugin=agones"))

	// Assert
	var statuses []int
	for _, e := range reads {
		statuses = append(statuses, e.status)
	}
	answers, _ := rec.all()
	assert.Equal(t,
		[]any{[]int{200, 200, 200, 200, 200}, false, true},
		[]any{statuses, holdsMarker(answers, w.token), strings.Contains(answers, `"eu"`) || strings.Contains(answers, ">eu<")})
}

// A fleet operator cannot create, change, test or delete a connection on
// the pages: each write is 403, with no plugin call and no change.
func TestFleetOperator_should_not_write_or_test_a_connection_on_the_pages(t *testing.T) {
	w := newOperatorWorld(t, 0)
	state := func() string {
		return w.text(`SELECT version || ' ' || (deleted_at IS NULL) || ' ' || settings::text || ' ' || credentials::text FROM fleet_connections WHERE id = $1`, w.id)
	}
	before, calls := state(), w.plugin.tests.Load()
	typed := func() url.Values {
		f := w.agonesChange(w.csrf, 1, "renamed")
		f.Set("secret_service_account_token", w.token)
		return f
	}
	writes := map[string]struct {
		rest string
		form url.Values
	}{
		"create":                  {"", w.agonesForm(w.csrf, "other", w.cluster.srv.URL, w.token)},
		"test of the create form": {"/test", w.agonesForm(w.csrf, "other", w.cluster.srv.URL, w.token)},
		"change":                  {"/" + idString(w.id), typed()},
		"test of the change form": {"/" + idString(w.id) + "/test-values", typed()},
		"test":                    {"/" + idString(w.id) + "/test", url.Values{"_csrf": {w.csrf}}},
		"delete":                  {"/" + idString(w.id) + "/delete", url.Values{"_csrf": {w.csrf}}},
	}
	for name, wr := range writes {
		t.Run(name, func(t *testing.T) {
			// Act
			resp, body := tfPostForm(t, w.operator, w.connectionsURL(wr.rest), wr.form)

			// Assert
			assert.Equal(t, []any{http.StatusForbidden, false}, []any{resp.StatusCode, holdsMarker(body, w.token)})
		})
	}
	assert.Equal(t, []any{before, calls, int64(1)},
		[]any{state(), w.plugin.tests.Load(), w.scalar(`SELECT count(*) FROM fleet_connections`)})
}

// The scope fleet_connections:read is "read and test": a token that a fleet
// operator made on the token page lists the connections, reads their health
// and runs the test of a saved connection inside the test budget of the
// project. It has no create, change or delete route, and no answer holds a
// secret.
func TestFleetOperator_token_should_list_read_health_and_test_inside_the_test_budget(t *testing.T) {
	// Arrange
	// The page keeps the test behind the manage right; the scope does not.
	w := newOperatorWorld(t, 2)
	resp, page := tfPostForm(t, w.operator,
		w.srv.URL+pathControlPanel+"/tenants/"+idString(w.tenantA)+"/projects/"+idString(w.a1)+"/management-tokens",
		url.Values{"_csrf": {w.csrf}, "label": {"operator"}, "access_fleet_connections": {"read"}})
	require.Less(t, resp.StatusCode, http.StatusBadRequest, page)
	start := strings.Index(page, managementtoken.TokenPrefix)
	require.GreaterOrEqual(t, start, 0, "the page shows the new token")
	opToken := page[start : start+len(managementtoken.TokenPrefix)+43]
	calls := w.plugin.tests.Load()
	rec := &recorder{}
	connPath := "/v1/project/fleet-connections"
	one := connPath + "/" + idString(w.id)

	// Act
	reads := []int{
		rec.api(t, w.agonesWorld, "list", opToken, http.MethodGet, connPath, "").status,
		rec.api(t, w.agonesWorld, "health", opToken, http.MethodGet, one+"/health", "").status,
		rec.api(t, w.agonesWorld, "test", opToken, http.MethodPost, one+"/test", "").status,
		rec.api(t, w.agonesWorld, "test over the budget", opToken, http.MethodPost, one+"/test", "").status,
	}
	writes := []int{
		rec.api(t, w.agonesWorld, "create", opToken, http.MethodPost, connPath, `{"name":"other","plugin":"agones"}`).status,
		rec.api(t, w.agonesWorld, "change put", opToken, http.MethodPut, one, `{"name":"renamed"}`).status,
		rec.api(t, w.agonesWorld, "change patch", opToken, http.MethodPatch, one, `{"name":"renamed"}`).status,
		rec.api(t, w.agonesWorld, "delete", opToken, http.MethodDelete, one, "").status,
	}

	// Assert
	answers, _ := rec.all()
	var noRoute []bool
	for _, s := range writes {
		noRoute = append(noRoute, s == http.StatusNotFound || s == http.StatusMethodNotAllowed)
	}
	assert.Equal(t,
		[]any{[]int{200, 200, 200, 429}, []bool{true, true, true, true}, calls + 1, false, "eu"},
		[]any{reads, noRoute, w.plugin.tests.Load(), holdsMarker(answers, w.token),
			w.text(`SELECT name FROM fleet_connections WHERE id = $1 AND deleted_at IS NULL`, w.id)},
		writes)
}

// An owner without the fleet_connections grant gets 403 with the grant text
// on each write, and no plugin call.
func TestFleetConnectionRoutes_without_the_grant_should_answer_each_write_with_the_grant_text(t *testing.T) {
	o := defaultConnOptions()
	o.grantsA = []string{"dedicated_servers"}
	p := newConnPanel(t, o)
	c, csrf := p.owner(t)

	for _, rc := range connectionRoutes(1) {
		if rc.method != http.MethodPost {
			continue
		}
		t.Run(rc.name, func(t *testing.T) {
			// Act
			resp, body := p.call(t, c, csrf, p.url(p.tenantA, p.a1, ""), rc)

			// Assert
			assert.Equal(t, []any{http.StatusForbidden, true},
				[]any{resp.StatusCode, strings.Contains(body, "Fleet connections are not enabled for this Account Tenant.")}, body)
		})
	}
	assert.Equal(t, []int{0, 0}, []int{p.plugin.calls(), p.liveConnections(t)})
}

// grantWorld is an agonesWorld with a connection, a fleet on it and one
// running server, started through the API.
type grantWorld struct {
	*agonesWorld
	owner    *http.Client
	csrf     string
	apiToken string
	id       int64
	allocID  string
}

func newGrantWorld(t *testing.T) grantWorld {
	t.Helper()
	token := "tok-grant"
	w := newAgonesWorld(t, agonesWorldOptions{tokens: []string{token}})
	owner, csrf := w.owner()
	resp, body := tfPostForm(t, owner, w.connectionsURL(""), w.agonesForm(csrf, "eu", w.cluster.srv.URL, token))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	g := grantWorld{agonesWorld: w, owner: owner, csrf: csrf, apiToken: w.token(w.ownerID, allScopes...), id: w.connectionID("eu")}
	w.fleetOn("arena", g.id)
	rec := &recorder{}
	e := rec.api(t, w, "allocate", g.apiToken, http.MethodPost, "/v1/project/allocations", `{"fleet":"arena","region":"eu"}`)
	require.Equal(t, http.StatusOK, e.status, e.body)
	g.allocID = allocationID(t, e)
	return g
}

// revoke turns the feature grant of tenant A off through the settings page
// of a platform admin, which also drops the caches of the tenant.
func (g grantWorld) revoke(t *testing.T, feature string) {
	t.Helper()
	adminID := createPlatformAdminUser(t, g.raw, "platform-admin@example.com")
	require.NoError(t, g.authz.ReloadPolicy())
	admin, csrf := loginAsAdmin(t, g.srv, g.raw, adminID, "platform-admin@example.com")
	resp, body := tfPostForm(t, admin, g.srv.URL+pathControlPanel+"/tenants/"+idString(g.tenantA)+"/settings/features",
		url.Values{"_csrf": {csrf}, "feature": {feature}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	require.Equal(t, "false", g.text(`SELECT coalesce(bool_or(enabled), false)::text FROM feature_grants WHERE tenant_id = $1 AND feature = $2`, g.tenantA, feature))
}

// After the fleet_connections grant is removed, the connection pages show
// the locked section, a start on the connection is refused with no call to
// the cluster, and the cleanup job stops the running server.
func TestFleetConnectionsGrant_removed_should_lock_the_pages_refuse_a_start_and_stop_the_servers(t *testing.T) {
	// Arrange
	g := newGrantWorld(t)
	allocatedBefore, _ := g.cluster.started()

	// Act
	g.revoke(t, "fleet_connections")
	_, listBody := tfGet(t, g.owner, g.connectionsURL(""))
	_, detailBody := tfGet(t, g.owner, g.connectionsURL("/"+idString(g.id)))
	rec := &recorder{}
	start := rec.api(t, g.agonesWorld, "allocate", g.apiToken, http.MethodPost, "/v1/project/allocations", `{"fleet":"arena","region":"eu"}`)
	jobErrors := g.runCleanup()

	// Assert
	allocated, deleted := g.cluster.started()
	assert.Equal(t,
		[]any{true, true, http.StatusForbidden, true, allocatedBefore, []string{"tenant-ns/gs-1"}, "true", 0},
		[]any{strings.Contains(listBody, "Backend connections are locked"), strings.Contains(detailBody, "Backend connections are locked"),
			start.status, strings.Contains(start.body, "This fleet backend is not enabled for this Account Tenant."), allocated, deleted,
			g.text(`SELECT (released_at IS NOT NULL)::text FROM game_server_allocations WHERE id = $1`, g.allocID), len(jobErrors)},
		start.body)
}

// With only the dedicated_servers grant removed, a start through the API is
// refused with the fixed text. The allocate form answers the plain 403 of the
// control panel feature gate, as for each feature that is off.
func TestDedicatedServersGrant_removed_should_refuse_a_start_with_its_text(t *testing.T) {
	g := newGrantWorld(t)
	allocatedBefore, _ := g.cluster.started()
	g.revoke(t, "dedicated_servers")

	t.Run("management api", func(t *testing.T) {
		rec := &recorder{}

		// Act
		e := rec.api(t, g.agonesWorld, "allocate", g.apiToken, http.MethodPost, "/v1/project/allocations", `{"fleet":"arena","region":"eu"}`)

		// Assert
		assert.Equal(t, []any{http.StatusForbidden, true}, []any{e.status, strings.Contains(e.body, fleet.DedicatedServersOffText)}, e.body)
	})
	t.Run("allocate form", func(t *testing.T) {
		// Act
		resp, body := tfPostForm(t, g.owner, g.srv.URL+pathControlPanel+"/tenants/"+idString(g.tenantA)+"/projects/"+idString(g.a1)+"/allocations",
			url.Values{"_csrf": {g.csrf}, "fleet": {"arena"}, "region": {"eu"}})

		// Assert
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, body)
	})
	allocated, _ := g.cluster.started()
	assert.Equal(t, allocatedBefore, allocated, "a start reached the cluster")
}
