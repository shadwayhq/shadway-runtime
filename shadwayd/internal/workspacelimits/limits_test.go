package workspacelimits

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type memoryStore struct {
	limits *storage.WorkspaceLimits
	spend  map[string]int64 // mode/currency -> spend
	puts   int
}

func (s *memoryStore) WorkspaceLimits(context.Context, string) (storage.WorkspaceLimits, error) {
	if s.limits == nil {
		return storage.WorkspaceLimits{}, storage.ErrNotFound
	}
	return *s.limits, nil
}

func (s *memoryStore) PutWorkspaceLimits(_ context.Context, _, _ string, l storage.WorkspaceLimits) (storage.WorkspaceLimits, error) {
	s.puts++
	l.UpdatedAt = time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	s.limits = &l
	return l, nil
}

func (s *memoryStore) OrgMonthSpend(_ context.Context, _, mode string, _ time.Time, currency string) (int64, error) {
	return s.spend[mode+"/"+currency], nil
}

func i64(v int64) *int64 { return &v }

func intPtr(v int) *int { return &v }

func usd(amount int64) gen.Money { return gen.Money{Amount: amount, Currency: "usd"} }

var admin = Actor{OrgID: "org", UserID: "human", CanManage: true}

func TestValidate(t *testing.T) {
	cases := []struct {
		name      string
		limits    Limits
		wantParam string
	}{
		{"defaults", Limits{Currency: "usd"}, ""},
		{"everything set", Limits{Currency: "usd", TaskSpendMaximum: i64(5000), MonthlySpendMaximum: i64(5000), TaskActionMaximum: intPtr(40)}, ""},
		{"uppercase currency", Limits{Currency: "USD"}, "currency"},
		{"empty currency", Limits{}, "currency"},
		{"zero task spend", Limits{Currency: "usd", TaskSpendMaximum: i64(0)}, "task_spend_maximum"},
		{"negative month", Limits{Currency: "usd", MonthlySpendMaximum: i64(-1)}, "monthly_spend_maximum"},
		{"zero actions", Limits{Currency: "usd", TaskActionMaximum: intPtr(0)}, "task_action_maximum"},
		{"task above month", Limits{Currency: "usd", TaskSpendMaximum: i64(2000), MonthlySpendMaximum: i64(1000)}, "task_spend_maximum"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.limits)
			if tc.wantParam == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			var input *InputError
			if !errors.As(err, &input) || input.Param != tc.wantParam {
				t.Fatalf("Validate = %v, want an InputError on %s", err, tc.wantParam)
			}
		})
	}
}

func TestConstrain(t *testing.T) {
	cases := []struct {
		name      string
		limits    Limits
		authority gen.Authority
		want      gen.Authority
		wantParam string
	}{
		{
			name:      "no limits leave the authority alone",
			limits:    Limits{Currency: "usd"},
			authority: gen.Authority{MaximumActions: intPtr(100), Spend: &gen.SpendAuthority{Maximum: usd(9999)}},
			want:      gen.Authority{MaximumActions: intPtr(100), Spend: &gen.SpendAuthority{Maximum: usd(9999)}},
		},
		{
			name:      "spend above the task cap is refused",
			limits:    Limits{Currency: "usd", TaskSpendMaximum: i64(5000)},
			authority: gen.Authority{Spend: &gen.SpendAuthority{Maximum: usd(5001)}},
			wantParam: "authority.spend.maximum",
		},
		{
			name:      "spend at the task cap passes",
			limits:    Limits{Currency: "usd", TaskSpendMaximum: i64(5000)},
			authority: gen.Authority{Spend: &gen.SpendAuthority{Maximum: usd(5000)}},
			want:      gen.Authority{Spend: &gen.SpendAuthority{Maximum: usd(5000)}},
		},
		{
			name:      "spend in another currency is refused under a money limit",
			limits:    Limits{Currency: "usd", MonthlySpendMaximum: i64(5000)},
			authority: gen.Authority{Spend: &gen.SpendAuthority{Maximum: gen.Money{Amount: 10, Currency: "eur"}}},
			wantParam: "authority.spend.maximum",
		},
		{
			name:      "no spend grants nothing to cap",
			limits:    Limits{Currency: "usd", TaskSpendMaximum: i64(5000)},
			authority: gen.Authority{},
			want:      gen.Authority{},
		},

		{
			name:      "unset actions are capped",
			limits:    Limits{Currency: "usd", TaskActionMaximum: intPtr(25)},
			authority: gen.Authority{},
			want:      gen.Authority{MaximumActions: intPtr(25)},
		},
		{
			name:      "larger actions are clamped",
			limits:    Limits{Currency: "usd", TaskActionMaximum: intPtr(25)},
			authority: gen.Authority{MaximumActions: intPtr(100)},
			want:      gen.Authority{MaximumActions: intPtr(25)},
		},
		{
			name:      "smaller actions stay",
			limits:    Limits{Currency: "usd", TaskActionMaximum: intPtr(25)},
			authority: gen.Authority{MaximumActions: intPtr(10)},
			want:      gen.Authority{MaximumActions: intPtr(10)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.limits.Constrain(tc.authority)
			if tc.wantParam != "" {
				var limit *LimitError
				if !errors.As(err, &limit) || limit.Param != tc.wantParam {
					t.Fatalf("Constrain = %v, want a LimitError on %s", err, tc.wantParam)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Constrain = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Constrain must not write through the caller's pointers: the handler still
// holds the request body.
func TestConstrainLeavesTheRequestAlone(t *testing.T) {
	required := []string{"email.send"}
	a := gen.Authority{
		MaximumActions: intPtr(100),
		Spend:          &gen.SpendAuthority{Maximum: usd(5000)},
		Approval:       &gen.ApprovalAuthority{RequiredFor: &required},
	}
	l := Limits{Currency: "usd", TaskSpendMaximum: i64(9000), TaskActionMaximum: intPtr(5)}
	if _, err := l.Constrain(a); err != nil {
		t.Fatal(err)
	}
	if *a.MaximumActions != 100 || a.Spend.ApprovalThreshold != nil || len(*a.Approval.RequiredFor) != 1 {
		t.Fatalf("request mutated: %+v %+v %v", *a.MaximumActions, *a.Spend, *a.Approval.RequiredFor)
	}
}

func TestLimitMessageNamesTheWorkspaceCap(t *testing.T) {
	l := Limits{Currency: "usd", TaskSpendMaximum: i64(5000)}
	_, err := l.Constrain(gen.Authority{Spend: &gen.SpendAuthority{Maximum: usd(9000)}})
	var limit *LimitError
	if !errors.As(err, &limit) {
		t.Fatalf("err = %v", err)
	}
	if want := "Spend above the workspace limit of $50.00 per task."; limit.Message != want {
		t.Fatalf("message = %q, want %q", limit.Message, want)
	}
}

func TestSnapshotDefaultsAndLiveSpend(t *testing.T) {
	now := time.Date(2026, 9, 23, 15, 4, 5, 0, time.UTC)
	store := &memoryStore{spend: map[string]int64{"live/usd": 1234, "test/usd": 99}}
	s, err := New(Config{Store: store, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Snapshot(context.Background(), "org")
	if err != nil {
		t.Fatal(err)
	}
	if got.Limits.Currency != DefaultCurrency || got.Limits.UpdatedAt != nil || got.Limits.TaskSpendMaximum != nil {
		t.Fatalf("defaults = %+v", got.Limits)
	}
	if got.MonthSpend != 1234 || !got.MonthStartsAt.Equal(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("month = %d from %v", got.MonthSpend, got.MonthStartsAt)
	}
}

func TestUpdate(t *testing.T) {
	store := &memoryStore{}
	s, err := New(Config{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.Update(ctx, Actor{OrgID: "org", UserID: "human"}, Limits{Currency: "usd"}); !errors.Is(err, ErrPermission) {
		t.Fatalf("non-admin update = %v", err)
	}
	var input *InputError
	if _, err := s.Update(ctx, admin, Limits{Currency: "usd", TaskSpendMaximum: i64(0)}); !errors.As(err, &input) {
		t.Fatalf("invalid update = %v", err)
	}
	if store.puts != 0 {
		t.Fatalf("puts = %d, want 0 after refusals", store.puts)
	}
	got, err := s.Update(ctx, admin, Limits{Currency: "usd", TaskActionMaximum: intPtr(30)})
	if err != nil {
		t.Fatal(err)
	}
	if *got.Limits.TaskActionMaximum != 30 || got.Limits.UpdatedAt == nil {
		t.Fatalf("saved = %+v", got.Limits)
	}
	applied, err := s.ConstrainAuthority(ctx, "org", gen.Authority{MaximumActions: intPtr(100)})
	if err != nil {
		t.Fatal(err)
	}
	if *applied.MaximumActions != 30 || applied.Approval != nil {
		t.Fatalf("applied = %+v", applied)
	}
}

func TestFormatMoney(t *testing.T) {
	cases := []struct {
		minor    int64
		currency string
		want     string
	}{
		{5000, "usd", "$50.00"},
		{5, "usd", "$0.05"},
		{123456, "eur", "1234.56 EUR"},
	}
	for _, tc := range cases {
		if got := FormatMoney(tc.minor, tc.currency); got != tc.want {
			t.Errorf("FormatMoney(%d, %s) = %q, want %q", tc.minor, tc.currency, got, tc.want)
		}
	}
}
