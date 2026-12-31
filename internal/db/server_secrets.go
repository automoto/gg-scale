package db

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// ServerSecretRow is one server_secrets row as stored: the plain value, the
// copy sealed under the root key, or both after a start that stopped between
// two steps. Each statement below runs in its own transaction. The callers
// compare instead of lock: each write names the bytes that it read.
type ServerSecretRow struct {
	Value    []byte
	ValueEnc []byte
}

// ServerSecretRow reads the row stored under name. found is false when there
// is no such row.
func (p *Pool) ServerSecretRow(ctx context.Context, name string) (row ServerSecretRow, found bool, err error) {
	err = p.BootstrapQ(ctx, func(tx pgx.Tx) error {
		got, qerr := sqlcgen.New(tx).GetServerSecretRow(ctx, name)
		row = ServerSecretRow{Value: got.Value, ValueEnc: got.ValueEnc}
		return qerr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ServerSecretRow{}, false, nil
	}
	if err != nil {
		return ServerSecretRow{}, false, fmt.Errorf("read server secret %s: %w", name, err)
	}
	return row, true, nil
}

// ServerSecretNamesWithContent lists the rows that hold a plain value or a
// sealed copy.
func (p *Pool) ServerSecretNamesWithContent(ctx context.Context) ([]string, error) {
	var names []string
	err := p.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		names, qerr = sqlcgen.New(tx).ListServerSecretNamesWithContent(ctx)
		return qerr
	})
	if err != nil {
		return nil, fmt.Errorf("list server secrets: %w", err)
	}
	return names, nil
}

// InsertServerSecret stores a plain value under name unless the row exists.
func (p *Pool) InsertServerSecret(ctx context.Context, name string, value []byte) error {
	err := p.BootstrapQ(ctx, func(tx pgx.Tx) error {
		_, qerr := sqlcgen.New(tx).InsertServerSecret(ctx, sqlcgen.InsertServerSecretParams{Name: name, Value: value})
		return qerr
	})
	if err != nil {
		return fmt.Errorf("insert server secret %s: %w", name, err)
	}
	return nil
}

// InsertSealedServerSecret stores a sealed value under name unless the row
// exists. The plain value stays NULL.
func (p *Pool) InsertSealedServerSecret(ctx context.Context, name string, valueEnc []byte) error {
	err := p.BootstrapQ(ctx, func(tx pgx.Tx) error {
		_, qerr := sqlcgen.New(tx).InsertSealedServerSecret(ctx, sqlcgen.InsertSealedServerSecretParams{Name: name, ValueEnc: valueEnc})
		return qerr
	})
	if err != nil {
		return fmt.Errorf("insert sealed server secret %s: %w", name, err)
	}
	return nil
}

// SealServerSecret writes valueEnc and clears the plain value in one
// statement, if the row still holds value and has no sealed copy. changed is
// false when another writer changed the row first. The statement compares a
// SHA-256 of value, so the plain value is never a statement argument.
func (p *Pool) SealServerSecret(ctx context.Context, name string, value, valueEnc []byte) (changed bool, err error) {
	digest := sha256.Sum256(value)
	var n int64
	err = p.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		n, qerr = sqlcgen.New(tx).SealServerSecret(ctx, sqlcgen.SealServerSecretParams{Name: name, ValueSha256: digest[:], ValueEnc: valueEnc})
		return qerr
	})
	if err != nil {
		return false, fmt.Errorf("seal server secret %s: %w", name, err)
	}
	return n == 1, nil
}

// ResealServerSecret replaces the sealed copy oldEnc with newEnc and clears
// the plain value. changed is false when another writer changed the row
// first.
func (p *Pool) ResealServerSecret(ctx context.Context, name string, oldEnc, newEnc []byte) (changed bool, err error) {
	var n int64
	err = p.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		n, qerr = sqlcgen.New(tx).ResealServerSecret(ctx, sqlcgen.ResealServerSecretParams{Name: name, OldValueEnc: oldEnc, NewValueEnc: newEnc})
		return qerr
	})
	if err != nil {
		return false, fmt.Errorf("seal server secret %s again: %w", name, err)
	}
	return n == 1, nil
}

// ClearServerSecretValue clears the plain value of a row whose sealed copy is
// still valueEnc. changed is false when another writer changed the row first.
func (p *Pool) ClearServerSecretValue(ctx context.Context, name string, valueEnc []byte) (changed bool, err error) {
	var n int64
	err = p.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		n, qerr = sqlcgen.New(tx).ClearServerSecretValue(ctx, sqlcgen.ClearServerSecretValueParams{Name: name, ValueEnc: valueEnc})
		return qerr
	})
	if err != nil {
		return false, fmt.Errorf("clear server secret %s: %w", name, err)
	}
	return n == 1, nil
}
