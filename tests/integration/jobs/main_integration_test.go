//go:build integration

package jobs_test

import (
	"os"
	"testing"

	"github.com/automoto/gg-scale/tests/integration/internal/pgtemplate"
)

// jobsPostgres is the one Postgres server of the package. Each test gets its
// own copy of the migrated template database.
var jobsPostgres = pgtemplate.New("ggscale_jobs")

func TestMain(m *testing.M) {
	code := m.Run()
	jobsPostgres.Close()
	os.Exit(code)
}
