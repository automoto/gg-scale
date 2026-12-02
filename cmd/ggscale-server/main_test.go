package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/automoto/gg-scale/internal/config"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/relaynode"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMigrateArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    migrateCmd
		wantErr bool
	}{
		{"version", []string{"version"}, migrateCmd{action: "version"}, false},
		{"force with version", []string{"force", "7"}, migrateCmd{action: "force", version: 7}, false},
		{"force version zero", []string{"force", "0"}, migrateCmd{action: "force", version: 0}, false},
		{"no args", nil, migrateCmd{}, true},
		{"unknown subcommand", []string{"bogus"}, migrateCmd{}, true},
		{"force without version", []string{"force"}, migrateCmd{}, true},
		{"force non-numeric", []string{"force", "abc"}, migrateCmd{}, true},
		{"force negative", []string{"force", "-1"}, migrateCmd{}, true},
		{"force extra args", []string{"force", "7", "8"}, migrateCmd{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseMigrateArgs(tt.args)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMigrationURLUsesElevatedCredentialWhenConfigured(t *testing.T) {
	tests := []struct {
		name        string
		databaseURL string
		migrateURL  string
		want        string
	}{
		{
			name:        "development fallback",
			databaseURL: "postgres://app@db/ggscale",
			want:        "postgres://app@db/ggscale",
		},
		{
			name:        "separate migration credential",
			databaseURL: "postgres://app@db/ggscale",
			migrateURL:  "postgres://owner@db/ggscale",
			want:        "postgres://owner@db/ggscale",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				DatabaseURL:  tt.databaseURL,
				DBMigrateURL: tt.migrateURL,
			}

			assert.Equal(t, tt.want, migrationURL(cfg))
		})
	}
}

func TestServer_listens_and_responds_to_v1_healthz(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := &http.Server{
		Handler:           httpapi.NewRouter(httpapi.Deps{Version: "v1", Commit: "test"}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	url := "http://" + ln.Addr().String() + "/v1/healthz"
	resp, err := http.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"status":"ok"`)
}

func TestEmbeddedRelayNode_should_advertise_the_udp_listener_without_a_region(t *testing.T) {
	n := embeddedRelayNode(nil, "203.0.113.10", 3478)

	assert.Equal(t, relaynode.Node{TURNURLs: []string{"turn:203.0.113.10:3478?transport=udp"}}, *n)
}

func TestEmbeddedRelayNode_should_advertise_the_configured_urls(t *testing.T) {
	urls := []string{"turn:relay.example.com:3479?transport=udp"}

	n := embeddedRelayNode(urls, "203.0.113.10", 3478)

	assert.Equal(t, urls, n.TURNURLs)
}

func TestRelayDrainNotice_should_build_the_relay_draining_message(t *testing.T) {
	n := relaynode.Node{ID: 7, TURNURLs: []string{"turn:relay-1.example.com:3478?transport=udp"}}
	moveBy := time.Date(2026, 12, 1, 5, 10, 0, 0, time.FixedZone("EST", -5*3600))

	msg, err := relayDrainNotice(n, moveBy)

	require.NoError(t, err)
	raw, err := json.Marshal(msg)
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"relay.draining","payload":{"turn_urls":["turn:relay-1.example.com:3478?transport=udp"],"move_by":"2026-12-01T10:10:00Z"}}`, string(raw))
}
