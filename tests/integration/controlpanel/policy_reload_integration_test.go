//go:build integration

// e2e:bucket a

package controlpanel_test

// One role load whose database connection gives no answer.

import (
	"context"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/rbac"
)

// loadStall stops the first role load after arm, as a connection does whose
// other end is gone. It ends with the context of the query, as pgx does.
type loadStall struct {
	armed   atomic.Bool
	reached chan struct{}
	release chan struct{}
}

func (g *loadStall) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "FROM casbin_rule") || !g.armed.CompareAndSwap(true, false) {
		return ctx
	}
	close(g.reached)
	select {
	case <-g.release:
	case <-ctx.Done():
	case <-time.After(60 * time.Second):
	}
	return ctx
}

func (g *loadStall) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// removeWithStall removes a member while an older role load does or does
// not stall. limit is longer than the request deadline of the server (15 s).
func removeWithStall(t *testing.T, stall bool) (answered, allowed bool) {
	t.Helper()
	const limit = 18 * time.Second
	gate := &loadStall{reached: make(chan struct{}), release: make(chan struct{})}
	p := newPanel(t, panelPool{tracer: gate}, nil)
	t.Cleanup(func() { close(gate.release) })
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	if stall {
		gate.armed.Store(true)
		go func() { _ = p.authz.ReloadPolicy() }()
		waitFor(t, gate.reached, "the timed reload has no answer")
	}

	done := postAsync(t, a.client, removeMemberURL(p.srv.URL, p.tenantID, b.membershipID), url.Values{"_csrf": {a.csrf}}, false)
	select {
	case <-done:
		answered = true
	case <-time.After(limit):
	}
	allowed, err := p.authz.CanControlPanel(b.userID, p.tenantID, rbac.ObjectProject, rbac.ActionManage)
	assert.NoError(t, err)
	return answered, allowed
}

func TestPolicy_should_drop_a_removed_role_when_an_older_role_load_has_no_answer(t *testing.T) {
	answered, allowed := removeWithStall(t, true)

	assert.Equal(t, []bool{true, false}, []bool{answered, allowed}, "[the remove is answered, the removed role still works]")
}

func TestPolicy_control_should_drop_a_removed_role_when_each_role_load_answers(t *testing.T) {
	answered, allowed := removeWithStall(t, false)

	assert.Equal(t, []bool{true, false}, []bool{answered, allowed}, "[the remove is answered, the removed role still works]")
}
