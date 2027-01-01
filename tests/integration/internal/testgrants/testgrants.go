// Package testgrants has a grant reader for integration tests that are not
// about grants. A fleet manager with no grant reader refuses every backend
// that needs a grant, so such tests give it this one.
package testgrants

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/rbac"
)

// Allow reports every feature as granted.
type Allow struct{}

// FeatureEnabled reports true.
func (Allow) FeatureEnabled(context.Context, int64, int64, rbac.Feature) (bool, error) {
	return true, nil
}

// FeatureGrantedTx reports true.
func (Allow) FeatureGrantedTx(context.Context, pgx.Tx, int64, int64, rbac.Feature) (bool, error) {
	return true, nil
}
