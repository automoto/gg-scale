package matchmaker

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
