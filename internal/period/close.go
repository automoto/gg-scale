package period

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// CloseDue archives each period of the tenant whose end has passed and starts the
// next one. The caller runs it in a transaction of the tenant. The reset job
// calls it for each board. A write that must not go into a finished period calls
// it for its own board: the job runs only every few minutes, and to close all
// boards would make other writes wait. It returns the number of boards.
func CloseDue(ctx context.Context, q *sqlcgen.Queries, now time.Time, board *int64) (int64, error) {
	due, err := q.ListDueLeaderboardResets(ctx, sqlcgen.ListDueLeaderboardResetsParams{
		AsOf: pgtype.Timestamptz{Time: now, Valid: true}, LeaderboardID: board,
	})
	if err != nil {
		return 0, err
	}
	var resets int64
	for _, board := range due {
		next, ok := NextReset(board.ResetSchedule, now)
		if !ok {
			// The query filters schedule <> 'none'; an unknown schedule can
			// only mean schema drift, so skip rather than corrupt state.
			slog.WarnContext(ctx, "leaderboard period reset: unknown schedule",
				"leaderboard_id", board.ID, "schedule", board.ResetSchedule)
			continue
		}
		startedAt := board.PeriodStartedAt
		if !startedAt.Valid {
			startedAt = board.CreatedAt
		}
		if err := q.ArchiveLeaderboardPeriod(ctx, sqlcgen.ArchiveLeaderboardPeriodParams{
			LeaderboardID: board.ID,
			Period:        board.CurrentPeriod,
			StartedAt:     startedAt,
			EndedAt:       board.NextResetAt,
		}); err != nil {
			return resets, err
		}
		n, err := q.AdvanceLeaderboardPeriod(ctx, sqlcgen.AdvanceLeaderboardPeriodParams{
			// The new period begins at the boundary that just passed, not at
			// the job's run time, so periods stay calendar-aligned.
			PeriodStartedAt: board.NextResetAt,
			NextResetAt:     pgtype.Timestamptz{Time: next, Valid: true},
			ID:              board.ID,
		})
		if err != nil {
			return resets, err
		}
		resets += n
	}
	return resets, nil
}
