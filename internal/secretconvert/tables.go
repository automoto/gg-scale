package secretconvert

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/twofactor"
)

const (
	tableControlPanelTOTP  = "control_panel_user_totp"
	tablePlayerAccountTOTP = "player_account_totp"
	tableProjects          = "projects"
	tableFleets            = "fleets"
)

// row is one stored value and the row facts that its associated data needs.
type row[K comparable] struct {
	id        K
	stored    []byte
	projectID int64
	backend   string
}

// change is a converted value and the bytes that the write compares.
type change[K comparable] struct {
	id       K
	old, new []byte
}

// table is how the conversion reads, converts and writes one column.
type table[K comparable] struct {
	name string
	// inTx runs fn in one short transaction with the scope that the table
	// needs (no tenant, or the tenant of its rows for row level security).
	inTx    func(ctx context.Context, fn func(*sqlcgen.Queries) error) error
	list    func(ctx context.Context, q *sqlcgen.Queries, after K, n int32) ([]row[K], error)
	get     func(ctx context.Context, q *sqlcgen.Queries, id K) (row[K], error)
	write   func(ctx context.Context, q *sqlcgen.Queries, changes []change[K]) ([]K, error)
	convert func(r row[K]) (converted []byte, changed bool, err error)
	idText  func(K) string
}

// run converts the table in batches after first, the key before each key.
func (t table[K]) run(ctx context.Context, first K, batchSize int, p *progress) error {
	after := first
	for {
		rows, lost, err := t.batch(ctx, after, batchSize, p)
		if err != nil {
			return err
		}
		for _, id := range lost {
			if err := t.again(ctx, id); err != nil {
				return err
			}
			p.add(ctx, t.name, 1)
		}
		if len(rows) < batchSize {
			return nil
		}
		after = rows[len(rows)-1].id
	}
}

// batch reads, converts and writes one batch in one transaction. It returns
// the rows that it read and the ids whose compare lost.
func (t table[K]) batch(ctx context.Context, after K, batchSize int, p *progress) (rows []row[K], lost []K, err error) {
	var won int
	err = t.inTx(ctx, func(q *sqlcgen.Queries) error {
		var qerr error
		if rows, qerr = t.list(ctx, q, after, int32(batchSize)); qerr != nil { //nolint:gosec // the config caps the batch size at 10000
			return fmt.Errorf("secret conversion: list %s: %w", t.name, qerr)
		}
		changes := make([]change[K], 0, len(rows))
		for _, r := range rows {
			converted, changed, cerr := t.convert(r)
			if cerr != nil {
				return t.cannotOpen(r.id)
			}
			if changed {
				changes = append(changes, change[K]{id: r.id, old: r.stored, new: converted})
			}
		}
		if len(changes) == 0 {
			return nil
		}
		ids, qerr := t.write(ctx, q, changes)
		if qerr != nil {
			return fmt.Errorf("secret conversion: write %s: %w", t.name, qerr)
		}
		won = len(ids)
		for _, c := range changes {
			if !slices.Contains(ids, c.id) {
				lost = append(lost, c.id)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	p.add(ctx, t.name, int64(won))
	return rows, lost, nil
}

// again reads one row whose compare lost and converts the value that won.
// A row that is gone, or that is in the data format now, is done.
func (t table[K]) again(ctx context.Context, id K) error {
	for range maxRowReads {
		done := false
		err := t.inTx(ctx, func(q *sqlcgen.Queries) error {
			r, qerr := t.get(ctx, q, id)
			if errors.Is(qerr, pgx.ErrNoRows) {
				done = true
				return nil
			}
			if qerr != nil {
				return fmt.Errorf("secret conversion: read %s row %s: %w", t.name, t.idText(id), qerr)
			}
			converted, changed, cerr := t.convert(r)
			if cerr != nil {
				return t.cannotOpen(id)
			}
			if !changed {
				done = true
				return nil
			}
			ids, qerr := t.write(ctx, q, []change[K]{{id: id, old: r.stored, new: converted}})
			if qerr != nil {
				return fmt.Errorf("secret conversion: write %s row %s: %w", t.name, t.idText(id), qerr)
			}
			done = len(ids) == 1
			return nil
		})
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
	return fmt.Errorf("secret conversion: table %s row %s: %w", t.name, t.idText(id), ErrRowKeepsChanging)
}

func (t table[K]) cannotOpen(id K) error {
	return fmt.Errorf("secret conversion: table %s row %s: %w", t.name, t.idText(id), ErrCannotConvert)
}

func split[K comparable](changes []change[K]) (ids []K, olds, news [][]byte) {
	for _, c := range changes {
		ids = append(ids, c.id)
		olds = append(olds, c.old)
		news = append(news, c.new)
	}
	return ids, olds, news
}

// bootstrapTx runs fn with no tenant: the TOTP tables have no row level
// security.
func bootstrapTx(pool *db.Pool) func(context.Context, func(*sqlcgen.Queries) error) error {
	return func(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
		return pool.BootstrapQ(ctx, func(tx pgx.Tx) error { return fn(sqlcgen.New(tx)) })
	}
}

// tenantTx runs fn with the tenant of ctx set, as row level security needs.
func tenantTx(pool *db.Pool) func(context.Context, func(*sqlcgen.Queries) error) error {
	return func(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
		return pool.Q(ctx, func(tx pgx.Tx) error { return fn(sqlcgen.New(tx)) })
	}
}

func int64Text(id int64) string { return strconv.FormatInt(id, 10) }

func uuidText(id pgtype.UUID) string { return uuid.UUID(id.Bytes).String() }

func convertControlPanelTOTP(ctx context.Context, pool *db.Pool, keys Keys, batchSize int, p *progress) error {
	t := table[int64]{
		name: tableControlPanelTOTP,
		inTx: bootstrapTx(pool),
		list: func(ctx context.Context, q *sqlcgen.Queries, after int64, n int32) ([]row[int64], error) {
			rs, err := q.ListControlPanelTOTPToConvert(ctx, sqlcgen.ListControlPanelTOTPToConvertParams{AfterID: after, BatchSize: n})
			out := make([]row[int64], 0, len(rs))
			for _, r := range rs {
				out = append(out, row[int64]{id: r.ControlPanelUserID, stored: r.SecretEnc})
			}
			return out, err
		},
		get: func(ctx context.Context, q *sqlcgen.Queries, id int64) (row[int64], error) {
			stored, err := q.GetControlPanelTOTPSecret(ctx, id)
			return row[int64]{id: id, stored: stored}, err
		},
		write: func(ctx context.Context, q *sqlcgen.Queries, cs []change[int64]) ([]int64, error) {
			ids, olds, news := split(cs)
			return q.ConvertControlPanelTOTPSecrets(ctx, sqlcgen.ConvertControlPanelTOTPSecretsParams{Ids: ids, OldEncs: olds, NewEncs: news})
		},
		convert: func(r row[int64]) ([]byte, bool, error) {
			return twofactor.ConvertSecret(keys.LegacyTwoFactor, keys.TwoFactor, r.stored, twofactor.ControlPanelSecretAD(r.id))
		},
		idText: int64Text,
	}
	return t.run(ctx, 0, batchSize, p)
}

func convertPlayerAccountTOTP(ctx context.Context, pool *db.Pool, keys Keys, batchSize int, p *progress) error {
	t := table[pgtype.UUID]{
		name: tablePlayerAccountTOTP,
		inTx: bootstrapTx(pool),
		list: func(ctx context.Context, q *sqlcgen.Queries, after pgtype.UUID, n int32) ([]row[pgtype.UUID], error) {
			rs, err := q.ListPlayerAccountTOTPToConvert(ctx, sqlcgen.ListPlayerAccountTOTPToConvertParams{AfterID: after, BatchSize: n})
			out := make([]row[pgtype.UUID], 0, len(rs))
			for _, r := range rs {
				out = append(out, row[pgtype.UUID]{id: r.PlayerAccountID, stored: r.SecretEnc})
			}
			return out, err
		},
		get: func(ctx context.Context, q *sqlcgen.Queries, id pgtype.UUID) (row[pgtype.UUID], error) {
			stored, err := q.GetPlayerAccountTOTPSecret(ctx, id)
			return row[pgtype.UUID]{id: id, stored: stored}, err
		},
		write: func(ctx context.Context, q *sqlcgen.Queries, cs []change[pgtype.UUID]) ([]pgtype.UUID, error) {
			ids, olds, news := split(cs)
			return q.ConvertPlayerAccountTOTPSecrets(ctx, sqlcgen.ConvertPlayerAccountTOTPSecretsParams{Ids: ids, OldEncs: olds, NewEncs: news})
		},
		convert: func(r row[pgtype.UUID]) ([]byte, bool, error) {
			return twofactor.ConvertSecret(keys.LegacyTwoFactor, keys.TwoFactor, r.stored, twofactor.PlayerAccountSecretAD(uuid.UUID(r.id.Bytes)))
		},
		idText: uuidText,
	}
	// An invalid UUID is NULL in the list query: the first batch starts at
	// the start of the table.
	return t.run(ctx, pgtype.UUID{}, batchSize, p)
}

// convertTenantRows converts the projects and fleets of each tenant. Both
// tables force row level security and the app role has no BYPASSRLS, so
// each tenant has its own transactions, as the other jobs that cross tenants.
func convertTenantRows(ctx context.Context, pool *db.Pool, keys Keys, batchSize int, p *progress) error {
	var after int64
	for {
		var ids []int64
		err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
			var qerr error
			ids, qerr = sqlcgen.New(tx).ListSecretConversionTenants(ctx, sqlcgen.ListSecretConversionTenantsParams{AfterID: after, BatchSize: int32(batchSize)}) //nolint:gosec // the config caps the batch size at 10000
			return qerr
		})
		if err != nil {
			return fmt.Errorf("secret conversion: list tenants: %w", err)
		}
		for _, id := range ids {
			tctx := db.WithTenant(ctx, id)
			if err := projectsTable(pool, keys).run(tctx, 0, batchSize, p); err != nil {
				return err
			}
			if err := fleetsTable(pool, keys).run(tctx, 0, batchSize, p); err != nil {
				return err
			}
		}
		if len(ids) < batchSize {
			return nil
		}
		after = ids[len(ids)-1]
	}
}

func projectsTable(pool *db.Pool, keys Keys) table[int64] {
	return table[int64]{
		name: tableProjects,
		inTx: tenantTx(pool),
		list: func(ctx context.Context, q *sqlcgen.Queries, after int64, n int32) ([]row[int64], error) {
			rs, err := q.ListProjectSteamKeysToConvert(ctx, sqlcgen.ListProjectSteamKeysToConvertParams{AfterID: after, BatchSize: n})
			out := make([]row[int64], 0, len(rs))
			for _, r := range rs {
				out = append(out, row[int64]{id: r.ID, stored: r.SteamWebAPIKey})
			}
			return out, err
		},
		get: func(ctx context.Context, q *sqlcgen.Queries, id int64) (row[int64], error) {
			stored, err := q.GetProjectSteamKey(ctx, id)
			return row[int64]{id: id, stored: stored}, err
		},
		write: func(ctx context.Context, q *sqlcgen.Queries, cs []change[int64]) ([]int64, error) {
			ids, olds, news := split(cs)
			return q.ConvertProjectSteamKeys(ctx, sqlcgen.ConvertProjectSteamKeysParams{Ids: ids, OldKeys: olds, NewKeys: news})
		},
		convert: func(r row[int64]) ([]byte, bool, error) {
			if len(r.stored) == 0 {
				return r.stored, false, nil
			}
			return projectadmin.ConvertSteamKey(keys.LegacyCredential, keys.Credential, r.id, r.stored)
		},
		idText: int64Text,
	}
}

func fleetsTable(pool *db.Pool, keys Keys) table[int64] {
	return table[int64]{
		name: tableFleets,
		inTx: tenantTx(pool),
		list: func(ctx context.Context, q *sqlcgen.Queries, after int64, n int32) ([]row[int64], error) {
			rs, err := q.ListFleetConfigsToConvert(ctx, sqlcgen.ListFleetConfigsToConvertParams{AfterID: after, BatchSize: n})
			out := make([]row[int64], 0, len(rs))
			for _, r := range rs {
				out = append(out, row[int64]{id: r.ID, stored: r.Config, projectID: r.ProjectID, backend: r.Backend})
			}
			return out, err
		},
		get: func(ctx context.Context, q *sqlcgen.Queries, id int64) (row[int64], error) {
			r, err := q.GetFleetConfig(ctx, id)
			return row[int64]{id: id, stored: r.Config, projectID: r.ProjectID, backend: r.Backend}, err
		},
		write: func(ctx context.Context, q *sqlcgen.Queries, cs []change[int64]) ([]int64, error) {
			ids, olds, news := split(cs)
			return q.ConvertFleetConfigs(ctx, sqlcgen.ConvertFleetConfigsParams{Ids: ids, OldConfigs: olds, NewConfigs: news})
		},
		convert: func(r row[int64]) ([]byte, bool, error) {
			return fleet.ConvertConfig(keys.LegacyCredential, keys.Credential, r.projectID, r.backend, r.stored)
		},
		idText: int64Text,
	}
}
