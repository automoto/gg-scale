package matchmaker

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/matchmaker/query"
)

func entryTicket(t *Ticket, entry int64) *Ticket {
	t.EntryID = entry
	return t
}

func fourPlayerTicket(id int64, age time.Duration) *Ticket { return gt(id, age, "", 4, 4, 1, true) }

func TestFormGroups_should_not_let_one_older_ticket_block_the_others(t *testing.T) {
	quartet := []*Ticket{
		fourPlayerTicket(2, 40*time.Second), fourPlayerTicket(3, 39*time.Second),
		fourPlayerTicket(4, 38*time.Second), fourPlayerTicket(5, 37*time.Second),
	}
	twoPairs := []*Ticket{
		entryTicket(fourPlayerTicket(2, 40*time.Second), 20), entryTicket(fourPlayerTicket(3, 40*time.Second), 20),
		entryTicket(fourPlayerTicket(4, 35*time.Second), 30), entryTicket(fourPlayerTicket(5, 35*time.Second), 30),
	}
	for name, tc := range map[string]struct {
		older *Ticket
		rest  []*Ticket
	}{
		"ticket for a game of two":            {gt(1, 50*time.Second, "", 2, 2, 1, true), quartet},
		"ticket for games of three or six":    {gt(1, 50*time.Second, "", 1, 6, 3, true), quartet},
		"single player in front of two pairs": {entryTicket(fourPlayerTicket(1, 50*time.Second), 10), twoPairs},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := groupConfig{relaxAfter: 30 * time.Second, regionRelaxAfter: 60 * time.Second}

			groups := formGroups(append([]*Ticket{tc.older}, tc.rest...), testNow, cfg)

			assert.Contains(t, groupIDs(groups), []int64{2, 3, 4, 5})
		})
	}
}

func TestFormGroups_should_not_let_older_tickets_for_a_large_game_block_a_small_one(t *testing.T) {
	manySizes := make([]*Ticket, 0, 10)
	for i := range 10 {
		manySizes = append(manySizes, gt(int64(i+1), 50*time.Second, "", 20+i, 30, 1, true))
	}
	for name, older := range map[string][]*Ticket{
		"one that needs eight":              {gt(1, 50*time.Second, "", 8, 8, 1, true)},
		"one that needs a multiple of six":  {gt(1, 50*time.Second, "", 1, 8, 6, true)},
		"ten that each need another number": manySizes,
	} {
		t.Run(name, func(t *testing.T) {
			tickets := older
			for id := int64(21); id <= 24; id++ {
				tickets = append(tickets, gt(id, 40*time.Second, "", 2, 30, 1, true))
			}

			groups := formGroups(tickets, testNow, groupConfig{relaxAfter: 30 * time.Second})

			assert.Equal(t, [][]int64{{21, 22, 23, 24}}, groupIDs(groups))
		})
	}
}

func TestFormGroups_should_not_let_older_tickets_with_a_narrow_query_block_a_full_game(t *testing.T) {
	teams := []string{"red", "blue"}
	cfg := groupConfig{relaxAfter: 30 * time.Second, queries: map[int64]query.Expr{}}
	tickets := make([]*Ticket, 0, 6)
	for id := int64(1); id <= 6; id++ {
		ticket := fourPlayerTicket(id, time.Duration(60-id)*time.Second)
		ticket.StringProperties = map[string]string{"team": teams[id%2]}
		tickets = append(tickets, ticket)
	}
	for _, id := range []int64{1, 2} {
		expr, err := query.Parse("team:" + teams[id%2])
		require.NoError(t, err)
		cfg.queries[id] = expr
	}

	groups := formGroups(tickets, testNow, cfg)

	assert.Equal(t, [][]int64{{3, 4, 5, 6}}, groupIDs(groups))
}

// Each ticket finds half of the players and needs one more.
func TestFormGroups_should_stop_near_the_work_limit_with_many_tickets_for_a_very_large_game(t *testing.T) {
	const players = 512
	cfg := groupConfig{relaxAfter: 30 * time.Second, queries: map[int64]query.Expr{}, work: newGroupWork()}
	tickets := make([]*Ticket, 0, players)
	for id := int64(1); id <= players; id++ {
		team := []string{"red", "blue"}[id%2]
		expr, err := query.Parse("team:" + team)
		require.NoError(t, err)
		cfg.queries[id] = expr
		ticket := gt(id, 50*time.Second, "", players/2+1, players, 1, true)
		ticket.StringProperties = map[string]string{"team": team}
		tickets = append(tickets, ticket)
	}

	formGroups(tickets, testNow, cfg)

	assert.Greater(t, cfg.work.large, -maxGroupWork)
}

func TestFormGroups_should_form_a_young_pair_behind_many_tickets_for_a_large_game(t *testing.T) {
	const players = 512
	cfg := groupConfig{relaxAfter: 30 * time.Second, queries: map[int64]query.Expr{}}
	tickets := make([]*Ticket, 0, players+2)
	for id := int64(1); id <= players; id++ {
		team := []string{"red", "blue"}[id%2]
		expr, err := query.Parse("team:" + team)
		require.NoError(t, err)
		cfg.queries[id] = expr
		ticket := gt(id, 50*time.Second, "", players/2+1, players, 1, true)
		ticket.StringProperties = map[string]string{"team": team}
		tickets = append(tickets, ticket)
	}
	tickets = append(tickets, gt(1001, 40*time.Second, "", 2, 2, 1, true), gt(1002, 40*time.Second, "", 2, 2, 1, true))

	groups := formGroups(tickets, testNow, cfg)

	assert.Equal(t, [][]int64{{1001, 1002}}, groupIDs(groups))
}

// The API accepts counts up to 2147483647, so the work must not grow with them.
func TestFormGroups_should_be_fast_with_very_large_counts(t *testing.T) {
	tickets := []*Ticket{
		gt(1, 50*time.Second, "", 1, math.MaxInt32, 1000003, true),
		gt(2, 40*time.Second, "", 1, math.MaxInt32, 1000033, true),
	}
	start := time.Now()

	formGroups(tickets, testNow, groupConfig{relaxAfter: 30 * time.Second})

	assert.Less(t, time.Since(start), time.Second)
}
