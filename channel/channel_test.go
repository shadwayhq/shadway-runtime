package channel_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
)

// spyChannel records what it was invoked with, so tests can assert the proxy
// routed correctly and attached the resolved credential.
type spyChannel struct {
	called    bool
	gotAction shadway.Action
	gotCreds  shadway.Credentials
	gotInputs map[string]string
	gotKey    string
	result    shadway.Result
	err       error
}

func (s *spyChannel) Execute(_ context.Context, ex shadway.Execution) (shadway.Result, error) {
	s.called = true
	s.gotAction = ex.Action
	s.gotCreds = ex.Credentials
	s.gotInputs = make(map[string]string, len(ex.EphemeralInputs))
	for key, value := range ex.EphemeralInputs {
		s.gotInputs[key] = value
	}
	s.gotKey = ex.IdempotencyKey
	return s.result, s.err
}

// spyResolver records every reference it is asked to resolve. A test can assert
// it was NOT called to prove no credential was read.
type spyResolver struct {
	calls int
	creds shadway.Credentials
	err   error
}

type spyEphemeralResolver struct {
	resolveCalls int
	inputs       map[string]string
	resolveErr   error
}

func (s *spyEphemeralResolver) ResolveEphemeral(_ context.Context, _ string) (map[string]string, error) {
	s.resolveCalls++
	return s.inputs, s.resolveErr
}

func (s *spyResolver) Resolve(_ context.Context, _ string) (shadway.Credentials, error) {
	s.calls++
	return s.creds, s.err
}

func allow() shadway.Decision { return shadway.Decision{Verdict: shadway.Allow, Reason: "allowed"} }

// --- Registry ----------------------------------------------------------------

func TestRegistry(t *testing.T) {
	t.Parallel()
	r := channel.NewRegistry()
	ch := &spyChannel{}

	if err := r.Bind("browser", ch); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if got, ok := r.Lookup("browser"); !ok || got != ch {
		t.Fatalf("Lookup(browser) = %v, %v; want the registered channel, true", got, ok)
	}
	if _, ok := r.Lookup("missing"); ok {
		t.Error("Lookup(missing) reported found")
	}

	if err := r.Bind("browser", &spyChannel{}); !errors.Is(err, channel.ErrDuplicateBinding) {
		t.Errorf("duplicate Bind error = %v, want ErrDuplicateBinding", err)
	}
	if err := r.Bind("", ch); err == nil {
		t.Error("empty capability: expected an error")
	}
	if err := r.Bind("nil", nil); err == nil {
		t.Error("nil channel: expected an error")
	}
}

// --- Proxy: the credential interlock -----------------------------------------

// TestProxyRefusesWithoutAllow is the security-critical case: for any verdict
// other than Allow, the proxy must neither read a credential nor invoke the
// channel.
func TestProxyRefusesWithoutAllow(t *testing.T) {
	t.Parallel()
	for _, verdict := range []shadway.Verdict{shadway.Deny, shadway.Pause} {
		t.Run(verdict.String(), func(t *testing.T) {
			t.Parallel()
			reg := channel.NewRegistry()
			ch := &spyChannel{}
			if err := reg.Bind("browser", ch); err != nil {
				t.Fatal(err)
			}
			res := &spyResolver{creds: shadway.Credentials{Secret: "s3cret"}}
			p, err := channel.NewProxy(reg, res)
			if err != nil {
				t.Fatal(err)
			}

			_, err = p.Execute(context.Background(), channel.ExecuteRequest{
				Capability:    "browser",
				Action:        shadway.Action{Name: "cancel"},
				Decision:      shadway.Decision{Verdict: verdict},
				CredentialRef: "cred-1",
			})
			if !errors.Is(err, channel.ErrNotAllowed) {
				t.Fatalf("error = %v, want ErrNotAllowed", err)
			}
			if res.calls != 0 {
				t.Errorf("resolver was called %d times for a %s verdict; a denied action must never read a credential", res.calls, verdict)
			}
			if ch.called {
				t.Error("channel was invoked for a non-Allow verdict")
			}
		})
	}
}

// --- Proxy: the happy path ---------------------------------------------------

func TestProxyResolvesAndRoutesOnAllow(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	ch := &spyChannel{result: shadway.Result{OK: true, Output: map[string]any{"confirmation": "ABC123"}}}
	if err := reg.Bind("browser", ch); err != nil {
		t.Fatal(err)
	}
	// The resolver returns a downstream handle in Ref (the shape used by a channel
	// that holds the credential itself), proving the proxy forwards whatever the
	// vault returns without interpreting it.
	res := &spyResolver{creds: shadway.Credentials{Ref: "deck-credential-xyz"}}
	p, err := channel.NewProxy(reg, res)
	if err != nil {
		t.Fatal(err)
	}

	action := shadway.Action{Name: "cancel", Params: map[string]any{"merchant": "hulu"}}
	got, err := p.Execute(context.Background(), channel.ExecuteRequest{
		Capability:     "browser",
		Action:         action,
		Decision:       allow(),
		CredentialRef:  "cred-1",
		IdempotencyKey: "exec:task-1:0:0",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !got.Result.OK || got.Result.Output["confirmation"] != "ABC123" {
		t.Errorf("result = %+v, want the channel's result", got)
	}
	if res.calls != 1 {
		t.Errorf("resolver calls = %d, want 1", res.calls)
	}
	if ch.gotAction.Name != "cancel" {
		t.Errorf("channel got action %q, want cancel", ch.gotAction.Name)
	}
	if ch.gotCreds.Ref != "deck-credential-xyz" {
		t.Errorf("channel got creds %+v, want the resolved handle", ch.gotCreds)
	}
	// The dedup token must reach the channel verbatim — it is the channel's only
	// means to make a replayed external effect exactly-once.
	if ch.gotKey != "exec:task-1:0:0" {
		t.Errorf("channel got idempotency key %q, want it forwarded verbatim", ch.gotKey)
	}
}

// TestProxyNoCredentialAction verifies that an action with no credential
// reference runs without ever consulting the resolver.
func TestProxyNoCredentialAction(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	ch := &spyChannel{result: shadway.Result{OK: true}}
	if err := reg.Bind("phone", ch); err != nil {
		t.Fatal(err)
	}
	res := &spyResolver{}
	p, err := channel.NewProxy(reg, res)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := p.Execute(context.Background(), channel.ExecuteRequest{
		Capability: "phone",
		Action:     shadway.Action{Name: "read_ivr"},
		Decision:   allow(),
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.calls != 0 {
		t.Errorf("resolver called %d times for a credential-free action; want 0", res.calls)
	}
	if !ch.called {
		t.Error("channel was not invoked")
	}
}

func TestProxyResolvesEphemeralInputAfterInterlocksAndClearsAfterExecution(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	ch := &spyChannel{result: shadway.Result{OK: true}}
	if err := reg.Bind("browser", ch); err != nil {
		t.Fatal(err)
	}
	inputs := &spyEphemeralResolver{inputs: map[string]string{"otp": "123456"}}
	proxy, err := channel.NewProxy(reg, nil, channel.WithEphemeralInputResolver(inputs))
	if err != nil {
		t.Fatal(err)
	}
	_, err = proxy.Execute(context.Background(), channel.ExecuteRequest{
		Capability: "browser", Action: shadway.Action{Name: "browser.submit_otp"},
		Decision: allow(), EphemeralInputRef: "apr_opaque",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if inputs.resolveCalls != 1 {
		t.Fatalf("ephemeral resolve calls = %d, want 1", inputs.resolveCalls)
	}
	if ch.gotInputs["otp"] != "123456" {
		t.Fatalf("channel input = %q, want 123456", ch.gotInputs["otp"])
	}
	if len(inputs.inputs) != 0 {
		t.Fatal("resolved input map was not cleared after execution")
	}
}

func TestProxyDoesNotResolveEphemeralInputBeforeAllow(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	ch := &spyChannel{}
	if err := reg.Bind("browser", ch); err != nil {
		t.Fatal(err)
	}
	inputs := &spyEphemeralResolver{inputs: map[string]string{"otp": "123456"}}
	proxy, err := channel.NewProxy(reg, nil, channel.WithEphemeralInputResolver(inputs))
	if err != nil {
		t.Fatal(err)
	}
	_, err = proxy.Execute(context.Background(), channel.ExecuteRequest{
		Capability: "browser", Action: shadway.Action{Name: "browser.submit_otp"},
		Decision: shadway.Decision{Verdict: shadway.Pause}, EphemeralInputRef: "apr_opaque",
	})
	if !errors.Is(err, channel.ErrNotAllowed) {
		t.Fatalf("error = %v, want ErrNotAllowed", err)
	}
	if inputs.resolveCalls != 0 || ch.called {
		t.Fatal("non-allowed action touched ephemeral input or channel")
	}
}

func TestProxyHumanApprovalClearsIntegrityButNotConfidentiality(t *testing.T) {
	vocab := shadway.MustVocabulary(shadway.ActionSpec{
		Name: "email.send", Effect: shadway.EffectWrite,
		Params: []shadway.ParamSpec{{Key: "to", Type: shadway.ParamString, Required: true}},
	})
	newProxy := func(t *testing.T) (*channel.Proxy, *spyChannel) {
		reg := channel.NewRegistry()
		ch := &spyChannel{result: shadway.Result{OK: true}}
		if err := reg.Bind("email", ch, channel.WithActions(vocab)); err != nil {
			t.Fatal(err)
		}
		proxy, err := channel.NewProxy(reg, nil)
		if err != nil {
			t.Fatal(err)
		}
		return proxy, ch
	}

	proxy, ch := newProxy(t)
	action := shadway.Action{Name: "email.send", Params: map[string]any{"to": "known@example.com"},
		Audience: []string{"known@example.com"}, ParamLabels: map[string]shadway.SecurityLabel{"to": {
			Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPublic,
		}}}
	if _, err := proxy.Execute(context.Background(), channel.ExecuteRequest{Capability: "email", Action: action,
		Decision: shadway.Decision{Verdict: shadway.Allow, Reason: "human_approved"}}); err != nil {
		t.Fatalf("approved integrity pause was refused: %v", err)
	}
	if !ch.called {
		t.Fatal("approved action did not execute")
	}

	proxy, ch = newProxy(t)
	action.ParamLabels["to"] = shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPrivate}
	if _, err := proxy.Execute(context.Background(), channel.ExecuteRequest{Capability: "email", Action: action,
		Decision: shadway.Decision{Verdict: shadway.Allow, Reason: "human_approved"}}); !errors.Is(err, channel.ErrNotAllowed) {
		t.Fatalf("private flow error = %v, want ErrNotAllowed", err)
	}
	if ch.called {
		t.Fatal("approval overrode confidentiality denial")
	}
}

// --- Proxy: error paths ------------------------------------------------------

func TestProxyErrorPaths(t *testing.T) {
	t.Parallel()

	t.Run("unbound capability", func(t *testing.T) {
		t.Parallel()
		p, _ := channel.NewProxy(channel.NewRegistry(), &spyResolver{})
		_, err := p.Execute(context.Background(), channel.ExecuteRequest{
			Capability: "nope",
			Action:     shadway.Action{Name: "x"},
			Decision:   allow(),
		})
		if !errors.Is(err, channel.ErrNotBound) {
			t.Fatalf("error = %v, want ErrNotBound", err)
		}
	})

	t.Run("credential ref with nil resolver", func(t *testing.T) {
		t.Parallel()
		reg := channel.NewRegistry()
		if err := reg.Bind("browser", &spyChannel{}); err != nil {
			t.Fatal(err)
		}
		p, _ := channel.NewProxy(reg, nil) // no resolver configured
		_, err := p.Execute(context.Background(), channel.ExecuteRequest{
			Capability:    "browser",
			Action:        shadway.Action{Name: "cancel"},
			Decision:      allow(),
			CredentialRef: "cred-1",
		})
		if err == nil {
			t.Fatal("expected an error when a credential is referenced without a resolver")
		}
	})

	t.Run("resolver failure propagates", func(t *testing.T) {
		t.Parallel()
		reg := channel.NewRegistry()
		ch := &spyChannel{}
		if err := reg.Bind("browser", ch); err != nil {
			t.Fatal(err)
		}
		sentinel := errors.New("vault unavailable")
		p, _ := channel.NewProxy(reg, &spyResolver{err: sentinel})
		_, err := p.Execute(context.Background(), channel.ExecuteRequest{
			Capability:    "browser",
			Action:        shadway.Action{Name: "cancel"},
			Decision:      allow(),
			CredentialRef: "cred-1",
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("error = %v, want it to wrap the resolver error", err)
		}
		if ch.called {
			t.Error("channel was invoked despite credential resolution failing")
		}
	})

	t.Run("nil registry rejected at construction", func(t *testing.T) {
		t.Parallel()
		if _, err := channel.NewProxy(nil, &spyResolver{}); err == nil {
			t.Fatal("expected an error for a nil registry")
		}
	})
}

// --- Proxy: reconciliation ----------------------------------------------------

// spyReconciler records the execution it was asked to judge and returns a
// scripted observation. It asserts the reconciler's contract inputs: the same
// execution (with resolved credential) the channel got, the transport result,
// and the channel error when one occurred.
type spyReconciler struct {
	calls  int
	gotEx  shadway.Execution
	gotRes shadway.Result
	gotErr error
	obs    shadway.Observation
	err    error
}

func (s *spyReconciler) Reconcile(_ context.Context, ex shadway.Execution, transport shadway.Result, execErr error) (shadway.Observation, error) {
	s.calls++
	s.gotEx = ex
	s.gotRes = transport
	s.gotErr = execErr
	return s.obs, s.err
}

// reconProxy builds a proxy with one "email" binding carrying the given
// channel, reconciler, and policy.
func reconProxy(t *testing.T, ch shadway.Channel, rec shadway.Reconciler, policy shadway.VerificationPolicy) *channel.Proxy {
	t.Helper()
	reg := channel.NewRegistry()
	opts := []channel.BindOption{}
	if rec != nil {
		opts = append(opts, channel.WithReconciler(rec))
	}
	opts = append(opts, channel.WithVerification(policy))
	if err := reg.Bind("email", ch, opts...); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	p, err := channel.NewProxy(reg, &spyResolver{creds: shadway.Credentials{Secret: "mail-secret"}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func sendReq() channel.ExecuteRequest {
	return channel.ExecuteRequest{
		Capability:    "email",
		Action:        shadway.Action{Name: "email.send"},
		Decision:      allow(),
		CredentialRef: "cred-mail",
	}
}

// TestBindRejectsPolicyWithoutReconciler: a verification promise with nothing
// to keep it must fail at the composition root.
func TestBindRejectsPolicyWithoutReconciler(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	err := reg.Bind("email", &spyChannel{}, channel.WithVerification(shadway.VerifyReadAfterWrite))
	if err == nil {
		t.Fatal("Bind accepted VerifyReadAfterWrite with no reconciler")
	}
}

// TestIndeterminateFailureIsReconciled is the exit criterion's core: a timeout
// (the channel honestly saying "I don't know if it landed") triggers the
// checker, and the checker's confirmation rides back with the transport
// result. The reconciler must receive the SAME resolved credential the channel
// did — checking the Sent folder needs the mailbox access sending did.
func TestIndeterminateFailureIsReconciled(t *testing.T) {
	t.Parallel()
	ch := &spyChannel{result: shadway.Result{OK: false, Err: "interaction_timeout", Indeterminate: true}}
	rec := &spyReconciler{obs: shadway.Observation{
		Status:   shadway.ObservationConfirmed,
		Evidence: "sent/msg-42",
		Output:   map[string]any{"message_id": "msg-42"},
	}}
	p := reconProxy(t, ch, rec, shadway.VerifyNone)

	out, err := p.Execute(context.Background(), sendReq())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if rec.calls != 1 {
		t.Fatalf("reconciler ran %d times, want 1", rec.calls)
	}
	if rec.gotEx.Credentials.Secret != "mail-secret" {
		t.Error("reconciler did not receive the resolved credential")
	}
	if !rec.gotRes.Indeterminate || rec.gotErr != nil {
		t.Errorf("reconciler inputs = (%+v, %v), want the indeterminate transport result and nil error", rec.gotRes, rec.gotErr)
	}
	if out.Result.OK || out.Result.Err != "interaction_timeout" {
		t.Errorf("transport result was altered: %+v — executed and reconciled must stay separate", out.Result)
	}
	if out.Observation == nil || out.Observation.Status != shadway.ObservationConfirmed {
		t.Errorf("observation = %+v, want the confirmation", out.Observation)
	}
}

// TestDefinitiveFailureIsNotReconciled: an effect that certainly did not
// happen (auth rejected) has nothing to find out.
func TestDefinitiveFailureIsNotReconciled(t *testing.T) {
	t.Parallel()
	ch := &spyChannel{result: shadway.Result{OK: false, Err: "auth_failed"}}
	rec := &spyReconciler{}
	p := reconProxy(t, ch, rec, shadway.VerifyNone)

	out, err := p.Execute(context.Background(), sendReq())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if rec.calls != 0 {
		t.Error("a definitive failure must not be reconciled")
	}
	if out.Observation != nil {
		t.Error("no observation expected")
	}
}

// TestCleanSuccessPolicyMatrix: VerifyNone trusts a clean success;
// VerifyReadAfterWrite checks it.
func TestCleanSuccessPolicyMatrix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		policy    shadway.VerificationPolicy
		wantCalls int
	}{
		{shadway.VerifyNone, 0},
		{shadway.VerifyReadAfterWrite, 1},
	} {
		t.Run(tc.policy.String(), func(t *testing.T) {
			t.Parallel()
			ch := &spyChannel{result: shadway.Result{OK: true}}
			rec := &spyReconciler{obs: shadway.Observation{Status: shadway.ObservationConfirmed}}
			p := reconProxy(t, ch, rec, tc.policy)
			out, err := p.Execute(context.Background(), sendReq())
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if rec.calls != tc.wantCalls {
				t.Errorf("reconciler ran %d times under %s, want %d", rec.calls, tc.policy, tc.wantCalls)
			}
			if (out.Observation != nil) != (tc.wantCalls == 1) {
				t.Errorf("observation presence mismatch: %+v", out.Observation)
			}
		})
	}
}

// TestChannelErrorWithReconcilerIsRecovered: a transport error stops being
// fatal the moment something can go look. Without a reconciler it propagates
// exactly as before.
func TestChannelErrorWithReconcilerIsRecovered(t *testing.T) {
	t.Parallel()
	boom := errors.New("connection reset")

	t.Run("with reconciler", func(t *testing.T) {
		t.Parallel()
		ch := &spyChannel{err: boom}
		rec := &spyReconciler{obs: shadway.Observation{Status: shadway.ObservationRefuted, Evidence: "no message in sent"}}
		p := reconProxy(t, ch, rec, shadway.VerifyNone)
		out, err := p.Execute(context.Background(), sendReq())
		if err != nil {
			t.Fatalf("Execute returned %v; a checkable transport error must be recovered", err)
		}
		if !errors.Is(rec.gotErr, boom) {
			t.Error("reconciler did not receive the transport error")
		}
		if out.Result.OK || !out.Result.Indeterminate || out.Result.Err != "execution_error" {
			t.Errorf("recovered result = %+v, want indeterminate execution_error", out.Result)
		}
		if out.Observation == nil || out.Observation.Status != shadway.ObservationRefuted {
			t.Errorf("observation = %+v", out.Observation)
		}
	})
	t.Run("without reconciler", func(t *testing.T) {
		t.Parallel()
		ch := &spyChannel{err: boom}
		reg := channel.NewRegistry()
		if err := reg.Bind("email", ch); err != nil {
			t.Fatal(err)
		}
		p, err := channel.NewProxy(reg, &spyResolver{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Execute(context.Background(), sendReq()); !errors.Is(err, boom) {
			t.Errorf("err = %v, want the channel error to propagate unchanged", err)
		}
	})
}

// TestBrokenReconcilerDegradesToUnknown: a failing checker must not kill the
// run — "we still don't know" is the truthful account, with the failure as
// evidence.
func TestBrokenReconcilerDegradesToUnknown(t *testing.T) {
	t.Parallel()
	ch := &spyChannel{result: shadway.Result{OK: false, Err: "timeout", Indeterminate: true}}
	rec := &spyReconciler{err: errors.New("imap unreachable")}
	p := reconProxy(t, ch, rec, shadway.VerifyNone)

	out, err := p.Execute(context.Background(), sendReq())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out.Observation == nil || out.Observation.Status != shadway.ObservationUnknown {
		t.Fatalf("observation = %+v, want unknown", out.Observation)
	}
	if out.Observation.Evidence == "" {
		t.Error("degraded observation must carry the reconciler failure as evidence")
	}
}
