// Package dbtest provides fixtures for integration suites that run against a
// database prepared by Atlas before `go test` starts.
package dbtest

// EnvDatabaseURL names the DSN used by database-backed integration tests.
// Unset means the database-backed cases self-skip.
const EnvDatabaseURL = "SHADWAYD_TEST_DATABASE_URL"
