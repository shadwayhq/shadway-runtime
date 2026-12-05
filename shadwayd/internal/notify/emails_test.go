package notify

import (
	"context"
	"errors"
	"testing"
	"time"
)

var errUnverified = errors.New("unverified")

func TestCachedEmails(t *testing.T) {
	now := testNow
	calls := map[string]int{}
	down := true
	c := NewCachedEmails(func(_ context.Context, userID string) (string, error) {
		calls[userID]++
		switch userID {
		case "ada":
			return "ada@example.com", nil
		case "bob":
			return "", errUnverified
		default:
			if down {
				return "", errors.New("identity provider down")
			}
			return "cy@example.com", nil
		}
	}, func(err error) bool { return errors.Is(err, errUnverified) }, time.Minute, func() time.Time { return now })
	ctx := context.Background()

	for range 2 {
		if got, err := c.Email(ctx, "ada"); err != nil || got != "ada@example.com" {
			t.Fatalf("ada = %q, %v", got, err)
		}
		if _, err := c.Email(ctx, "bob"); !errors.Is(err, ErrNoEmail) {
			t.Fatalf("bob err = %v, want ErrNoEmail", err)
		}
	}
	if calls["ada"] != 1 || calls["bob"] != 1 {
		t.Fatalf("lookups = %v, want one each within the TTL", calls)
	}

	// A transient failure is not cached: the next call asks again.
	if _, err := c.Email(ctx, "cy"); err == nil || errors.Is(err, ErrNoEmail) {
		t.Fatalf("cy err = %v, want a lookup error", err)
	}
	down = false
	if got, err := c.Email(ctx, "cy"); err != nil || got != "cy@example.com" {
		t.Fatalf("cy after recovery = %q, %v", got, err)
	}

	now = now.Add(2 * time.Minute)
	if _, err := c.Email(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	if calls["ada"] != 2 {
		t.Fatalf("ada lookups after TTL = %d, want 2", calls["ada"])
	}
}
