//go:build integration

// e2e:bucket b

package controlpanel_test

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sealedFleetPanel is a connection panel with two connections of a1 and a
// fleet on the first, made through the form with one secret config value.
type sealedFleetPanel struct {
	connPanel
	client        *http.Client
	csrf          string
	first, second int64
	fleetID       int64
}

func newSealedFleetPanel(t *testing.T) sealedFleetPanel {
	t.Helper()
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	s := sealedFleetPanel{connPanel: p, client: c, csrf: csrf}
	s.first = p.create(t, c, csrf, "eu-cluster", "tok-1")
	s.second = p.create(t, c, csrf, "us-cluster", "tok-2")
	resp, body := tfPostForm(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a1)+"/fleets",
		url.Values{"_csrf": {csrf}, "name": {"arena"}, "backend": {"plugin:demo"}, "connection_id": {idString(s.first)},
			"config_key[]": {"region_secret"}, "config_value[]": {"cfg-FORMMARKER-1"}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT id FROM fleets WHERE project_id = $1 AND name = 'arena'`, p.a1).Scan(&s.fleetID))
	return s
}

func (s sealedFleetPanel) fleetURL() string {
	return s.srv.URL + pathControlPanel + "/tenants/" + idString(s.tenantA) + "/projects/" + idString(s.a1) + "/fleets/" + idString(s.fleetID)
}

func (s sealedFleetPanel) storedConnection(t *testing.T) int64 {
	t.Helper()
	var id int64
	require.NoError(t, s.raw.QueryRow(context.Background(), `SELECT connection_id FROM fleets WHERE id = $1`, s.fleetID).Scan(&id))
	return id
}

// The form shows the saved key with an empty value. A move with that empty
// value would keep the value entered for the first connection, so it is
// refused with the key named, and the fleet stays.
func TestFleetEdit_should_refuse_a_move_that_keeps_a_saved_secret_value(t *testing.T) {
	// Arrange
	s := newSealedFleetPanel(t)

	// Act
	resp, body := tfPostForm(t, s.client, s.fleetURL(), url.Values{"_csrf": {s.csrf}, "name": {"arena"},
		"connection_id": {idString(s.second)}, "config_key[]": {"region_secret"}, "config_value[]": {""}})

	// Assert
	assert.Equal(t,
		[]any{http.StatusUnprocessableEntity, true, s.first},
		[]any{resp.StatusCode, strings.Contains(html.UnescapeString(body), "or remove the key: region_secret."), s.storedConnection(t)})
}

func TestFleetEdit_should_move_with_a_newly_typed_secret_value(t *testing.T) {
	// Arrange
	s := newSealedFleetPanel(t)

	// Act
	resp, body := tfPostForm(t, s.client, s.fleetURL(), url.Values{"_csrf": {s.csrf}, "name": {"arena"},
		"connection_id": {idString(s.second)}, "config_key[]": {"region_secret"}, "config_value[]": {"cfg-FORMMARKER-2"}})

	// Assert
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	assert.Equal(t, s.second, s.storedConnection(t))
}

func TestFleetEdit_should_keep_a_saved_secret_value_when_the_fleet_does_not_move(t *testing.T) {
	// Arrange
	s := newSealedFleetPanel(t)

	// Act
	resp, body := tfPostForm(t, s.client, s.fleetURL(), url.Values{"_csrf": {s.csrf}, "name": {"renamed"},
		"connection_id": {idString(s.first)}, "config_key[]": {"region_secret"}, "config_value[]": {""}})

	// Assert
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	_, page := tfGet(t, s.client, s.fleetURL())
	assert.NotContains(t, page, "enter the config again")
}

// The owner changes the address of the connection. The saved value was
// entered for the old address: the fleet pages say that it must be entered
// again.
func TestFleetPages_should_ask_for_the_config_again_after_a_new_address_of_the_connection(t *testing.T) {
	// Arrange
	s := newSealedFleetPanel(t)
	_, err := s.raw.Exec(context.Background(), `UPDATE fleet_connections SET settings = jsonb_set(settings, '{api_url}', '"https://203.0.113.20"') WHERE id = $1`, s.first)
	require.NoError(t, err)

	// Act
	_, edit := tfGet(t, s.client, s.fleetURL())
	_, list := tfGet(t, s.client, s.srv.URL+pathControlPanel+"/tenants/"+idString(s.tenantA)+"/projects/"+idString(s.a1)+"/fleets")

	// Assert
	assert.Equal(t,
		[]bool{true, true},
		[]bool{strings.Contains(edit, "enter the config again and save"), strings.Contains(list, "(enter the config again)")})
}
