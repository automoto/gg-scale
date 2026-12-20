# Formal Verification of Authentication Policies (Gobra + PDD Kit)

This branch adds in-place Go formal verification for `gg-scale`'s authentication security policies using [Gobra](https://github.com/viperproject/gobra) (Viper Silicon + Z3 4.16.0) via PDD Kit's Go backend.

Contracts live inside standard Go comments (`//@`) directly on production policy functions, so `go build` and `go test` compile the exact same Go files with zero runtime overhead.

## Verified Authentication Units

All four units verify cleanly with `--backend SILICON --overflow --noassumeInjectivityOnInhale --checkConsistency`, zero `//@ trusted` assumptions, zero axioms, and full stock Go build parity (`go list -json`, `go build`, `go test -c`):

| Package | Policy File | Production Callers | Proven Security Properties | Positive SPOTs | Refuted SPOTs |
| :--- | :--- | :--- | :--- | :---: | :---: |
| `internal/playerauth` | `policy.go` | `middleware.go`, `epoch_cache.go` | Cross-tenant (`403`) and cross-project (`403`) replay blocked; immediate epoch revocation (`401` + challenge) and fail-closed DB errors (`500`); `Optional` fails closed (`403 -> 401`, never anonymous); unhealthy/expired/stale-epoch cache bypass; generation-guarded writeback; overflow-safe bounded cache sizing | 7 (`policy_spots_test.go`) | 2 (`policy_refute_cross_tenant.go`, `policy_refute_unhealthy_cache.go`) |
| `internal/auth` | `policy.go` | `auth.go` | RFC 2104 32-byte minimum HMAC-SHA256 key length; strict future expiry at signing; overflow-safe leeway expiry boundary | 3 (`policy_spots_test.go`) | 1 (`policy_refute_short_key.go`) |
| `internal/steamauth` | `policy.go` | `steamauth.go` | Only HTTP 200 with no error block, non-nil params, non-empty `SteamID`, and explicit `"OK"` verdict is accepted; deterministic mapping to `ErrInvalidTicket` vs `ErrUnavailable` | 1 (`policy_spots_test.go`) | 1 (`policy_refute_non_ok.go`) |
| `internal/controlpanel` | `session_policy.go` | `auth.go` | Non-empty cookie, non-revoked, valid future expiry required; overflow-safe sliding window (`expiresAt - now <= 1h` extends by `12h`) | 2 (`session_policy_spots_test.go`) | 1 (`session_policy_refute_revoked.go`) |

## How to Run Verification

Run stock Go unit tests (including every positive SPOT caller):

```bash
go test ./internal/auth/... ./internal/playerauth/... ./internal/steamauth/... ./internal/controlpanel/...
go vet ./internal/auth/... ./internal/playerauth/... ./internal/steamauth/... ./internal/controlpanel/...
```

Run the committed standalone trust gate (verifies with pinned Gobra, checks `stats.json`, verifies `// TRUSTED:` accounting, checks `go list`/`go build`/`go test -c` parity, and confirms every sibling `*_refute_*.go` file fails Viper verification):

```bash
node .github/pdd-kit/trust-gate.mjs gobra internal/playerauth/policy.go internal/playerauth/policy_spots_test.go
node .github/pdd-kit/trust-gate.mjs gobra internal/auth/policy.go internal/auth/policy_spots_test.go
node .github/pdd-kit/trust-gate.mjs gobra internal/steamauth/policy.go internal/steamauth/policy_spots_test.go
node .github/pdd-kit/trust-gate.mjs gobra internal/controlpanel/session_policy.go internal/controlpanel/session_policy_spots_test.go
```

## Real Bugs and Flaws Discovered During Formal Verification

No bypass was found in the core fail-closed admission or revocation rules, but specifying ownership, boundary conditions, and integer overflow constraints exposed three real flaws in the surrounding authentication code:

### 1. Mutable Signing Key Slice Aliasing in `auth.NewSigner`
- **Location:** `internal/auth/auth.go` (`NewSigner`)
- **Finding:** `NewSigner(key []byte)` stores the caller's slice header directly (`&Signer{key: key}`) without cloning it, contradicting the doc comment *"A Signer is immutable after construction and safe for concurrent use."* If a caller zeroes, reuses, or mutates the input byte slice after calling `NewSigner`, the live HMAC-SHA256 signing key silently changes underneath concurrent `Sign` and `Verify` calls.
- **Recommended fix:** Clone the key slice (`slices.Clone(key)`) inside `NewSigner` before storing it.

### 2. Stale `ExpiresAt` and Unrefreshed Browser Cookie on Control Panel Sliding Sessions
- **Location:** `internal/controlpanel/auth.go` (`lookupSession`, `sessionFromRequest`)
- **Finding:** When an active session enters its 1-hour sliding window, `lookupSession` extends `expires_at` in Postgres to `now.Add(12 * time.Hour)` via `TouchControlPanelSession`, but:
  1. `out.ExpiresAt` still returns the old pre-slide `row.ExpiresAt.Time` instead of the extended timestamp.
  2. `sessionFromRequest` does not emit a refreshed `Set-Cookie` header with the new `Expires` time, so browsers expire and drop the session cookie at the original deadline even though the database row was slid forward.
  3. Computing `row.ExpiresAt.Time.Sub(now)` as `time.Duration` silently saturates at `math.MaxInt64` (~292 years) on extreme timestamps; Gobra's `--overflow` check required explicit non-negative timestamp and upper-bound preconditions in `ShouldSlideSession`.
- **Recommended fix:** Update `out.ExpiresAt` to the slid timestamp when `TouchControlPanelSession` runs, and re-set the session cookie when the session slides.

### 3. `PlayerID == 0` / `TenantID == 0` Mismatch Between `Sign`/`Admit` and `IDFromContext`
- **Location:** `internal/auth/auth.go` (`Sign`), `internal/playerauth/middleware.go` (`Admit`, `IDFromContext`)
- **Finding:** `IDFromContext` explicitly treats `playerID == 0` as unauthenticated (`if !ok || v == 0 { return 0, false }`). However, neither `auth.Signer.Sign` nor `playerauth.Admit` rejects `PlayerID <= 0` or `TenantID <= 0`. A token minted with `PlayerID == 0` passes `Admit` (`Refusal{}`), installs `0` into the request context, and then appears unauthenticated to downstream handlers calling `IDFromContext`.
- **Recommended fix:** Reject `c.PlayerID <= 0 || c.TenantID <= 0` in `Signer.Sign` and reject `claims.PlayerID <= 0` in `playerauth.Admit` / `EvaluateAdmission`.
