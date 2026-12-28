//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/quota"
)

type storageHTTPResult struct {
	status int
	body   string
	err    error
}

func storageRequestStatus(method, target, apiKey, accessToken string, body []byte, ifMatch string) storageHTTPResult {
	return storageRequestStatusWithContentType(method, target, apiKey, accessToken, body, ifMatch, "application/json")
}

func storageRequestStatusWithContentType(method, target, apiKey, accessToken string, body []byte, ifMatch, contentType string) storageHTTPResult {
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return storageHTTPResult{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("X-Session-Token", accessToken)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return storageHTTPResult{err: err}
	}
	raw, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return storageHTTPResult{status: resp.StatusCode, err: readErr}
	}
	return storageHTTPResult{status: resp.StatusCode, body: string(raw), err: closeErr}
}

// savedVersion returns the version in the answer of a save.
func savedVersion(t *testing.T, r storageHTTPResult) int64 {
	t.Helper()
	var out struct {
		Version int64 `json:"version"`
	}
	require.NoError(t, json.Unmarshal([]byte(r.body), &out), r.body)
	return out.Version
}

func TestStoragePut_rejects_nonJSON_content_type(t *testing.T) {
	// Arrange
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-content-type")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	access := anonymousLogin(t, srv.URL, "storage-content-type")
	target := srv.URL + "/v1/storage/objects/text-plain"

	// Act
	result := storageRequestStatusWithContentType(http.MethodPut, target,
		"storage-content-type", access, []byte(`{"valid":true}`), "", "text/plain")

	// Assert
	require.NoError(t, result.err)
	assert.Equal(t, http.StatusUnsupportedMediaType, result.status, result.body)
	var count int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(), `
		SELECT count(*) FROM storage_objects
		WHERE tenant_id = $1 AND key = 'text-plain' AND deleted_at IS NULL`, tenantID).Scan(&count))
	assert.Zero(t, count)
}

func assertTenantStorageUsageMatches(t *testing.T, c *cluster, tenantID int64) int64 {
	t.Helper()
	var metered, actual int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(), `
		SELECT
			COALESCE((SELECT total_bytes FROM tenant_storage_usage WHERE tenant_id = $1), 0),
			COALESCE((SELECT sum(octet_length(value::text) + octet_length(key)) FROM storage_objects
			          WHERE tenant_id = $1 AND deleted_at IS NULL), 0)`, tenantID).Scan(&metered, &actual))
	assert.Equal(t, actual, metered)
	assert.GreaterOrEqual(t, metered, int64(0))
	return metered
}

func TestBranchFollowup_storage_counter_lifecycle_uses_canonical_bytes(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-lifecycle")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	access := anonymousLogin(t, srv.URL, "storage-lifecycle")
	target := srv.URL + "/v1/storage/objects/save"

	values := [][]byte{
		[]byte(`{"hp":100}`),
		[]byte(`{"blob":"0123456789abcdef0123456789abcdef"}`),
		[]byte(`null`),
		[]byte(`{"nested":{"emoji":"\ud83d\ude80","empty":[]},"text":"caf\u00e9"}`),
	}
	var prior int64
	for _, value := range values {
		result := storageRequestStatus(http.MethodPut, target, "storage-lifecycle", access, value, "")
		require.NoError(t, result.err)
		require.Equal(t, http.StatusOK, result.status, result.body)
		current := assertTenantStorageUsageMatches(t, c, tenantID)
		assert.NotEqual(t, prior, current)
		prior = current
	}

	deleted := storageRequestStatus(http.MethodDelete, target, "storage-lifecycle", access, nil, "")
	require.NoError(t, deleted.err)
	require.Equal(t, http.StatusNoContent, deleted.status, deleted.body)
	assert.Zero(t, assertTenantStorageUsageMatches(t, c, tenantID))

	deleted = storageRequestStatus(http.MethodDelete, target, "storage-lifecycle", access, nil, "")
	require.NoError(t, deleted.err)
	require.Equal(t, http.StatusNoContent, deleted.status, deleted.body)
	assert.Zero(t, assertTenantStorageUsageMatches(t, c, tenantID))
}

func TestBranchFollowup_storage_failed_writes_roll_back_object_and_counter(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-rollback")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	access := anonymousLogin(t, srv.URL, "storage-rollback")
	target := srv.URL + "/v1/storage/objects/save"

	created := storageRequestStatus(http.MethodPut, target, "storage-rollback", access, []byte(`{"v":1}`), "")
	require.NoError(t, created.err)
	require.Equal(t, http.StatusOK, created.status, created.body)
	firstVersion := savedVersion(t, created)
	baseline := assertTenantStorageUsageMatches(t, c, tenantID)

	invalid := storageRequestStatus(http.MethodPut, target, "storage-rollback", access, []byte(`{"v":`), "")
	require.NoError(t, invalid.err)
	assert.Equal(t, http.StatusBadRequest, invalid.status, invalid.body)
	assert.Equal(t, baseline, assertTenantStorageUsageMatches(t, c, tenantID))

	oversize := append([]byte(`{"blob":"`), bytes.Repeat([]byte{'x'}, 1048577)...)
	oversize = append(oversize, []byte(`"}`)...)
	tooLarge := storageRequestStatus(http.MethodPut, srv.URL+"/v1/storage/objects/too-large",
		"storage-rollback", access, oversize, "")
	require.NoError(t, tooLarge.err)
	assert.Equal(t, http.StatusRequestEntityTooLarge, tooLarge.status, tooLarge.body)
	assert.Equal(t, baseline, assertTenantStorageUsageMatches(t, c, tenantID))

	stale := storageRequestStatus(http.MethodPut, target, "storage-rollback", access, []byte(`{"v":2}`), "0")
	require.NoError(t, stale.err)
	assert.Equal(t, http.StatusPreconditionFailed, stale.status, stale.body)
	assert.Equal(t, baseline, assertTenantStorageUsageMatches(t, c, tenantID))

	_, err := c.bootstrapPool.Exec(context.Background(), `
		CREATE FUNCTION branch_followup_fail_storage_write() RETURNS trigger AS $$
		BEGIN
			IF NEW.key = 'db-failure' THEN
				RAISE EXCEPTION 'branch follow-up injected storage failure';
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER branch_followup_fail_storage_write
		BEFORE INSERT OR UPDATE ON storage_objects
		FOR EACH ROW EXECUTE FUNCTION branch_followup_fail_storage_write()`)
	require.NoError(t, err)
	dbFailure := storageRequestStatus(http.MethodPut, srv.URL+"/v1/storage/objects/db-failure",
		"storage-rollback", access, []byte(`{"v":3}`), "")
	require.NoError(t, dbFailure.err)
	assert.Equal(t, http.StatusInternalServerError, dbFailure.status, dbFailure.body)
	assert.Equal(t, baseline, assertTenantStorageUsageMatches(t, c, tenantID))

	conditional := storageRequestStatus(http.MethodPut, target, "storage-rollback", access, []byte(`{"v":4}`), strconv.FormatInt(firstVersion, 10))
	require.NoError(t, conditional.err)
	assert.Equal(t, http.StatusOK, conditional.status, conditional.body)
	assertTenantStorageUsageMatches(t, c, tenantID)

	var version int64
	var value string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(), `
		SELECT version, value::text FROM storage_objects
		WHERE tenant_id = $1 AND key = 'save' AND deleted_at IS NULL`, tenantID).Scan(&version, &value))
	assert.Greater(t, version, firstVersion)
	assert.JSONEq(t, `{"v":4}`, value)
}

// During an update, a server of the previous release also writes objects. It
// adds only the bytes of the values, before and after the first save of the new
// release.
func TestStorage_should_count_the_keys_that_a_server_of_the_old_release_wrote(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	access := anonymousLogin(t, srv.URL, "k")
	save := func(method, key string, body []byte, want int) {
		t.Helper()
		res := storageRequestStatus(method, srv.URL+"/v1/storage/objects/"+key, "k", access, body, "")
		require.NoError(t, res.err)
		require.Equal(t, want, res.status, res.body)
	}
	save(http.MethodPut, "one", []byte(`1`), http.StatusOK)
	save(http.MethodPut, "two", []byte(`2`), http.StatusOK)
	oldRelease := func(objects string, args ...any) {
		t.Helper()
		_, err := c.bootstrapPool.Exec(t.Context(), objects, args...)
		require.NoError(t, err)
		_, err = c.bootstrapPool.Exec(t.Context(), `
			UPDATE tenant_storage_usage SET updated_at = now(), total_bytes = total_bytes + $2 WHERE tenant_id = $1`, tenantID, 1)
		require.NoError(t, err)
	}
	const oldSave = `INSERT INTO storage_objects (tenant_id, project_id, owner_user_id, key, value, version)
		SELECT tenant_id, project_id, owner_user_id, $2, '4', 1 FROM storage_objects WHERE tenant_id = $1 AND key = 'two'`
	// The state before the update: the row has only the values.
	_, err := c.bootstrapPool.Exec(t.Context(), `DELETE FROM tenant_storage_usage WHERE tenant_id = $1`, tenantID)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(t.Context(), `INSERT INTO tenant_storage_usage (tenant_id, total_bytes) VALUES ($1, 2)`, tenantID)
	require.NoError(t, err)

	save(http.MethodDelete, "one", nil, http.StatusNoContent)
	save(http.MethodPut, "three", []byte(`3`), http.StatusOK)
	first := assertTenantStorageUsageMatches(t, c, tenantID)
	oldRelease(oldSave, tenantID, "written-by-the-old-release")
	save(http.MethodPut, "three", []byte(`33`), http.StatusOK)

	assert.Equal(t, int64(len("2")+len("two")+len("3")+len("three")), first)
	assertTenantStorageUsageMatches(t, c, tenantID)
}

func TestBranchFollowup_storage_boundary_recovery_isolation_and_opt_out(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-boundary")
	otherTenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-other")
	unenforcedTenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-unenforced")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	access := anonymousLogin(t, srv.URL, "storage-boundary")
	otherAccess := anonymousLogin(t, srv.URL, "storage-other")
	unenforcedAccess := anonymousLogin(t, srv.URL, "storage-unenforced")
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE tenants SET enforce_quotas = (id <> $2) WHERE id IN ($1, $2, $3)`,
		tenantID, unenforcedTenantID, otherTenantID)
	require.NoError(t, err)

	payload := []byte(`{"blob":"boundary"}`)
	var valueBytes int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT octet_length($1::jsonb::text)::bigint`, payload).Scan(&valueBytes))
	limit := quota.LimitsForClass(0).StorageBytes
	setUsage := func(id, total int64) {
		t.Helper()
		_, err := c.bootstrapPool.Exec(context.Background(), `
			INSERT INTO tenant_storage_usage (tenant_id, total_bytes)
			VALUES ($1, $2)
			ON CONFLICT (tenant_id) DO UPDATE SET total_bytes = EXCLUDED.total_bytes`, id, total)
		require.NoError(t, err)
	}
	usage := func(id int64) int64 {
		t.Helper()
		var total int64
		require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
			`SELECT total_bytes FROM tenant_storage_usage WHERE tenant_id = $1`, id).Scan(&total))
		return total
	}

	setUsage(tenantID, limit-valueBytes-int64(len("exact")))
	exactTarget := srv.URL + "/v1/storage/objects/exact"
	exact := storageRequestStatus(http.MethodPut, exactTarget, "storage-boundary", access, payload, "")
	require.NoError(t, exact.err)
	require.Equal(t, http.StatusOK, exact.status, exact.body)
	assert.Equal(t, limit, usage(tenantID))

	over := storageRequestStatus(http.MethodPut, srv.URL+"/v1/storage/objects/over",
		"storage-boundary", access, []byte(`0`), "")
	require.NoError(t, over.err)
	assert.Equal(t, http.StatusForbidden, over.status, over.body)
	assert.Equal(t, limit, usage(tenantID))

	get := storageRequestStatus(http.MethodGet, exactTarget, "storage-boundary", access, nil, "")
	require.NoError(t, get.err)
	assert.Equal(t, http.StatusOK, get.status, get.body)
	list := storageRequestStatus(http.MethodGet, srv.URL+"/v1/storage/objects",
		"storage-boundary", access, nil, "")
	require.NoError(t, list.err)
	assert.Equal(t, http.StatusOK, list.status, list.body)

	setUsage(tenantID, limit+100)
	growth := storageRequestStatus(http.MethodPut, exactTarget, "storage-boundary", access,
		[]byte(`{"blob":"boundary-growth"}`), "")
	require.NoError(t, growth.err)
	assert.Equal(t, http.StatusForbidden, growth.status, growth.body)
	shrunk := storageRequestStatus(http.MethodPut, exactTarget, "storage-boundary", access, []byte(`0`), "")
	require.NoError(t, shrunk.err)
	assert.Equal(t, http.StatusOK, shrunk.status, shrunk.body)
	assert.Less(t, usage(tenantID), limit+100)
	deleted := storageRequestStatus(http.MethodDelete, exactTarget, "storage-boundary", access, nil, "")
	require.NoError(t, deleted.err)
	assert.Equal(t, http.StatusNoContent, deleted.status, deleted.body)

	other := storageRequestStatus(http.MethodPut, srv.URL+"/v1/storage/objects/other",
		"storage-other", otherAccess, payload, "")
	require.NoError(t, other.err)
	assert.Equal(t, http.StatusOK, other.status, other.body)
	assert.Equal(t, valueBytes+int64(len("other")), usage(otherTenantID))

	setUsage(unenforcedTenantID, limit)
	optOut := storageRequestStatus(http.MethodPut, srv.URL+"/v1/storage/objects/opt-out",
		"storage-unenforced", unenforcedAccess, payload, "")
	require.NoError(t, optOut.err)
	assert.Equal(t, http.StatusOK, optOut.status, optOut.body)
	assert.Equal(t, limit+valueBytes+int64(len("opt-out")), usage(unenforcedTenantID))
}

func TestBranchFollowup_storage_quota_serializes_different_keys_tenant_wide(t *testing.T) {
	c := startCluster(t)
	tenantID, projectA := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-race-a")
	var projectB int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`INSERT INTO projects (tenant_id, name) VALUES ($1, 'storage-race-b') RETURNING id`, tenantID).Scan(&projectB))
	seedAPIKey(t, c.bootstrapPool, tenantID, &projectB, "storage-race-b", "publishable")

	srvA := newQuotaServerWithAllowAllLimiter(t, c)
	srvB := newQuotaServerWithAllowAllLimiter(t, c)
	accessA := anonymousLogin(t, srvA.URL, "storage-race-a")
	accessB := anonymousLogin(t, srvB.URL, "storage-race-b")
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE tenants SET enforce_quotas = true WHERE id = $1`, tenantID)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(context.Background(), `
		CREATE FUNCTION branch_followup_pause_storage_insert() RETURNS trigger AS $$
		BEGIN
			IF NEW.key LIKE 'race-%' THEN
				PERFORM pg_sleep(0.05);
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER branch_followup_pause_storage_insert
		BEFORE INSERT ON storage_objects
		FOR EACH ROW EXECUTE FUNCTION branch_followup_pause_storage_insert()`)
	require.NoError(t, err)

	payload := []byte(`{"blob":"0123456789abcdef"}`)
	var valueBytes int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT octet_length($1::jsonb::text)::bigint`, payload).Scan(&valueBytes))
	saveBytes := valueBytes + int64(len("race-a-00"))
	limit := quota.LimitsForClass(0).StorageBytes

	for iteration := 0; iteration < 50; iteration++ {
		_, err = c.bootstrapPool.Exec(context.Background(), `
			INSERT INTO tenant_storage_usage (tenant_id, total_bytes)
			VALUES ($1, $2)
			ON CONFLICT (tenant_id) DO UPDATE SET total_bytes = EXCLUDED.total_bytes`,
			tenantID, limit-saveBytes)
		require.NoError(t, err)

		paths := []string{
			fmt.Sprintf("%s/v1/storage/objects/race-a-%02d", srvA.URL, iteration),
			fmt.Sprintf("%s/v1/storage/objects/race-b-%02d", srvB.URL, iteration),
		}
		apiKeys := []string{"storage-race-a", "storage-race-b"}
		accessTokens := []string{accessA, accessB}
		results := make([]storageHTTPResult, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range results {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				results[i] = storageRequestStatus(http.MethodPut, paths[i], apiKeys[i], accessTokens[i], payload, "")
			}(i)
		}
		close(start)
		wg.Wait()

		statuses := []int{results[0].status, results[1].status}
		require.NoError(t, results[0].err)
		require.NoError(t, results[1].err)
		assert.ElementsMatch(t, []int{http.StatusOK, http.StatusForbidden}, statuses,
			"iteration %d: first=%q second=%q", iteration, results[0].body, results[1].body)

		var total int64
		require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
			`SELECT total_bytes FROM tenant_storage_usage WHERE tenant_id = $1`, tenantID).Scan(&total))
		assert.Equal(t, limit, total, "iteration %d", iteration)

		winner := 0
		if results[1].status == http.StatusOK {
			winner = 1
		}
		deleted := storageRequestStatus(http.MethodDelete, paths[winner], apiKeys[winner], accessTokens[winner], nil, "")
		require.NoError(t, deleted.err)
		require.Equal(t, http.StatusNoContent, deleted.status, deleted.body)
	}

	var liveObjects int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM storage_objects WHERE tenant_id = $1 AND deleted_at IS NULL`, tenantID).Scan(&liveObjects))
	assert.Zero(t, liveObjects)
	assert.NotEqual(t, projectA, projectB)
}

func tenantStorageWarningState(t *testing.T, c *cluster, tenantID int64) int16 {
	t.Helper()
	var threshold int16
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT last_notified_threshold FROM tenant_storage_usage WHERE tenant_id = $1`, tenantID).Scan(&threshold))
	return threshold
}

func setTenantStorageWarningUsage(t *testing.T, c *cluster, tenantID, total int64) {
	t.Helper()
	_, err := c.bootstrapPool.Exec(context.Background(), `
		INSERT INTO tenant_storage_usage (tenant_id, total_bytes, last_notified_threshold)
		VALUES ($1, $2, 0)
		ON CONFLICT (tenant_id) DO UPDATE SET total_bytes = EXCLUDED.total_bytes`, tenantID, total)
	require.NoError(t, err)
}

func TestBranchFollowup_storage_warning_transitions_recipients_and_deduplication(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-warning")
	otherTenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-warning-other")
	ownerID := seedControlPanelUser(t, c, "warning-owner@example.test", "correct-horse-battery-staple", false)
	adminID := seedControlPanelUser(t, c, "warning-admin@example.test", "correct-horse-battery-staple", false)
	memberID := seedControlPanelUser(t, c, "warning-member@example.test", "correct-horse-battery-staple", false)
	unverifiedID := seedControlPanelUser(t, c, "warning-unverified@example.test", "correct-horse-battery-staple", false)
	removedID := seedControlPanelUser(t, c, "warning-removed@example.test", "correct-horse-battery-staple", false)
	disabledID := seedControlPanelUser(t, c, "warning-disabled@example.test", "correct-horse-battery-staple", false)
	otherOwnerID := seedControlPanelUser(t, c, "warning-other@example.test", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, ownerID, tenantID, "owner")
	seedControlPanelMembership(t, c, adminID, tenantID, "admin")
	seedControlPanelMembership(t, c, memberID, tenantID, "member")
	seedControlPanelMembership(t, c, unverifiedID, tenantID, "admin")
	seedControlPanelMembership(t, c, removedID, tenantID, "admin")
	seedControlPanelMembership(t, c, disabledID, tenantID, "admin")
	seedControlPanelMembership(t, c, otherOwnerID, otherTenantID, "owner")
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE control_panel_users SET email_verified_at = NULL WHERE id = $1`, unverifiedID)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(context.Background(),
		`UPDATE control_panel_users SET disabled_at = now() WHERE id = $1`, disabledID)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(context.Background(),
		`DELETE FROM control_panel_memberships WHERE tenant_id = $1 AND control_panel_user_id = $2`, tenantID, removedID)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(context.Background(),
		`UPDATE tenants SET enforce_quotas = (id = $1) WHERE id IN ($1, $2)`, tenantID, otherTenantID)
	require.NoError(t, err)

	limit := quota.LimitsForClass(0).StorageBytes
	setTenantStorageWarningUsage(t, c, tenantID, limit*79/100)
	setTenantStorageWarningUsage(t, c, otherTenantID, limit)
	recorder := &mailer.Recorder{}
	worker := jobs.NewStorageWarnWorker(db.NewPool(c.appPool), recorder, "no-reply@example.test")
	run := func() {
		t.Helper()
		require.NoError(t, worker.Work(context.Background(), nil))
	}

	run()
	assert.Empty(t, recorder.Sent)
	assert.Zero(t, tenantStorageWarningState(t, c, tenantID))
	assert.Zero(t, tenantStorageWarningState(t, c, otherTenantID))

	setTenantStorageWarningUsage(t, c, tenantID, limit*80/100)
	run()
	require.Len(t, recorder.Sent, 1)
	assert.ElementsMatch(t, []string{"warning-owner@example.test", "warning-admin@example.test"}, recorder.Sent[0].To)
	assert.Contains(t, recorder.Sent[0].Subject, "80%")
	assert.Equal(t, int16(80), tenantStorageWarningState(t, c, tenantID))
	run()
	assert.Len(t, recorder.Sent, 1)

	setTenantStorageWarningUsage(t, c, tenantID, limit)
	run()
	require.Len(t, recorder.Sent, 2)
	assert.Contains(t, recorder.Sent[1].Subject, "limit reached")
	assert.Equal(t, int16(100), tenantStorageWarningState(t, c, tenantID))

	setTenantStorageWarningUsage(t, c, tenantID, limit*90/100)
	run()
	assert.Len(t, recorder.Sent, 2)
	assert.Equal(t, int16(80), tenantStorageWarningState(t, c, tenantID))
	setTenantStorageWarningUsage(t, c, tenantID, limit*79/100)
	run()
	assert.Len(t, recorder.Sent, 2)
	assert.Zero(t, tenantStorageWarningState(t, c, tenantID))
	setTenantStorageWarningUsage(t, c, tenantID, limit*80/100)
	run()
	assert.Len(t, recorder.Sent, 3)
	assert.Equal(t, int16(80), tenantStorageWarningState(t, c, tenantID))
}

type failOnceStorageMailer struct {
	calls int
	sent  []mailer.Message
}

func (m *failOnceStorageMailer) Send(_ context.Context, message mailer.Message) error {
	m.calls++
	if m.calls == 1 {
		return errors.New("injected mail failure")
	}
	m.sent = append(m.sent, message)
	return nil
}

func TestBranchFollowup_storage_warning_failed_delivery_is_retried(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-warning-retry")
	ownerID := seedControlPanelUser(t, c, "warning-retry@example.test", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, ownerID, tenantID, "owner")
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE tenants SET enforce_quotas = true WHERE id = $1`, tenantID)
	require.NoError(t, err)
	limit := quota.LimitsForClass(0).StorageBytes
	setTenantStorageWarningUsage(t, c, tenantID, limit*80/100)

	failing := &failOnceStorageMailer{}
	worker := jobs.NewStorageWarnWorker(db.NewPool(c.appPool), failing, "no-reply@example.test")
	require.NoError(t, worker.Work(context.Background(), nil))
	assert.Equal(t, 1, failing.calls)
	assert.Empty(t, failing.sent)
	assert.Zero(t, tenantStorageWarningState(t, c, tenantID))

	require.NoError(t, worker.Work(context.Background(), nil))
	assert.Equal(t, 2, failing.calls)
	require.Len(t, failing.sent, 1)
	assert.Equal(t, []string{"warning-retry@example.test"}, failing.sent[0].To)
	assert.Equal(t, int16(80), tenantStorageWarningState(t, c, tenantID))
}

// PostgreSQL rejects NUL in text, and an unmapped driver error becomes a 500.
// A key the caller controls must never reach the database unvalidated.
func TestStorageKey_rejects_control_characters_and_overlong_keys(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-key-validation")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	access := anonymousLogin(t, srv.URL, "storage-key-validation")

	cases := []struct {
		name string
		key  string
	}{
		{"percent encoded nul", "bad%00key"},
		{"encoded control char", "bad%01key"},
		{"overlong key", "k" + strings.Repeat("x", 400)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := srv.URL + "/v1/storage/objects/" + tc.key
			for _, method := range []string{http.MethodPut, http.MethodGet, http.MethodDelete} {
				var body []byte
				if method == http.MethodPut {
					body = []byte(`{"valid":true}`)
				}
				result := storageRequestStatus(method, target, "storage-key-validation", access, body, "")
				require.NoError(t, result.err)
				assert.Equal(t, http.StatusBadRequest, result.status,
					"%s should be a bounded validation error, got %d: %s", method, result.status, result.body)
			}
		})
	}
}

func TestStorageList_should_read_only_the_rows_of_the_page(t *testing.T) {
	c := startCluster(t)
	otherTenant, otherProject := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "list-other")
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "list")
	other := insertPlayer(t, c, otherTenant, otherProject, "other")
	playerID := insertPlayer(t, c, tenantID, projectID, "player")
	for _, owner := range [][]any{{otherTenant, otherProject, other}, {tenantID, projectID, playerID}} {
		_, err := c.bootstrapPool.Exec(context.Background(),
			`INSERT INTO storage_objects (tenant_id, project_id, owner_user_id, key, value)
			 SELECT $1, $2, $3, 'k' || n, '1' FROM generate_series(1, 5000) n`, owner...)
		require.NoError(t, err)
	}
	_, err := c.bootstrapPool.Exec(context.Background(), `ANALYZE storage_objects`)
	require.NoError(t, err)

	var read int64
	ctx := db.WithTenant(context.Background(), tenantID)
	require.NoError(t, db.NewPool(c.appPool).Q(ctx, func(tx pgx.Tx) error {
		page, err := sqlcgen.New(tx).ListStorageObjects(ctx, sqlcgen.ListStorageObjectsParams{
			ProjectID: projectID, OwnerUserID: playerID, RowLimit: 1,
		})
		if err != nil {
			return err
		}
		require.Len(t, page, 1)
		return tx.QueryRow(ctx, `SELECT coalesce(seq_tup_read, 0) + coalesce(idx_tup_fetch, 0)
			FROM pg_stat_xact_user_tables WHERE relname = 'storage_objects'`).Scan(&read)
	}))

	assert.LessOrEqual(t, read, int64(10))
}

func TestStorage_a_raised_tenant_limit_should_let_a_larger_save_in(t *testing.T) {
	c := startCluster(t)
	raised, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "raised")
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "default")
	_, err := c.bootstrapPool.Exec(context.Background(),
		`INSERT INTO storage_limits (tenant_id, max_value_bytes) VALUES ($1, 8192)`, raised)
	require.NoError(t, err)
	srv, _ := newFullStackServerWith(t, c, func(d *httpapi.Deps) {
		d.StorageMaxValueBytes = 1024
		d.StorageValueCeilingBytes = 4096
	})
	access := anonymousLogin(t, srv.URL, "raised")
	other := anonymousLogin(t, srv.URL, "default")
	var playerID int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT id FROM project_players WHERE tenant_id = $1`, raised).Scan(&playerID))
	playerURL := srv.URL + "/v1/storage/objects/large"
	serverURL := fmt.Sprintf("%s/v1/server/players/%d/storage/objects/large", srv.URL, playerID)

	tests := []struct {
		name               string
		url, bearer, token string
		size, want         int
	}{
		{"player_above_the_default", playerURL, "raised", access, 2048, http.StatusOK},
		{"server_above_the_default", serverURL, "raised", "", 2048, http.StatusOK},
		{"player_above_the_ceiling", playerURL, "raised", access, 6000, http.StatusRequestEntityTooLarge},
		{"server_above_the_ceiling", serverURL, "raised", "", 6000, http.StatusRequestEntityTooLarge},
		{"tenant_with_no_override", playerURL, "default", other, 2048, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			value := []byte(`"` + strings.Repeat("a", tc.size-2) + `"`)

			got := storageRequestStatus(http.MethodPut, tc.url, tc.bearer, tc.token, value, "")

			require.NoError(t, got.err)
			assert.Equal(t, tc.want, got.status, got.body)
		})
	}
}

func TestStoragePut_should_refuse_a_body_that_is_not_JSON(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)
	access := anonymousLogin(t, srv.URL, "k")

	got := storageRequestStatus(http.MethodPut, srv.URL+"/v1/storage/objects/bad", "k", access, []byte(`{"level":`), "")

	require.NoError(t, got.err)
	assert.Equal(t, http.StatusBadRequest, got.status, got.body)
}

// Postgres stores a number with all its digits: 1e1000 becomes 1001 bytes.
func TestStoragePut_should_count_all_digits_of_a_number(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServerWith(t, c, func(d *httpapi.Deps) { d.StorageMaxValueBytes = 4096 })
	access := anonymousLogin(t, srv.URL, "k")
	target := srv.URL + "/v1/storage/objects/numbers"

	tests := []struct {
		name, value string
		want        int
	}{
		{"above_the_limit", "[" + strings.Repeat("1e1000,", 9) + "1e1000]", http.StatusRequestEntityTooLarge},
		{"small_fractions_above_the_limit", "[" + strings.Repeat("1e-1000,", 9) + "1e-1000]", http.StatusRequestEntityTooLarge},
		{"below_the_limit", "[1e1000,1.5E+3,-2e-7]", http.StatusOK},
		{"text_is_not_a_number", `{"note":"1e99999 \"1e99999"}`, http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := storageRequestStatus(http.MethodPut, target, "k", access, []byte(tc.value), "")

			require.NoError(t, got.err)
			assert.Equal(t, tc.want, got.status, got.body)
		})
	}
}

func TestStoragePut_should_refuse_a_number_that_postgres_cannot_store(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)
	access := anonymousLogin(t, srv.URL, "k")

	got := storageRequestStatus(http.MethodPut, srv.URL+"/v1/storage/objects/n", "k", access, []byte(`[1e200000]`), "")

	require.NoError(t, got.err)
	assert.Equal(t, http.StatusBadRequest, got.status, got.body)
}

// The limit is the exact size that Postgres stores, so a save at the limit
// passes and a save one byte above it does not. Each number is longer in
// Postgres than in the request, because the request body has the same limit.
func TestStoragePut_should_accept_a_number_whose_stored_size_is_the_limit(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	numbers := []string{"1e10", "1E+20", "-1e30", "2.5e-9", "-2.50e-9", "1.5e12", "0.00e-9", "0.001e12", "10.010e-7", "123.456e10"}
	for _, number := range numbers {
		t.Run(number, func(t *testing.T) {
			var stored int64
			require.NoError(t, c.bootstrapPool.QueryRow(t.Context(),
				`SELECT octet_length($1::text::jsonb::text)`, number).Scan(&stored))
			statuses := make([]int, 0, 2)
			for _, limit := range []int64{stored + 2, stored + 1} {
				srv, _ := newFullStackServerWith(t, c, func(d *httpapi.Deps) { d.StorageMaxValueBytes = limit })
				access := anonymousLogin(t, srv.URL, "k")
				value := "[" + number + "]"
				got := storageRequestStatus(http.MethodPut, srv.URL+"/v1/storage/objects/n", "k", access, []byte(value), "")
				require.NoError(t, got.err)
				statuses = append(statuses, got.status)
			}

			assert.Equal(t, []int{http.StatusOK, http.StatusRequestEntityTooLarge}, statuses)
		})
	}
}
