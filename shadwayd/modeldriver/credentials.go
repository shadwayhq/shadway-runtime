package modeldriver

import "context"

// CredentialSelector selects the credential-bearing driver for this tenant and
// vendor. A nil driver means the account has never selected a customer key.
// A selected key that is revoked, inaccessible or invalid must return an error;
// callers must never interpret that error as permission to use managed funding.
type CredentialSelector func(context.Context, string) (Driver, error)

type credentialDriver struct {
	vendor           string
	managed          Driver
	selectCredential CredentialSelector
}

var (
	_ Driver          = credentialDriver{}
	_ FeatureReporter = credentialDriver{}
)

// SelectCredentials wraps every registered vendor while preserving the registry's
// existing model capabilities. Selection runs for every physical call, so key
// rotation and revocation take effect without a process-local credential cache.
func SelectCredentials(inner *Registry, selector CredentialSelector) *Registry {
	if selector == nil {
		return inner
	}
	wrapped := NewRegistry()
	for vendor, driver := range inner.drivers {
		wrapped.Register(vendor, credentialDriver{vendor: vendor, managed: driver, selectCredential: selector})
	}
	return wrapped
}

func (d credentialDriver) Plan(ctx context.Context, request Request) (Completion, error) {
	driver, err := d.selectCredential(ctx, d.vendor)
	if err != nil {
		return Completion{}, err
	}
	owner := "customer"
	if driver == nil {
		// The policy check saw a connection, but it can be revoked before this
		// lookup. Without this, a customer-keys-only workspace would be billed
		// on Shadway's key in that window.
		if customerOnly(ctx) {
			return Completion{}, NewPolicyError(CodeCustomerKeyRequired)
		}
		driver = d.managed
		owner = "shadway"
	}
	completion, err := driver.Plan(ctx, request)
	completion.CredentialOwner = owner
	return completion, err
}

func (d credentialDriver) SupportsFeature(model string, feature Feature) bool {
	reporter, ok := d.managed.(FeatureReporter)
	return ok && reporter.SupportsFeature(model, feature)
}

// Owner identifies the actual payer of the selected credentials. Unwrapped
// managed drivers retain their historical default; a customer selection always
// stamps the completion, including completions accompanying an error.
func (c Completion) Owner() string {
	if c.CredentialOwner == "" {
		return "shadway"
	}
	return c.CredentialOwner
}
