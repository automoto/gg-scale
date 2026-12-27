package matchmaker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/matchmaker/query"
)

// countedExpr counts the evaluations of a query.
type countedExpr struct {
	query.Expr
	evals *int
}

func (e countedExpr) Eval(p query.Props) bool {
	*e.evals++
	return e.Expr.Eval(p)
}

// lateRefusals returns tickets that never form a group: at most 32 parts fit
// together, and each ticket needs one more. Each query is near the longest and
// refuses only at its first term.
func lateRefusals(t *testing.T, n, minCount, maxCount int) ([]*Ticket, groupConfig, *int) {
	t.Helper()
	evals := new(int)
	cfg := groupConfig{relaxAfter: 30 * time.Second, queries: map[int64]query.Expr{}}
	tickets := make([]*Ticket, 0, n)
	for id := int64(1); id <= int64(n); id++ {
		part := fmt.Sprintf("p%d", id%int64(minCount-1))
		ticket := gt(id, 50*time.Second, "", minCount, maxCount, 1, true)
		ticket.StringProperties = map[string]string{"part": part}
		ticket.Query = "NOT part:" + part + strings.Repeat(" AND NOT a=1", 41)
		expr, err := query.Parse(ticket.Query)
		require.NoError(t, err)
		cfg.queries[id] = countedExpr{expr, evals}
		tickets = append(tickets, ticket)
	}
	return tickets, cfg, evals
}

func TestFormGroups_should_limit_the_query_checks_of_one_pass(t *testing.T) {
	for name, c := range map[string]struct{ minCount, maxCount int }{
		"games of up to a hundred": {33, 100},
		"games of eight":           {8, 8},
	} {
		t.Run(name, func(t *testing.T) {
			tickets, cfg, evals := lateRefusals(t, 256, c.minCount, c.maxCount)

			formGroups(tickets, testNow, cfg)

			assert.Less(t, *evals, 1000000)
		})
	}
}

func TestFormGroups_should_stop_when_the_server_stops(t *testing.T) {
	tickets, cfg, evals := lateRefusals(t, 256, 33, 100)
	ctx, stop := context.WithCancel(context.Background())
	stop()
	cfg.stopped = ctx.Err

	formGroups(tickets, testNow, cfg)

	assert.Less(t, *evals, 1000)
}

// Without a part for each seed, the old tickets use the limit of the whole pass.
func TestFormGroups_should_match_the_tickets_behind_old_ones_that_cost_much(t *testing.T) {
	tickets, cfg, _ := lateRefusals(t, 200, 42, 100)
	for id := int64(101); id <= 120; id++ {
		tickets = append(tickets, gt(id, 40*time.Second, "", 10, 10, 1, true))
	}

	groups := formGroups(tickets, testNow, cfg)

	assert.Len(t, groups, 2)
}

// The claims of one event share the limit. A claim with too few tickets for a
// full game must leave the work for the next one.
func TestFormGroups_should_fill_a_large_game_in_a_later_claim(t *testing.T) {
	cfg := groupConfig{relaxAfter: 30 * time.Second, queries: map[int64]query.Expr{}, work: newGroupWork()}
	tickets := make([]*Ticket, 0, 256)
	for id := int64(1); id <= 256; id++ {
		ticket := gt(id, 5*time.Second, "", 2, 200, 1, true)
		ticket.Query = "NOT a=1" + strings.Repeat(" AND NOT a=1", 20)
		expr, err := query.Parse(ticket.Query)
		require.NoError(t, err)
		cfg.queries[id] = expr
		tickets = append(tickets, ticket)
	}
	require.Empty(t, formGroups(tickets[:128], testNow, cfg))

	groups := formGroups(tickets, testNow, cfg)

	require.Len(t, groups, 1)
	assert.Len(t, groups[0], 200)
}
