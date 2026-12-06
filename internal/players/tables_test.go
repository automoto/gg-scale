package players

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	tableTag     = regexp.MustCompile(`<table[\s>][^>]*`)
	cellTag      = regexp.MustCompile(`<td[\s>][^>]*`)
	tablePartTag = regexp.MustCompile(`<(table|thead|tbody|tr|th|td)[\s>][^>]*`)
)

// tablePartRoles maps each table part to the ARIA role that phone CSS needs:
// some browsers drop table semantics when the display of a table part changes.
var tablePartRoles = map[string]string{
	"table": "table", "thead": "rowgroup", "tbody": "rowgroup",
	"tr": "row", "th": "columnheader", "td": "cell",
}

// unlabeledCells returns the body cells that phone CSS cannot label: cells
// without data-label, other than a row's title (first or row-title) cell and
// its actions cell.
func unlabeledCells(html string) []string {
	var out []string
	for _, row := range strings.Split(html, "<tr")[1:] {
		for i, cell := range cellTag.FindAllString(row, -1) {
			if i == 0 || strings.Contains(cell, "row-title") || strings.Contains(cell, "actions-cell") || strings.Contains(cell, "data-label=") {
				continue
			}
			out = append(out, cell)
		}
	}
	return out
}

func TestPlayerTables_should_stack_on_phones(t *testing.T) {
	pages := []struct {
		name string
		page templ.Component
	}{
		{"account home", AccountHomePage(AccountHomeView{
			Email: "p@example.com",
			Projects: []LinkedProject{
				{PlayerID: 1, ProjectName: "Arcade", ExternalID: "p-1"},
				{PlayerID: 2, ProjectName: "Quest", ExternalID: "p-2", DeleteRequestedAt: time.Now(), ScheduledPurgeAt: time.Now()},
			},
		})},
		{"connection addresses", ConnectionAddressesPage(ConnectionAddressesView{
			Addresses: []ConnectionAddressView{{Slot: "dns", TypeLabel: "DNS name", Value: "nas.local", ScopeLabel: "Public"}},
		})},
	}
	for _, p := range pages {
		name := strings.ReplaceAll(p.name, " ", "_")
		var sb strings.Builder
		require.NoError(t, p.page.Render(context.Background(), &sb))
		html := sb.String()

		t.Run("should_label_every_cell_on_"+name, func(t *testing.T) {
			require.NotEmpty(t, cellTag.FindAllString(html, -1))

			assert.Empty(t, unlabeledCells(html))
		})
		t.Run("should_use_the_shared_table_class_on_"+name, func(t *testing.T) {
			tables := tableTag.FindAllString(html, -1)
			require.NotEmpty(t, tables)

			for _, table := range tables {
				assert.Contains(t, table, "data-table")
			}
		})
		t.Run("should_set_table_roles_on_"+name, func(t *testing.T) {
			parts := tablePartTag.FindAllStringSubmatch(html, -1)
			require.NotEmpty(t, parts)

			for _, part := range parts {
				assert.Contains(t, part[0], `role="`+tablePartRoles[part[1]]+`"`)
			}
		})
	}
}
