package twofactor

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// Verify outcomes. Callers map these to their surface-specific HTTP responses;
// they are the single source of truth for the challenge result so the control panel
// and player surfaces cannot drift on lockout/replay semantics.
var (
	// ErrBadCode is a wrong, malformed, or replayed code.
	ErrBadCode = errors.New("twofactor: incorrect code")
	// ErrLocked means the attempt cap is reached and the credential is locked.
	ErrLocked = errors.New("twofactor: too many attempts")
	// ErrUnavailable means the stored secret could not be opened by any
	// configured key (operator changed or removed key material).
	ErrUnavailable = errors.New("twofactor: credential unavailable")
)

// The methods that Verify returns.
const (
	MethodTOTP       = "totp"
	MethodBackupCode = "backup_code"
)

// Credential is the stored TOTP state the verify flow reads. It is ID-type
// agnostic so one flow serves both the int64 control panel users and the UUID
// player accounts.
type Credential struct {
	SecretEnc []byte
	// SecretAD names the row of the secret (ControlPanelSecretAD or
	// PlayerAccountSecretAD). The cipher of the data key opens the secret
	// only with it.
	SecretAD    []byte
	Confirmed   bool
	Locked      bool
	LockedUntil time.Time
}

// Store is the per-credential persistence the verify flow drives. Each method
// acts on the single credential the adapter is bound to, keeping the shared
// logic free of ID types and sqlc query names.
type Store interface {
	// Credential loads the row; found is false when the user has no TOTP.
	Credential(ctx context.Context) (cred Credential, found bool, err error)
	// ReserveAttempt consumes one attempt, returning ErrLocked at the cap.
	ReserveAttempt(ctx context.Context) error
	// ReleaseAttempt gives back the one attempt that this request reserved,
	// and the lockout with it when that attempt reached the cap. The
	// attempts of other requests stay counted.
	ReleaseAttempt(ctx context.Context) error
	// ClearEndedLock clears the attempt counter and the lockout only when
	// the stored lockout ended at or before now. Requests that read the same
	// ended lockout then share one attempt budget.
	ClearEndedLock(ctx context.Context, now time.Time) error
	// AcceptStep advances the replay guard to step, clears the attempt counter
	// and any lockout, and does what the code is for (the session of a
	// sign-in), in one transaction: a code is used up only when the person gets
	// what it is for. accepted is false when the step was already consumed (a
	// replay), which is the atomic, race-free arbiter of code reuse.
	AcceptStep(ctx context.Context, step int64) (accepted bool, err error)
	// AcceptBackupCode is AcceptStep for a single backup code. accepted is
	// false when the code is unknown or already spent.
	AcceptBackupCode(ctx context.Context, hash []byte) (accepted bool, err error)
}

// Verify runs the shared challenge flow: confirmed-credential and lockout
// checks, attempt reservation, then either TOTP validation with atomic replay
// arbitration or backup-code consumption. It returns the method used
// (MethodTOTP or MethodBackupCode). A nil cipher means the feature is off. A valid code
// always releases its reserved attempt, so only wrong codes count toward the
// lockout. An accepted code also clears the count; a valid code that was
// already used, and a code that a fault left unused, release only their own
// attempt.
func Verify(ctx context.Context, cipher *Cipher, s Store, code string, now time.Time, allowBackup bool) (string, error) {
	if cipher == nil {
		return "", ErrBadCode
	}
	cred, found, err := s.Credential(ctx)
	if err != nil {
		return "", err
	}
	if !found || !cred.Confirmed {
		return "", ErrBadCode
	}
	if cred.Locked {
		if now.Before(cred.LockedUntil) {
			return "", ErrLocked
		}
		// The lockout has ended, so the attempt budget starts again. The
		// store clears it only while that lockout is still stored: a second
		// request that read the same row cannot clear the attempts made since.
		if err := s.ClearEndedLock(ctx, now); err != nil {
			return "", err
		}
	}
	if err := s.ReserveAttempt(ctx); err != nil {
		return "", err
	}
	if IsTOTPCode(code) {
		return verifyTOTP(ctx, cipher, s, cred, code, now)
	}
	if !allowBackup {
		return "", ErrBadCode
	}
	return consumeBackup(ctx, s, code)
}

func verifyTOTP(ctx context.Context, cipher *Cipher, s Store, cred Credential, code string, now time.Time) (string, error) {
	secret, err := cipher.DecryptFor(cred.SecretEnc, cred.SecretAD)
	if err != nil {
		slog.ErrorContext(ctx, "two-factor secret decrypt failed; key material changed?", "err", err)
		return "", ErrUnavailable
	}
	step, ok := ValidateCode(string(secret), code, now)
	if !ok {
		return "", ErrBadCode
	}
	accepted, err := s.AcceptStep(ctx, step)
	if err != nil {
		return "", releaseAfterFault(ctx, s, err)
	}
	if !accepted {
		// The code was valid but its timestep is already consumed (a replay of
		// an accepted code). Since it validated, release the reserved attempt
		// so retries don't drive the credential into lockout, then reject reuse.
		// Only that one attempt: a used code must not clear the wrong codes
		// that came before it.
		if err := s.ReleaseAttempt(ctx); err != nil {
			return "", err
		}
		return "", ErrBadCode
	}
	return MethodTOTP, nil
}

func consumeBackup(ctx context.Context, s Store, code string) (string, error) {
	accepted, err := s.AcceptBackupCode(ctx, HashBackupCode(code))
	if err != nil {
		return "", releaseAfterFault(ctx, s, err)
	}
	if !accepted {
		return "", ErrBadCode
	}
	return MethodBackupCode, nil
}

// releaseAfterFault gives back the attempt of a code that a fault left unused:
// the person can send a correct code again and again until the fault ends. The
// caller learns nothing about a wrong backup code from a fault, so this gives no
// free guess. It also runs when the caller has left.
func releaseAfterFault(ctx context.Context, s Store, fault error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(fault, s.ReleaseAttempt(ctx))
}
