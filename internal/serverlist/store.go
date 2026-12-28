// Package serverlist holds the list of game servers behind the server-browser
// endpoint. A game server sends a Heartbeat about every 5 seconds; players read
// the list with GET /v1/fleets/{fleet}/servers. The list is in Postgres, so
// every API server shows the same one.
package serverlist

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/webutil"
)

// maxTextBytes is the size limit of each text of a heartbeat.
const maxTextBytes = 256

// Heartbeat is what a game server sends to announce itself. AgonesName (the
// name of the Agones GameServer) is unique in a fleet. TenantID and ProjectID
// come from the API key, not from the body, so a caller cannot write to the
// list of another tenant or project.
type Heartbeat struct {
	AgonesName     string
	Fleet          string
	Address        string
	Region         string
	Name           string
	CurrentPlayers int
	MaxPlayers     int
	GameMode       string
	Level          string
	Version        string
	TenantID       int64
	ProjectID      int64
}

// Server is one entry of the list, in the JSON form that the SDKs read.
type Server struct {
	Name           string `json:"name" example:"us-east-1-a1"`
	Address        string `json:"address" example:"203.0.113.10:7777"`
	Region         string `json:"region" example:"us-east-1"`
	CurrentPlayers int    `json:"current_players" example:"12"`
	MaxPlayers     int    `json:"max_players" example:"16"`
	GameMode       string `json:"game_mode" example:"ctf"`
	Level          string `json:"level" example:"arena-2"`
	Version        string `json:"version" example:"1.4.2"`
}

var (
	// ErrTenantLimitExceeded refuses a new server of a tenant that has the
	// largest number of live servers.
	ErrTenantLimitExceeded = errors.New("serverlist: tenant entry limit exceeded")
	// ErrInvalid refuses a heartbeat that the table cannot hold.
	ErrInvalid = errors.New("serverlist: a text is not valid or too long, or a player count is too large")
)

// Store is the server list.
type Store struct {
	pool         *db.Pool
	ttl          pgtype.Interval
	maxPerTenant int
}

// New returns a Store that shows a server until ttl after its last heartbeat.
func New(pool *db.Pool, ttl time.Duration, maxPerTenant int) *Store {
	return &Store{pool: pool, ttl: pgtype.Interval{Microseconds: ttl.Microseconds(), Valid: true}, maxPerTenant: maxPerTenant}
}

func (hb Heartbeat) valid() bool {
	for _, s := range []string{hb.AgonesName, hb.Fleet, hb.Address, hb.Region, hb.Name, hb.GameMode, hb.Level, hb.Version} {
		if len(s) > maxTextBytes || !webutil.ValidText(s) {
			return false
		}
	}
	return hb.CurrentPlayers >= 0 && hb.CurrentPlayers <= math.MaxInt32 && hb.MaxPlayers >= 0 && hb.MaxPlayers <= math.MaxInt32
}

// Submit adds the server, or refreshes it.
func (s *Store) Submit(ctx context.Context, hb Heartbeat) error {
	if !hb.valid() {
		return ErrInvalid
	}
	server := sqlcgen.RefreshServerHeartbeatParams{
		ProjectID: hb.ProjectID, Fleet: hb.Fleet, AgonesName: hb.AgonesName,
		Address: hb.Address, Region: hb.Region, Name: hb.Name,
		CurrentPlayers: int32(hb.CurrentPlayers), MaxPlayers: int32(hb.MaxPlayers), // #nosec G115 -- valid checks the range.
		GameMode: hb.GameMode, Level: hb.Level, Version: hb.Version,
	}
	err := s.pool.Q(db.WithTenant(ctx, hb.TenantID), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		n, err := q.RefreshServerHeartbeat(ctx, server)
		if err != nil || n > 0 {
			return err
		}
		// A new server. Silent servers give their places back first.
		if err := q.DeleteSilentServers(ctx, s.ttl); err != nil {
			return err
		}
		n, err = q.AddServerHeartbeat(ctx, sqlcgen.AddServerHeartbeatParams{
			ProjectID: server.ProjectID, Fleet: server.Fleet, AgonesName: server.AgonesName,
			Address: server.Address, Region: server.Region, Name: server.Name,
			CurrentPlayers: server.CurrentPlayers, MaxPlayers: server.MaxPlayers,
			GameMode: server.GameMode, Level: server.Level, Version: server.Version,
			MaxServers: int64(s.maxPerTenant),
		})
		if err == nil && n == 0 {
			return ErrTenantLimitExceeded
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("serverlist: submit: %w", err)
	}
	return nil
}

// List returns the live servers of the fleet, sorted by name and address.
func (s *Store) List(ctx context.Context, tenantID, projectID int64, fleet string) ([]Server, error) {
	out := []Server{}
	if !webutil.ValidText(fleet) {
		return out, nil
	}
	err := s.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		rows, err := sqlcgen.New(tx).ListLiveServers(ctx, sqlcgen.ListLiveServersParams{ProjectID: projectID, Fleet: fleet, Ttl: s.ttl})
		for _, r := range rows {
			out = append(out, Server{
				Name: r.Name, Address: r.Address, Region: r.Region,
				CurrentPlayers: int(r.CurrentPlayers), MaxPlayers: int(r.MaxPlayers),
				GameMode: r.GameMode, Level: r.Level, Version: r.Version,
			})
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("serverlist: list: %w", err)
	}
	return out, nil
}
