package db

import (
	"context"
	"slices"
	"sync"

	"golang.org/x/sync/semaphore"
)

// TxLimit limits the open transactions that wait for one row, such as the row
// of a tenant. Without it, the requests that wait for the same row can hold
// all database connections, and no other tenant gets one.
type TxLimit struct {
	places int64
	mu     sync.Mutex
	rows   map[any]*limitedRow
}

type limitedRow struct {
	places *semaphore.Weighted
	users  int // the transactions that wait or run; at 0 the entry goes away
}

// NewTxLimit returns a limit of places open transactions for each row.
func NewTxLimit(places int) *TxLimit {
	return &TxLimit{places: int64(places), rows: map[any]*limitedRow{}}
}

type txLimitKey struct{}

type limitedTx struct {
	limit *TxLimit
	row   any
}

// Context returns a context whose transactions in Q and BootstrapQ wait for a
// free place of row before they take a connection. Limits add up, and a
// transaction takes the places in the order of the calls. Use the same order
// everywhere (the user, then the tenant), so two requests cannot wait for each
// other. Do not open a transaction inside another one with the same row. A nil
// TxLimit has no limit. Read-only pools take no place.
func (l *TxLimit) Context(ctx context.Context, row any) context.Context {
	if l == nil {
		return ctx
	}
	before, _ := ctx.Value(txLimitKey{}).([]limitedTx)
	return context.WithValue(ctx, txLimitKey{}, slices.Concat(before, []limitedTx{{limit: l, row: row}}))
}

// takePlaces waits for each place that ctx needs. The caller must call release
// after its transaction.
func takePlaces(ctx context.Context) (release func(), err error) {
	needed, _ := ctx.Value(txLimitKey{}).([]limitedTx)
	var taken []func()
	release = func() {
		for _, leave := range taken {
			leave()
		}
	}
	for _, n := range needed {
		leave, err := n.limit.acquire(ctx, n.row)
		if err != nil {
			release()
			return nil, err
		}
		taken = append(taken, leave)
	}
	return release, nil
}

func (l *TxLimit) acquire(ctx context.Context, key any) (release func(), err error) {
	l.mu.Lock()
	row, ok := l.rows[key]
	if !ok {
		row = &limitedRow{places: semaphore.NewWeighted(l.places)}
		l.rows[key] = row
	}
	row.users++
	l.mu.Unlock()

	if err := row.places.Acquire(ctx, 1); err != nil {
		l.leave(key, row)
		return nil, err
	}
	return func() {
		row.places.Release(1)
		l.leave(key, row)
	}, nil
}

func (l *TxLimit) leave(key any, row *limitedRow) {
	l.mu.Lock()
	defer l.mu.Unlock()
	row.users--
	if row.users == 0 {
		delete(l.rows, key)
	}
}
