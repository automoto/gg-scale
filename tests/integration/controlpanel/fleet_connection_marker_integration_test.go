//go:build integration

// e2e:bucket b

package controlpanel_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
)

// newMarker is a random text that no other test uses.
func newMarker(t *testing.T, kind string) string {
	t.Helper()
	b := make([]byte, 12)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return "tok-" + kind + "-" + hex.EncodeToString(b)
}

// encodedForms are the texts of the marker in base64 (standard and URL
// alphabets, at each of the three byte offsets, without the groups at the
// ends that mix with other bytes) and in hex. A value that holds the marker
// in one of these forms holds the text.
func encodedForms(marker string) []string {
	forms := []string{hex.EncodeToString([]byte(marker))}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
		for offset := range 3 {
			s := enc.EncodeToString(append(make([]byte, offset), marker...))
			start := 0
			if offset > 0 {
				start = 4
			}
			forms = append(forms, s[start:len(s)-4])
		}
	}
	return forms
}

// holdsMarker reports whether text holds the marker as plain text or in one
// of its encoded forms.
func holdsMarker(text, marker string) bool {
	if strings.Contains(text, marker) {
		return true
	}
	for _, form := range encodedForms(marker) {
		if strings.Contains(text, form) {
			return true
		}
	}
	return false
}

// place is one place that the test searches, with its size.
type place struct {
	name  string
	text  string
	rows  int
	bytes int
}

// TestFleetConnection_marker_secret_should_not_leave_the_seal runs each
// path of a connection through the pages, the management API, the cleanup
// job and the operator release, with the real Agones plugin and a cluster
// that echoes the token in its errors. The token (and the replaced token,
// and a wrong typed token) must be in no answer, log line, table row, job
// error, metric or returned error, while the cluster does get it.
func TestFleetConnection_marker_secret_should_not_leave_the_seal(t *testing.T) {
	// Arrange
	// The log is shared by the tests of the package: this test searches and
	// checks only the part written after this point.
	logStart := len(connLog.String())
	token, replaced, wrong := newMarker(t, "TOKEN"), newMarker(t, "REPLACED"), newMarker(t, "WRONG")
	printCheck := newMarker(t, "PRINTCHECK")
	markers := map[string]string{"token": token, "replaced token": replaced, "wrong token": wrong}
	target := newKubeAPI(t, token, replaced)
	w := newAgonesWorld(t, agonesWorldOptions{tokens: []string{token, replaced}, ports: []uint16{target.port()}})
	cluster := w.cluster
	rec := &recorder{}
	owner, csrf := w.owner()
	apiToken := w.token(w.ownerID, allScopes...)
	ctx := context.Background()
	var returned []string // each error value that a call returned, as text
	status := func(e exchange) int { return e.status }
	version := func(id int64) int64 {
		return w.scalar(`SELECT version FROM fleet_connections WHERE id = $1`, id)
	}

	// Act: the create form.
	cluster.set(func(k *kubeAPI) { k.fail = http.StatusUnauthorized })
	require.Equal(t, http.StatusUnprocessableEntity, status(rec.post(t, owner, "test of unsaved values, 401", w.connectionsURL("/test"), w.agonesForm(csrf, "eu", cluster.srv.URL, token))))
	cluster.normal()
	require.Equal(t, http.StatusOK, status(rec.post(t, owner, "test of unsaved values, passes", w.connectionsURL("/test"), w.agonesForm(csrf, "eu", cluster.srv.URL, token))))
	cluster.set(func(k *kubeAPI) { k.fail = http.StatusForbidden })
	require.Equal(t, http.StatusUnprocessableEntity, status(rec.post(t, owner, "create, 403", w.connectionsURL(""), w.agonesForm(csrf, "eu", cluster.srv.URL, token))))
	cluster.normal()
	require.Equal(t, http.StatusSeeOther, status(rec.post(t, owner, "create", w.connectionsURL(""), w.agonesForm(csrf, "eu", cluster.srv.URL, token))))
	id := w.connectionID("eu")
	detail := w.connectionsURL("/" + idString(id))
	credentialsColumn := func() string {
		return w.text(`SELECT credentials::text FROM fleet_connections WHERE id = $1`, id)
	}
	sealed := []string{credentialsColumn()}
	// page reads a page that must answer 200, so a refused page is not
	// searched as if it were the page.
	page := func(c *http.Client, label, rawURL string) exchange {
		t.Helper()
		e := rec.get(t, c, label, rawURL)
		require.Equal(t, http.StatusOK, e.status, label)
		return e
	}
	page(owner, "list page", w.connectionsURL(""))
	page(owner, "detail page", detail)
	page(owner, "new page", w.connectionsURL("/new"))
	page(owner, "fields fragment", w.connectionsURL("/new/form?plugin=agones"))

	// Act: the test of the saved connection, on the page and in the API.
	cluster.set(func(k *kubeAPI) { k.fail = http.StatusInternalServerError })
	require.Equal(t, http.StatusUnprocessableEntity, status(rec.post(t, owner, "saved test, 500", detail+"/test", url.Values{"_csrf": {csrf}})))
	cluster.normal()
	require.Equal(t, http.StatusSeeOther, status(rec.post(t, owner, "saved test, passes", detail+"/test", url.Values{"_csrf": {csrf}})))
	connPath := "/v1/project/fleet-connections"
	rec.api(t, w, "api list", apiToken, http.MethodGet, connPath, "")
	rec.api(t, w, "api health", apiToken, http.MethodGet, connPath+"/"+idString(id)+"/health", "")
	cluster.set(func(k *kubeAPI) { k.redirect = target.srv.URL })
	require.Equal(t, http.StatusUnprocessableEntity, status(rec.api(t, w, "api test, redirect", apiToken, http.MethodPost, connPath+"/"+idString(id)+"/test", "")))
	cluster.normal()
	require.Equal(t, http.StatusOK, status(rec.api(t, w, "api test, passes", apiToken, http.MethodPost, connPath+"/"+idString(id)+"/test", "")))

	// Act: a start, a failed start and a stop through the API.
	fleetID := w.fleetOn("arena", id)
	allocPath := "/v1/project/allocations"
	first := rec.api(t, w, "allocate", apiToken, http.MethodPost, allocPath, `{"fleet":"arena","region":"eu"}`)
	require.Equal(t, http.StatusOK, first.status, first.body)
	cluster.set(func(k *kubeAPI) { k.fail = http.StatusInternalServerError })
	failed := rec.api(t, w, "allocate, 500", apiToken, http.MethodPost, allocPath, `{"fleet":"arena","region":"eu"}`)
	require.GreaterOrEqual(t, failed.status, http.StatusBadRequest, failed.body)
	cluster.normal()
	require.Equal(t, http.StatusOK, status(rec.api(t, w, "deallocate", apiToken, http.MethodPost, allocPath+"/"+allocationID(t, first)+"/deallocate", "")))
	second := rec.api(t, w, "allocate again", apiToken, http.MethodPost, allocPath, `{"fleet":"arena","region":"eu"}`)
	require.Equal(t, http.StatusOK, second.status, second.body)
	secondID := allocationID(t, second)
	page(owner, "allocations page", w.srv.URL+pathControlPanel+"/tenants/"+idString(w.tenantA)+"/projects/"+idString(w.a1)+"/allocations")

	// Act: the cleanup job. First its stop fails at the cluster (the server
	// looks gone and the delete answers 500); then each call answers 401, so
	// the list of servers and the probe fail too.
	cluster.set(func(k *kubeAPI) { k.stopFails = true })
	jobErrors := w.runCleanup()
	require.Equal(t, "1", w.text(`SELECT stop_failures::text FROM game_server_allocations WHERE id = $1`, secondID), "the job counted the failed stop")
	cluster.set(func(k *kubeAPI) { k.fail = http.StatusUnauthorized })
	jobErrors = append(jobErrors, w.runCleanup()...)
	require.Equal(t, "credentials", w.text(`SELECT coalesce(health_class, '') FROM fleet_connections WHERE id = $1`, id), "the probe stored its failure")

	// Act: a platform admin releases the server whose stops fail.
	adminID := createPlatformAdminUser(t, w.raw, "platform-admin@example.com")
	admin, adminCSRF := loginAsAdmin(t, w.srv, w.raw, adminID, "platform-admin@example.com")
	releasePage := w.srv.URL + pathControlPanel + "/admin/fleet-release"
	releaseBefore := page(admin, "release page", releasePage)
	require.Contains(t, releaseBefore.body, "/fleet-release/tenants/"+idString(w.tenantA)+"/allocations/"+secondID+`"`,
		"the release page lists the server whose stop failed")
	cluster.normal()
	cluster.set(func(k *kubeAPI) { k.stopFails = true })
	require.Equal(t, http.StatusSeeOther, status(rec.post(t, admin, "release", releasePage+"/tenants/"+idString(w.tenantA)+"/allocations/"+secondID, url.Values{"_csrf": {adminCSRF}})))
	require.Equal(t, "true", w.text(`SELECT (released_at IS NOT NULL)::text FROM game_server_allocations WHERE id = $1`, secondID), "the admin released the row")
	cluster.normal()

	// Act: a change of a setting with the secret typed again, a replace of
	// the secret, and a test and a save of a wrong typed value.
	change := w.agonesChange(csrf, version(id), "eu")
	change.Set("setting_api_url", cluster.srv.URL+"/")
	change.Set("secret_service_account_token", token)
	require.Equal(t, http.StatusSeeOther, status(rec.post(t, owner, "change with the secret typed again", detail, change)))
	replace := w.agonesChange(csrf, version(id), "eu")
	replace.Set("setting_api_url", cluster.srv.URL+"/")
	replace.Set("secret_service_account_token", replaced)
	require.Equal(t, http.StatusSeeOther, status(rec.post(t, owner, "replace the secret", detail, replace)))
	sealed = append(sealed, credentialsColumn())
	require.Equal(t, http.StatusSeeOther, status(rec.post(t, owner, "saved test after the replace", detail+"/test", url.Values{"_csrf": {csrf}})))
	wrongForm := w.agonesChange(csrf, version(id), "eu")
	wrongForm.Set("setting_api_url", cluster.srv.URL+"/")
	wrongForm.Set("secret_service_account_token", wrong)
	require.Equal(t, http.StatusUnprocessableEntity, status(rec.post(t, owner, "test only with a wrong value", detail+"/test-values", wrongForm)))
	require.Equal(t, http.StatusUnprocessableEntity, status(rec.post(t, owner, "save of a wrong value", detail, wrongForm)))
	page(owner, "detail page after the changes", detail)

	// Act: the errors that the calls return, and a print of an opened
	// connection, with %v and with slog.
	cadmin := w.mgr.ConnectionAdmin()
	actor := projectadmin.Actor{UserID: w.ownerID}
	third := rec.api(t, w, "allocate a third server", apiToken, http.MethodPost, allocPath, `{"fleet":"arena","region":"eu"}`)
	require.Equal(t, http.StatusOK, third.status, third.body)
	thirdID, err := strconv.ParseInt(allocationID(t, third), 10, 64)
	require.NoError(t, err)
	tenantCtx := db.WithTenant(ctx, w.tenantA)
	wrongValues := fleet.ConnectionCreate{
		ProjectID: w.a1, Name: "other", Plugin: "agones",
		Settings: map[string]string{"api_url": cluster.srv.URL, "namespace": "tenant-ns", "ca_certificate": cluster.caPEM()},
		Secrets:  fleet.Secrets{"service_account_token": wrong},
	}
	cluster.set(func(k *kubeAPI) { k.fail = http.StatusUnauthorized })
	res, err := cadmin.TestSavedConnection(ctx, w.tenantA, w.a1, id)
	returned = append(returned, fmt.Sprintf("%v %+v %#v", res, err, err))
	_, res, err = cadmin.CreateConnection(ctx, w.tenantA, wrongValues, actor)
	returned = append(returned, fmt.Sprintf("%v %+v %#v", res, err, err))
	res, err = cadmin.TestCreateValues(ctx, w.tenantA, wrongValues)
	returned = append(returned, fmt.Sprintf("%v %+v %#v", res, err, err))
	res, err = cadmin.TestChangeValues(ctx, w.tenantA, w.a1, id, fleet.ConnectionChange{Secrets: fleet.Secrets{"service_account_token": wrong}})
	returned = append(returned, fmt.Sprintf("%v %+v %#v", res, err, err))
	_, res, err = cadmin.UpdateConnection(ctx, w.tenantA, w.a1, id, version(id), fleet.ConnectionChange{Secrets: fleet.Secrets{"service_account_token": wrong}}, actor)
	returned = append(returned, fmt.Sprintf("%v %+v %#v", res, err, err))
	err = cadmin.ProbeConnection(ctx, w.tenantA, w.a1, id, 20*time.Second)
	returned = append(returned, fmt.Sprintf("%+v %#v", err, err))
	_, err = w.mgr.Allocate(tenantCtx, fleet.AllocationRequest{TenantID: w.tenantA, ProjectID: w.a1, FleetID: fleetID, Region: "eu"})
	returned = append(returned, fmt.Sprintf("%+v %#v", err, err))
	err = w.mgr.Deallocate(tenantCtx, fleet.AllocationID(thirdID))
	require.Error(t, err, "the stop fails at the cluster")
	returned = append(returned, fmt.Sprintf("%+v %#v", err, err))
	cluster.normal()
	require.NoError(t, w.mgr.Deallocate(tenantCtx, fleet.AllocationID(thirdID)))
	opened, err := w.conns.Get(db.WithTenant(ctx, w.tenantA), w.a1, id)
	require.NoError(t, err)
	require.NoError(t, w.conns.Open(opened))
	require.Equal(t, replaced, opened.Secrets["service_account_token"], "the opened connection holds the secret, so its print is a real check")
	printed := fmt.Sprintf("%v %+v %#v %v %+v %#v %s", opened, opened, opened, *opened, opened.Secrets, opened.Secrets, opened.Secrets)
	slog.Info("fleet connection print check", "check", printCheck, "connection", opened, "secrets", opened.Secrets, "value", *opened)

	// Act: the cleanup job ends the failed starts, then the fleet and the
	// connection are deleted.
	jobErrors = append(jobErrors, w.runCleanup()...)
	liveTables, _ := w.dumpTables()
	require.Equal(t, int64(0), w.scalar(`SELECT count(*) FROM game_server_allocations WHERE connection_id = $1 AND released_at IS NULL`, id),
		"the job ended each failed start")
	require.Less(t, status(rec.api(t, w, "delete fleet", apiToken, http.MethodDelete, "/v1/project/fleets/"+idString(fleetID), "")), 300)
	require.Equal(t, http.StatusSeeOther, status(rec.post(t, owner, "delete", detail+"/delete", url.Values{"_csrf": {csrf}})))
	page(owner, "list page after the delete", w.connectionsURL(""))
	page(admin, "release page after the release", releasePage)
	metrics := page(noRedirectHTTPClient(), "metrics", w.srv.URL+"/metrics")

	// Act: the plugin stops, so the supervisor logs the last bytes of its
	// stderr.
	pid := w.plugin.Pid()
	require.NotZero(t, pid)
	require.NoError(t, syscall.Kill(pid, syscall.SIGKILL))
	// The supervisor logs the stop before it starts the next plugin.
	require.Eventually(t, func() bool { return w.plugin.Pid() != 0 && w.plugin.Pid() != pid }, 30*time.Second, 50*time.Millisecond)

	// Assert
	logs := connLog.String()[logStart:]
	// A row that the owner role must read, so a table search that reads no
	// row of audit_log (row security) fails the controls.
	w.exec(`INSERT INTO audit_log (tenant_id, action, target, payload) VALUES ($1, 'test.search_control', 'none', '{}')`, w.tenantA)
	tables, credentials := w.dumpTables()
	answers, answerBytes := rec.all()
	places := []place{
		{name: "server log (slog of every component, the supervisor record of the plugin stderr included)", text: logs},
		{name: "plugin stderr through the supervisor log", text: stderrOfStoppedPlugin(logs)},
		{name: "HTTP answers: status, every header and body of " + fmt.Sprint(rec.count()) + " answers", text: answers},
		{name: "/metrics text", text: metrics.body},
		{name: "River job errors of the cleanup runs", text: strings.Join(jobErrors, "\n")},
		{name: "errors that the calls returned", text: strings.Join(returned, "\n")},
		{name: "print of an opened connection", text: printed},
	}
	var tableNames []string
	for name := range tables {
		tableNames = append(tableNames, name)
	}
	sort.Strings(tableNames)
	for _, name := range tableNames {
		places = append(places,
			place{name: "table " + name + " (before the delete)", text: liveTables[name].text, rows: liveTables[name].rows},
			place{name: "table " + name + " (at the end)", text: tables[name].text, rows: tables[name].rows})
	}
	places = append(places,
		place{name: "fleet_connections.credentials as text, after the create and after the replace", text: strings.Join(sealed, "\n"), rows: len(sealed)},
		place{name: "fleet_connections.credentials as text, at the end", text: credentials.text, rows: credentials.rows})
	var found []string
	for i := range places {
		places[i].bytes = len(places[i].text)
		for kind, m := range markers {
			if holdsMarker(places[i].text, m) {
				found = append(found, places[i].name+": "+kind)
			}
		}
		t.Logf("searched %-100s rows=%d bytes=%d", places[i].name, places[i].rows, places[i].bytes)
	}
	allAuths, okAuths := cluster.seen()
	targetConns, targetRequests := target.counts()
	t.Logf("the cluster got %d requests, %d answered 2xx; the HTTP answers hold %d bytes", len(allAuths), len(okAuths), answerBytes)

	t.Run("should_put_no_marker_in_any_place", func(t *testing.T) {
		assert.Empty(t, found)
	})
	// The same search finds the marker where it is, in each form.
	t.Run("should_find_the_marker_with_the_search_of_the_places", func(t *testing.T) {
		assert.Equal(t, []bool{true, true, true, true}, []bool{
			holdsMarker(strings.Join(allAuths, "\n"), token),
			holdsMarker(base64.StdEncoding.EncodeToString([]byte("a"+token+"bc")), token),
			holdsMarker(base64.URLEncoding.EncodeToString([]byte("ab"+replaced)), replaced),
			holdsMarker(hex.EncodeToString([]byte(wrong)), wrong),
		})
	})
	t.Run("should_send_the_token_and_the_replaced_token_in_the_calls_that_work", func(t *testing.T) {
		assert.Equal(t, []bool{true, true}, []bool{contains(okAuths, "Bearer "+token), contains(okAuths, "Bearer "+replaced)})
	})
	t.Run("should_send_the_wrong_token_to_the_cluster", func(t *testing.T) {
		assert.True(t, contains(allAuths, "Bearer "+wrong))
	})
	t.Run("should_send_nothing_to_the_redirect_target", func(t *testing.T) {
		assert.Equal(t, []int{0, 0}, []int{targetConns, targetRequests})
	})
	t.Run("should_put_no_text_of_the_cluster_in_an_answer_a_row_or_a_metric", func(t *testing.T) {
		var where []string
		for _, p := range places {
			if strings.HasPrefix(p.name, "server log") || strings.HasPrefix(p.name, "plugin stderr") {
				continue
			}
			if strings.Contains(p.text, kubeEchoMarker) {
				where = append(where, p.name)
			}
		}
		assert.Empty(t, where)
	})
	// Each place must hold what the paths wrote, or an empty search passes.
	t.Run("should_search_places_that_hold_the_records_of_the_paths", func(t *testing.T) {
		assert.Equal(t,
			[]bool{true, true, true, true, true, true, true, true, true, true, true},
			[]bool{
				strings.Contains(logs, "fleet plugin: connection call failed"),
				strings.Contains(logs, "fleet connections: a stop on a connection failed"),
				strings.Contains(logs, printCheck),
				stderrOfStoppedPlugin(logs) != "",
				// The connection paths write their audit rows to
				// platform_audit_log; audit_log holds only the control row.
				tables["audit_log"].rows == 1,
				strings.Contains(metrics.body, "ggscale_http_request_duration_seconds"),
				tables["platform_audit_log"].rows >= 6,
				tables["fleet_allocation_events"].rows > 0,
				tables["river_job"].rows >= 3 && len(jobErrors) > 0,
				len(sealed[0]) > 100 && len(sealed[1]) > 100 && sealed[0] != sealed[1],
				liveTables["fleet_connections"].rows == 1 && strings.Contains(tables["fleet_connections"].text, `"deleted_at": "`),
			})
	})
}

// allocationID is the id in the JSON answer of an allocation.
func allocationID(t *testing.T, e exchange) string {
	t.Helper()
	var out struct {
		ID int64 `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(e.body), &out), e.body)
	require.NotZero(t, out.ID, e.body)
	return idString(out.ID)
}

// stderrOfStoppedPlugin returns the stderr value of each supervisor record of
// a stopped plugin in the text log.
func stderrOfStoppedPlugin(logs string) string {
	var out []string
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, "fleet plugin: plugin stopped") {
			continue
		}
		if i := strings.Index(line, "stderr="); i >= 0 {
			out = append(out, line[i+len("stderr="):])
		}
	}
	return strings.Join(out, "\n")
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
