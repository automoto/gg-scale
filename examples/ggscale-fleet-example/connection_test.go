package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

const exampleMarker = "tok-EXAMPLEMARKER-3be8"

func exampleConnection(apiURL string) *fleet.Connection {
	return &fleet.Connection{
		ID: 9, Version: 3, TenantID: 1, ProjectID: 2,
		Settings: map[string]string{"api_url": apiURL},
		Secrets:  fleet.Secrets{"token": exampleMarker},
	}
}

func readCallLog(t *testing.T, path string) ([]callRecord, string) {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G304 -- test temp file
	require.NoError(t, err)
	var out []callRecord
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		var r callRecord
		require.NoError(t, json.Unmarshal(sc.Bytes(), &r))
		out = append(out, r)
	}
	return out, string(raw)
}

func TestExampleBackend_should_ask_for_one_url_and_one_secret(t *testing.T) {
	got := newNoopBackend("").Fields()

	assert.Equal(t, []fleet.ConnectionField{
		{Key: "api_url", Label: "API URL", Help: "The https address of the backend.", Type: fleet.FieldURL, Required: true, LockedWhileActive: true},
		{Key: "token", Label: "Token", Help: "The token of the backend.", Type: fleet.FieldSecret, Required: true},
	}, got)
}

func TestExampleBackend_should_record_the_connection_of_each_call_without_the_secret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calls.jsonl")
	b := newNoopBackend(path)
	conn := exampleConnection("https://203.0.113.10")
	ctx := context.Background()

	_, _ = b.Allocate(ctx, conn, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})
	_ = b.Deallocate(ctx, nil, 1, "ref")
	_ = b.ForgetConnection(ctx, 9)

	records, raw := readCallLog(t, path)
	assert.Equal(t, []any{
		[]callRecord{
			{Call: "allocate", ConnectionID: 9, ConnectionVersion: 3},
			{Call: "deallocate"},
			{Call: "forget", ConnectionID: 9},
		},
		false,
	}, []any{records, strings.Contains(raw, exampleMarker)})
}

func TestExampleBackend_should_report_a_secret_in_its_environment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calls.jsonl")
	t.Setenv("GGSCALE_EXAMPLE_LEAK", exampleMarker)
	b := newNoopBackend(path)

	_ = b.HealthCheck(context.Background(), exampleConnection("https://203.0.113.10"))

	records, _ := readCallLog(t, path)
	assert.True(t, records[0].SecretInEnv)
}

func TestExampleBackend_should_fail_a_connection_call_with_the_class_of_the_url(t *testing.T) {
	for class, want := range failClasses {
		t.Run(class, func(t *testing.T) {
			b := newNoopBackend("")

			_, err := b.Allocate(context.Background(), exampleConnection("https://203.0.113.10/fail/"+class), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

			assert.ErrorIs(t, err, want)
		})
	}
}

func TestExampleBackend_should_fail_with_its_own_text_for_another_fail_path(t *testing.T) {
	b := newNoopBackend("")

	err := b.HealthCheck(context.Background(), exampleConnection("https://203.0.113.10/fail/echo"))

	var ce *fleet.ConnectionError
	assert.Equal(t, []bool{true, false}, []bool{err != nil, errors.As(err, &ce)})
}

func TestExampleBackend_should_serve_a_connection_whose_url_does_not_fail(t *testing.T) {
	b := newNoopBackend("")

	_, err := b.Allocate(context.Background(), exampleConnection("https://203.0.113.10"), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.NoError(t, err)
}

func TestExampleBackend_test_should_check_that_the_token_is_set(t *testing.T) {
	b := newNoopBackend("")
	withToken := exampleConnection("https://203.0.113.10")
	noToken := exampleConnection("https://203.0.113.10")
	noToken.Secrets = fleet.Secrets{}

	good, err1 := b.TestConnection(context.Background(), withToken)
	bad, err2 := b.TestConnection(context.Background(), noToken)

	require.NoError(t, errors.Join(err1, err2))
	assert.Equal(t, []fleet.TestResult{{Reachable: true, CredentialsOK: true}, {Reachable: true}}, []fleet.TestResult{good, bad})
}

func TestProtocolVersions_should_offer_version_1_only_when_asked(t *testing.T) {
	cases := map[string][]int{"1": {1}, "": nil, "2": nil}
	for value, want := range cases {
		t.Run(value, func(t *testing.T) {
			got := protocolVersions(func(string) string { return value })

			assert.Equal(t, want, got)
		})
	}
}
