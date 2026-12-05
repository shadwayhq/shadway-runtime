package protectedstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// VerifyIsolation asserts, at boot, that the two-role split protecting this
// schema is actually in force before the service handles a single request. It
// proves two things:
//
//  1. The application pool and the protected pool connect as DIFFERENT database
//     roles. If they were the same role, the whole isolation is a fiction.
//  2. The application role cannot read protected ciphertext. It runs a select of
//     protected.values.ciphertext through the app pool and REQUIRES it to fail
//     with a permission error. A success means the app role has reach it must
//     never have, so the service refuses to start.
//
// It is called only when the deployment is in its live posture (the gcpkms key
// provider), where the two DSNs name real, separately-privileged roles. A
// developer or single-owner database, where both DSNs may be one superuser,
// would fail check 1 spuriously, so the caller skips the probe there. The
// stronger structural guarantee — a new schema grants PUBLIC nothing — holds
// regardless; this probe catches a MISCONFIGURED deployment that handed the app
// role protected access anyway.
func VerifyIsolation(ctx context.Context, appDSN, protectedDSN string) error {
	appUser, err := currentUser(ctx, appDSN)
	if err != nil {
		return fmt.Errorf("protectedstore: app pool identity: %w", err)
	}
	protUser, err := currentUser(ctx, protectedDSN)
	if err != nil {
		return fmt.Errorf("protectedstore: protected pool identity: %w", err)
	}
	if appUser == protUser {
		return fmt.Errorf("protectedstore: app and protected pools both connect as %q; they must be separate roles so the app role cannot read protected data", appUser)
	}

	conn, err := pgx.Connect(ctx, appDSN)
	if err != nil {
		return fmt.Errorf("protectedstore: connect app pool: %w", err)
	}
	defer conn.Close(ctx)
	// A permission error here is the pass condition. Any other outcome — the row
	// returns, or an unrelated failure — means the boundary is not what it must be.
	var scratch []byte
	err = conn.QueryRow(ctx, "select ciphertext from protected.values limit 1").Scan(&scratch)
	if err == nil || errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("protectedstore: app role %q can read protected.values.ciphertext; it must be denied", appUser)
	}
	if !isPermissionError(err) {
		return fmt.Errorf("protectedstore: probing app-role access to ciphertext: %w", err)
	}
	return nil
}

// currentUser reports the role a DSN connects as.
func currentUser(ctx context.Context, dsn string) (string, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return "", fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(ctx)
	var user string
	if err := conn.QueryRow(ctx, "select current_user").Scan(&user); err != nil {
		return "", fmt.Errorf("read current_user: %w", err)
	}
	return user, nil
}

// isPermissionError reports whether err is Postgres's insufficient-privilege
// class (SQLSTATE 42501), which "permission denied for schema/table" raises.
func isPermissionError(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "42501"
	}
	return false
}
