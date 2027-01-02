//go:build integration

package managementapi_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/secretseal"
)

func fleetDataCipher(t *testing.T) *secretseal.Cipher {
	t.Helper()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	c, err := secretseal.NewDataCipher(key)
	require.NoError(t, err)
	return c
}

// pluginSpy is a plugin backend that keeps the config of each allocation.
type pluginSpy struct {
	fakeBackend
	got *[]map[string]string
}

func (pluginSpy) Name() string { return "plugin:demo" }

func (b pluginSpy) Allocate(ctx context.Context, conn *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	*b.got = append(*b.got, req.Config)
	return b.fakeBackend.Allocate(ctx, conn, req)
}

// openForRow opens a stored config value as sealed for the given row data,
// apart from the code of the store.
func openForRow(t *testing.T, c *secretseal.Cipher, projectID, fleetID int64, key, stored string) (string, error) {
	t.Helper()
	encoded, found := strings.CutPrefix(stored, "ggseal2:")
	require.True(t, found, "the value is not in the data format")
	frame, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	ad := secretseal.RowAD("fleets.config", strconv.FormatInt(projectID, 10), strconv.FormatInt(fleetID, 10), key)
	plain, err := c.OpenRow(frame, ad)
	return string(plain), err
}

func (f *fixture) storedToken(fleetID int64) string {
	f.t.Helper()
	var cfg map[string]string
	require.NoError(f.t, json.Unmarshal([]byte(f.fleetConfigColumn(fleetID)), &cfg))
	return cfg["api_token"]
}

// Two fleets of one project have the same config key. The stored value of
// fleet a, copied into fleet b by SQL, does not open there: the API shows no
// value, a rename that keeps the config is refused, an allocation is refused
// and the plugin gets nothing. Fleet a still allocates with its own value.
func TestFleetWrite_should_not_open_a_value_copied_from_another_fleet_of_the_project(t *testing.T) {
	// Arrange
	var got []map[string]string
	f := newFleetFixtureWithCipher(t, fleetDataCipher(t), pluginSpy{got: &got})
	tok := f.scopedToken(managementtoken.ScopeFleetRead, managementtoken.ScopeFleetWrite, managementtoken.ScopeAllocationsWrite)
	a := f.do(tok, http.MethodPost, fleetsPath, `{"name":"a","backend":"plugin:demo","config":{"api_token":"tok-OF-FLEET-A"}}`)
	b := f.do(tok, http.MethodPost, fleetsPath, `{"name":"b","backend":"plugin:demo","config":{"api_token":"tok-OF-FLEET-B"}}`)
	require.Equal(t, []int{200, 200}, []int{a.status, b.status}, a.raw+b.raw)
	idA, idB := int64(a.body["id"].(float64)), int64(b.body["id"].(float64))
	f.exec(`UPDATE fleets SET config = (SELECT config FROM fleets WHERE id = $1) WHERE id = $2`, idA, idB)

	// Act
	read := f.do(tok, http.MethodGet, fleetsPath+"/"+id(idB), "")
	rename := f.do(tok, http.MethodPut, fleetsPath+"/"+id(idB), `{"name":"b2"}`)
	allocB := f.do(tok, http.MethodPost, allocationsPath, `{"fleet":"b","region":"eu"}`)
	pluginCallsForB := len(got)
	allocA := f.do(tok, http.MethodPost, allocationsPath, `{"fleet":"a","region":"eu"}`)

	// Assert
	require.Len(t, got, pluginCallsForB+1)
	assert.Equal(t,
		[]any{200, false, 422, true, 422, 0, 200, "tok-OF-FLEET-A"},
		[]any{
			read.status, strings.Contains(read.raw, "tok-OF-FLEET-A"),
			rename.status, strings.Contains(rename.detail(), "cannot be opened"),
			allocB.status, pluginCallsForB,
			allocA.status, got[pluginCallsForB]["api_token"],
		},
		read.raw+rename.raw+allocB.raw+allocA.raw)
}

// The values of a new fleet are sealed for the id of its row. A create that
// fails after the seal (a name that is taken) leaves no row.
func TestFleetWrite_should_seal_the_values_of_a_new_fleet_for_its_own_row(t *testing.T) {
	// Arrange
	c := fleetDataCipher(t)
	f := newFleetFixtureWithCipher(t, c, fakeBackend{})
	tok := f.scopedToken(managementtoken.ScopeFleetWrite)
	body := `{"name":"p","backend":"plugin:demo","config":{"api_token":"` + fleetSealMarker + `"}}`

	// Act
	created := f.do(tok, http.MethodPost, fleetsPath, body)
	again := f.do(tok, http.MethodPost, fleetsPath, body)

	// Assert
	rowID := f.scalar(`SELECT id FROM fleets WHERE name = 'p'`)
	opened, err := openForRow(t, c, f.projectA, rowID, "api_token", f.storedToken(rowID))
	require.NoError(t, err)
	assert.Equal(t,
		[]any{200, http.StatusConflict, fleetSealMarker, 1},
		[]any{created.status, again.status, opened, f.count(`SELECT count(*) FROM fleets`)},
		created.raw+again.raw)
}
