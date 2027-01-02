//go:build integration

// e2e:bucket b

package controlpanel_test

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// failingStopPlugin is a platform default backend whose stop reaches the
// plugin and fails each time.
type failingStopPlugin struct{ panelPlugin }

func (failingStopPlugin) Deallocate(context.Context, *fleet.Connection, fleet.AllocationID, string) error {
	return fleet.ErrConnectionUnreachable
}

// postTwice sends two releases of the same row at once and returns their
// statuses.
func (w *releaseWorld) postTwice(t *testing.T, c *http.Client, csrf string, id int64) []int {
	t.Helper()
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := c.PostForm(w.url(idString(w.tenantA), idString(id)), url.Values{"_csrf": {csrf}})
			if err == nil {
				codes[i] = resp.StatusCode
				_ = resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	return codes
}

// The tenant of the URL decides which rows the release can read: an
// allocation of tenant B under the URL of tenant A, or under a tenant that
// does not exist, is not found and stays live.
func TestOperatorRelease_should_answer_404_for_an_allocation_of_another_tenant_in_the_url(t *testing.T) {
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	b1 := w.row(t, w.tenantB, w.b1, "plugin:gone", 0)
	c, csrf, _ := w.admin(t)
	cases := map[string]string{"tenant A": idString(w.tenantA), "missing tenant": "999999"}

	for name, tenant := range cases {
		t.Run(name, func(t *testing.T) {
			// Act
			resp, _ := tfPostForm(t, c, w.url(tenant, idString(b1)), url.Values{"_csrf": {csrf}})

			// Assert
			assert.Equal(t, []any{http.StatusNotFound, "ready false", 0}, []any{resp.StatusCode, w.state(t, b1), w.audits(t)})
		})
	}
}

// An id in the URL that is not a valid id is a client error and releases
// nothing.
func TestOperatorRelease_should_refuse_a_bad_id_in_the_url(t *testing.T) {
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	a1 := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	c, csrf, _ := w.admin(t)
	var bad []string

	// Act
	for _, p := range [][2]string{
		{"0", idString(a1)}, {"-1", idString(a1)}, {"abc", idString(a1)}, {"99999999999999999999", idString(a1)},
		{idString(w.tenantA), "0"}, {idString(w.tenantA), "-5"}, {idString(w.tenantA), "1.5"}, {idString(w.tenantA), "9223372036854775807"},
		{idString(w.tenantA), "99999999999999999999"},
	} {
		resp, _ := tfPostForm(t, c, w.url(p[0], p[1]), url.Values{"_csrf": {csrf}})
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
			bad = append(bad, p[0]+"/"+p[1]+": "+idString(int64(resp.StatusCode)))
		}
	}

	// Assert
	assert.Equal(t, []any{[]string(nil), "ready false"}, []any{bad, w.state(t, a1)})
}

// The list takes the tenants in turn, says when it is cut, and a row that
// the list leaves out can still be released by its URL.
func TestOperatorReleasePage_should_take_the_tenants_in_turn_and_say_the_list_is_cut(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 2})
	a1 := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	a2 := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	b1 := w.row(t, w.tenantB, w.b1, "plugin:gone", 0)
	c, csrf, _ := w.admin(t)
	shown := func(body string, id int64) bool { return strings.Contains(body, "/allocations/"+idString(id)+`"`) }

	// Act
	_, body := tfGet(t, c, w.srv.URL+releasePagePath)
	hidden, _ := tfPostForm(t, c, w.url(idString(w.tenantA), idString(a2)), url.Values{"_csrf": {csrf}})

	// Assert
	assert.Equal(t,
		[]any{true, true, false, true, http.StatusSeeOther, "shutdown true"},
		[]any{shown(body, a1), shown(body, b1), shown(body, a2), strings.Contains(body, "More servers wait than this list shows."),
			hidden.StatusCode, w.state(t, a2)})
}

// The page shows the count of failed stops of each row.
func TestOperatorReleasePage_should_show_the_count_of_failed_stops(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 2, CandidatesMax: 1000})
	w.row(t, w.tenantA, w.a1, "plugin:demo", 7)
	c, _, _ := w.admin(t)

	// Act
	_, body := tfGet(t, c, w.srv.URL+releasePagePath)

	// Assert
	assert.Equal(t, []bool{true, true}, []bool{strings.Contains(body, "Failed stops"), strings.Contains(body, "<td>7</td>")})
}

// A GET of the release URL releases nothing.
func TestOperatorRelease_should_refuse_a_get(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	a1 := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	c, _, _ := w.admin(t)

	// Act
	resp, _ := tfGet(t, c, w.url(idString(w.tenantA), idString(a1)))

	// Assert
	assert.Equal(t, []any{http.StatusMethodNotAllowed, "ready false"}, []any{resp.StatusCode, w.state(t, a1)})
}

// The CSRF token of another session is refused.
func TestOperatorRelease_should_refuse_the_csrf_token_of_another_session(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	a1 := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	c, _, _ := w.admin(t)
	_, otherCSRF, _ := w.namedAdmin(t, "padmin2@example.com")

	// Act
	resp, _ := tfPostForm(t, c, w.url(idString(w.tenantA), idString(a1)), url.Values{"_csrf": {otherCSRF}})

	// Assert
	assert.Equal(t, []any{http.StatusForbidden, "ready false"}, []any{resp.StatusCode, w.state(t, a1)})
}

// An admin who is disabled or no longer a platform admin cannot release
// with a session that was live before the change.
func TestOperatorRelease_should_refuse_a_live_session_after_the_admin_changes(t *testing.T) {
	cases := map[string]struct {
		change   string
		status   int
		location string
	}{
		"disabled": {`UPDATE control_panel_users SET disabled_at = now() WHERE id = $1`, http.StatusSeeOther, pathControlPanel + "/login"},
		"demoted":  {`UPDATE control_panel_users SET is_platform_admin = false WHERE id = $1`, http.StatusForbidden, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
			a1 := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
			c, csrf, id := w.namedAdmin(t, "padmin@example.com")
			_, err := w.raw.Exec(context.Background(), tc.change, id)
			require.NoError(t, err)

			// Act
			resp, _ := tfPostForm(t, c, w.url(idString(w.tenantA), idString(a1)), url.Values{"_csrf": {csrf}})

			// Assert
			assert.Equal(t, []any{tc.status, tc.location, "ready false", 0},
				[]any{resp.StatusCode, resp.Header.Get("Location"), w.state(t, a1), w.audits(t)})
		})
	}
}

// Two releases of one row at once: one release and one audit row; the
// other finds the row ended (404).
func TestOperatorRelease_should_release_once_for_two_releases_at_once(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	id := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	c, csrf, _ := w.admin(t)

	// Act
	codes := w.postTwice(t, c, csrf, id)

	// Assert
	assert.Equal(t, []any{[]int{http.StatusSeeOther, http.StatusNotFound}, 1, "shutdown true"},
		[]any{sorted(codes), w.audits(t), w.state(t, id)})
}

// Two releases at once of a row at the count, whose normal stop works: one
// normal stop; the other finds the row ended (404), never a second "stopped
// normally".
func TestOperatorRelease_should_stop_once_for_two_releases_at_the_count(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 2, CandidatesMax: 1000})
	id := w.row(t, w.tenantA, w.a1, "plugin:demo", 2)
	c, csrf, _ := w.admin(t)

	// Act
	codes := w.postTwice(t, c, csrf, id)

	// Assert
	assert.Equal(t, []any{[]int{http.StatusSeeOther, http.StatusNotFound}, false},
		[]any{sorted(codes), strings.HasPrefix(w.state(t, id), "ready")})
}

// A platform default row at the count whose stop reaches the plugin and
// fails: two releases at once give one release and one audit row; the other
// finds the row ended (404).
func TestOperatorRelease_should_release_once_a_failing_row_at_the_count_for_two_releases_at_once(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, failingStopPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 2, CandidatesMax: 1000})
	id := w.row(t, w.tenantA, w.a1, "plugin:demo", 2)
	c, csrf, _ := w.admin(t)

	// Act
	codes := w.postTwice(t, c, csrf, id)

	// Assert
	assert.Equal(t, []any{[]int{http.StatusSeeOther, http.StatusNotFound}, 1, "shutdown true"},
		[]any{sorted(codes), w.audits(t), w.state(t, id)})
}

// sorted returns a sorted copy of codes.
func sorted(codes []int) []int {
	out := slices.Clone(codes)
	slices.Sort(out)
	return out
}

// Below the count of failed stops, a row whose stops fail is refused, runs
// no stop and stays.
func TestOperatorRelease_should_refuse_a_failing_row_below_the_count(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, failingStopPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 2, CandidatesMax: 1000})
	below := w.row(t, w.tenantA, w.a1, "plugin:demo", 1)
	c, csrf, _ := w.admin(t)

	// Act
	resp, body := tfPostForm(t, c, w.url(idString(w.tenantA), idString(below)), url.Values{"_csrf": {csrf}})

	// Assert
	assert.Equal(t,
		[]any{http.StatusConflict, true, "ready false", 0},
		[]any{resp.StatusCode, strings.Contains(body, releaseText(fleet.ErrHostCanStop)), w.state(t, below), w.audits(t)})
}
