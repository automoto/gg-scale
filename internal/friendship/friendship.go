// Package friendship has the write rules for the friend edges between two player
// accounts. The game API and the player website both use it. Each write first
// locks the pair, so the writes of two accounts run one after the other.
package friendship

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

const (
	statusPending  = "pending"
	statusAccepted = "accepted"
	statusBlocked  = "blocked"
)

// ErrBlocked means that one of the two accounts blocked the other. Do not show
// it to the caller: a block stays hidden.
var ErrBlocked = errors.New("friendship: one account blocked the other")

func lock(ctx context.Context, tx pgx.Tx, a, b pgtype.UUID) (*sqlcgen.Queries, error) {
	q := sqlcgen.New(tx)
	return q, q.LockFriendPair(ctx, sqlcgen.LockFriendPairParams{A: a, B: b})
}

// Request sends a friend request and returns the status of the pair. When the
// other account already asked, the request accepts that one.
func Request(ctx context.Context, tx pgx.Tx, me, other pgtype.UUID) (string, error) {
	q, err := lock(ctx, tx, me, other)
	if err != nil {
		return "", err
	}
	_, err = q.IsBlockedBetweenAccounts(ctx, sqlcgen.IsBlockedBetweenAccountsParams{A: me, B: other})
	if err == nil {
		return "", ErrBlocked
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	_, err = q.AreAccountsFriendsAccepted(ctx, sqlcgen.AreAccountsFriendsAcceptedParams{A: me, B: other})
	if err == nil {
		return statusAccepted, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	accepted, err := resolve(ctx, q, me, other, statusAccepted)
	if err != nil {
		return "", err
	}
	if accepted {
		return statusAccepted, nil
	}
	_, err = q.RequestFriendByAccount(ctx, sqlcgen.RequestFriendByAccountParams{FromAccountID: me, ToAccountID: other})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	return statusPending, nil
}

// Resolve accepts or rejects the open request of other. It returns false when
// there is no open request, and for an accept beside a block.
func Resolve(ctx context.Context, tx pgx.Tx, me, other pgtype.UUID, status string) (bool, error) {
	q, err := lock(ctx, tx, me, other)
	if err != nil {
		return false, err
	}
	if status == statusAccepted {
		_, err := q.IsBlockedBetweenAccounts(ctx, sqlcgen.IsBlockedBetweenAccountsParams{A: me, B: other})
		if !errors.Is(err, pgx.ErrNoRows) {
			return false, err // A block (no error), or the check failed.
		}
	}
	return resolve(ctx, q, me, other, status)
}

func resolve(ctx context.Context, q *sqlcgen.Queries, me, other pgtype.UUID, status string) (bool, error) {
	n, err := q.ResolvePendingFriendEdge(ctx, sqlcgen.ResolvePendingFriendEdgeParams{
		FromAccountID: other, ToAccountID: me, Status: status,
	})
	if err != nil || n == 0 || status != statusAccepted {
		return n > 0, err
	}
	// An own open request to the new friend has no use any more.
	_, err = q.DeleteFriendEdgeDirected(ctx, sqlcgen.DeleteFriendEdgeDirectedParams{
		FromAccountID: me, ToAccountID: other, Status: statusPending,
	})
	return err == nil, err
}

// Remove ends a friendship or an open request of the pair. A block stays.
func Remove(ctx context.Context, tx pgx.Tx, me, other pgtype.UUID) (int64, error) {
	q, err := lock(ctx, tx, me, other)
	if err != nil {
		return 0, err
	}
	return q.DeleteFriendEdgeByAccount(ctx, sqlcgen.DeleteFriendEdgeByAccountParams{Me: me, Other: other})
}

// Block blocks other. The pair keeps no friendship and no open request, but a
// block that other made stays.
func Block(ctx context.Context, tx pgx.Tx, me, other pgtype.UUID) error {
	if _, err := Remove(ctx, tx, me, other); err != nil {
		return err
	}
	return sqlcgen.New(tx).UpsertFriendEdgeStatusByAccount(ctx, sqlcgen.UpsertFriendEdgeStatusByAccountParams{
		FromAccountID: me, ToAccountID: other, Status: statusBlocked,
	})
}

// BlockKnown blocks other only when me can see an edge of the pair: one that is
// not a block, or a block that me made. It returns 0 when there is none.
func BlockKnown(ctx context.Context, tx pgx.Tx, me, other pgtype.UUID) (int64, error) {
	seen, err := Remove(ctx, tx, me, other)
	if err != nil {
		return 0, err
	}
	if seen == 0 {
		// Unblock counts the block of me, and Block makes it again.
		if seen, err = Unblock(ctx, tx, me, other); err != nil || seen == 0 {
			return 0, err
		}
	}
	return seen, Block(ctx, tx, me, other)
}

// Unblock removes the block that me made. It returns the number of blocks.
func Unblock(ctx context.Context, tx pgx.Tx, me, other pgtype.UUID) (int64, error) {
	q, err := lock(ctx, tx, me, other)
	if err != nil {
		return 0, err
	}
	return q.DeleteFriendEdgeDirected(ctx, sqlcgen.DeleteFriendEdgeDirectedParams{
		FromAccountID: me, ToAccountID: other, Status: statusBlocked,
	})
}
