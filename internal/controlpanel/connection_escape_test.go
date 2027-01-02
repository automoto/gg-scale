package controlpanel

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

const xss = `"><script>alert(1)</script><img src=x onerror=1 '`

func TestConnectionTemplates_should_escape_each_plugin_and_user_text(t *testing.T) {
	now := time.Now()
	fields := []ConnectionFieldView{
		{Key: "a", Label: xss, Help: xss, Type: "text", Value: xss},
		{Key: "b", Label: xss, Help: xss, Type: "choice", Options: []string{xss}, Value: xss},
		{Key: "c", Label: xss, Help: xss, Type: "certificate", Value: xss},
		{Key: "d", Label: xss, Help: xss, Type: "key_pair", Value: xss, SecretSet: true, CanClear: true},
		{Key: "e", Label: xss, Help: xss, Type: "secret", SecretSet: true, CanClear: true},
	}
	base := ConnectionsBase{TenantID: 1, ProjectID: 2, CSRFToken: "c", Message: xss}
	pages := map[string]string{
		"fields": renderToString(t, ConnectionFieldsFragment(fields)),
		"detail": renderToString(t, ConnectionDetailPage(ConnectionFormView{
			ConnectionsBase: base, ConnectionID: 3, Name: xss, Plugin: xss, Fields: fields, CanManage: true, Error: xss,
			Health: ConnectionHealthView{Class: "x", Text: xss, CheckedAt: &now},
		})),
		"new": renderToString(t, NewConnectionPage(ConnectionFormView{ConnectionsBase: base, Name: xss, Plugins: []string{xss}, Plugin: xss, Fields: fields, CanManage: true, Error: xss})),
		"list": renderToString(t, ConnectionsListPage(ConnectionsListView{ConnectionsBase: base, CanManage: true,
			Connections: []ConnectionRowView{{ID: 1, Name: xss, Plugin: xss, Health: ConnectionHealthView{Text: xss}}}})),
		"locked": renderToString(t, ConnectionsListPage(ConnectionsListView{ConnectionsBase: base, Locked: true, Request: []FeatureOptionView{{Value: xss, Label: xss}}})),
		"choice": renderToString(t, fleetConnectionChoice([]ConnectionOptionView{{ID: 1, Name: xss, Plugin: xss}}, xss, map[string]string{"connection_id": xss})),
		"target": renderToString(t, fleetTarget(FleetTargetView{Name: xss, OnConnection: true, Health: &ConnectionHealthView{Text: xss}})),
	}
	for name, html := range pages {
		assert.NotContains(t, html, "<script>alert", name)
		assert.NotContains(t, html, "<img src=x", name)
	}
}
