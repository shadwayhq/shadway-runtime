package config

import (
	"testing"
)

func TestValidateRequiresFieldsPerMode(t *testing.T) {
	base := Config{
		RunMode:           RunModeBoth,
		AppDatabaseURL:    "postgres://app",
		SystemDatabaseURL: "postgres://sys",
		SigningSeed:       "seed",
		WebhookMasterKey:  "key",
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("a complete config should validate: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(Config) Config
		wantOK bool
	}{
		{"unknown run mode", func(c Config) Config { c.RunMode = "half"; return c }, false},
		{"missing app db", func(c Config) Config { c.AppDatabaseURL = ""; return c }, false},
		{"api needs signing seed", func(c Config) Config { c.SigningSeed = ""; return c }, false},
		{"api needs webhook key", func(c Config) Config { c.WebhookMasterKey = ""; return c }, false},
		{"worker needs system db", func(c Config) Config { c.SystemDatabaseURL = ""; return c }, false},
		// A worker verifies each mandate's signed authority on load, so it needs the
		// signing seed too — even though it serves no API and signs nothing itself.
		{"worker needs signing seed", func(c Config) Config {
			c.RunMode = RunModeWorker
			c.SigningSeed = ""
			return c
		}, false},
		// A worker opens and removes encrypted one-shot approval input at the
		// execution boundary, so it needs the application encryption key too.
		{"worker-only without webhook key", func(c Config) Config {
			c.RunMode = RunModeWorker
			c.WebhookMasterKey = ""
			return c
		}, false},
		// An API-only process needs no system database, since it runs no worker.
		{"api-only without system db", func(c Config) Config {
			c.RunMode = RunModeAPI
			c.SystemDatabaseURL = ""
			return c
		}, true},
		{"negative operation concurrency", func(c Config) Config { c.OperationConcurrency = -1; return c }, false},
		{"negative operation org cap", func(c Config) Config { c.OperationOrgCap = -1; return c }, false},
		{"negative ingress drain concurrency", func(c Config) Config { c.IngressDrainConcurrency = -1; return c }, false},
		{"negative ingress org rate", func(c Config) Config { c.IngressOrgPerSecond = -1; return c }, false},
		// Zero leaves the runner to its own default and disables the org cap.
		{"zero operation knobs", func(c Config) Config { c.OperationConcurrency, c.OperationOrgCap = 0, 0; return c }, true},
		// The protected key provider must be known, and gcpkms must name its key.
		{"unknown key provider", func(c Config) Config { c.ProtectedKeyProvider = "vault"; return c }, false},
		{"gcpkms needs a key", func(c Config) Config {
			c.ProtectedKeyProvider = "gcpkms"
			c.ProtectedDatabaseURL = "postgres://prot"
			return c
		}, false},
		{"gcpkms needs an isolated db", func(c Config) Config {
			c.ProtectedKeyProvider = "gcpkms"
			c.ProtectedKMSKey = "projects/p/locations/l/keyRings/r/cryptoKeys/k"
			return c
		}, false},
		{"gcpkms with a key and isolated db", func(c Config) Config {
			c.ProtectedKeyProvider = "gcpkms"
			c.ProtectedKMSKey = "projects/p/locations/l/keyRings/r/cryptoKeys/k"
			c.ProtectedDatabaseURL = "postgres://prot"
			return c
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.mutate(base).Validate()
			if tc.wantOK && err != nil {
				t.Errorf("want valid, got %v", err)
			}
			if !tc.wantOK && err == nil {
				t.Errorf("want invalid, got nil")
			}
		})
	}
}

func TestHTTPAddr(t *testing.T) {
	t.Run("explicit address wins", func(t *testing.T) {
		t.Setenv("SHADWAYD_HTTP_ADDR", "127.0.0.1:9000")
		t.Setenv("PORT", "7777")
		if got := httpAddr(); got != "127.0.0.1:9000" {
			t.Fatalf("httpAddr() = %q, want explicit address", got)
		}
	})
	t.Run("platform port", func(t *testing.T) {
		t.Setenv("SHADWAYD_HTTP_ADDR", "")
		t.Setenv("PORT", "7777")
		if got := httpAddr(); got != ":7777" {
			t.Fatalf("httpAddr() = %q, want platform port", got)
		}
	})
	t.Run("local default", func(t *testing.T) {
		t.Setenv("SHADWAYD_HTTP_ADDR", "")
		t.Setenv("PORT", "")
		if got := httpAddr(); got != ":8080" {
			t.Fatalf("httpAddr() = %q, want local default", got)
		}
	})
}

func TestAdmissionConfiguration(t *testing.T) {
	base := Config{RunMode: RunModeAPI, AppDatabaseURL: "postgres://app", SigningSeed: "seed", WebhookMasterKey: "key", ClerkJWTKey: "public-key", ClerkSecretKey: "secret", ClerkAuthorizedParties: []string{"https://shadway.com"}, AdmissionProxyKey: "01234567890123456789012345678901", AdmissionSiteURL: "https://shadway.com", RegistrationMode: "invite_only"}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, valid := range []func(*Config){
		func(c *Config) { c.AdmissionDefaultPlan = "sandbox" },
		func(c *Config) { c.AdmissionDefaultPlan = "none" },
		func(c *Config) { c.AdmissionDefaultPlan = "developer" },
		func(c *Config) {
			c.MailboxReturnURLOrigins = []string{"https://app.shadway.com", "http://localhost:3000"}
		},
		func(c *Config) { c.AppBaseURL = "https://app.shadway.com" },
		func(c *Config) { c.AppBaseURL = "http://localhost:3000" },
		func(c *Config) {
			c.CORSAllowedOrigins = []string{"https://app.staging.shadway.com", "http://localhost:3000"}
		},
		func(c *Config) { c.ThreadModel, c.ThreadExecutionModel = "openrouter/chat", "openrouter/agent" },
	} {
		c := base
		valid(&c)
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, mutate := range []func(*Config){func(c *Config) { c.RegistrationMode = "unknown" }, func(c *Config) { c.AdmissionProxyKey = "short" }, func(c *Config) { c.ClerkSecretKey = "" }, func(c *Config) { c.AdmissionSiteURL = "https://shadway.com/path" }, func(c *Config) { c.AdmissionSiteURL = "http://shadway.com" },
		func(c *Config) { c.AdmissionDefaultPlan = "enterprise" },
		func(c *Config) { c.MailboxReturnURLOrigins = []string{"https://app.shadway.com/"} },
		func(c *Config) { c.MailboxReturnURLOrigins = []string{"https://App.shadway.com"} },
		func(c *Config) { c.MailboxReturnURLOrigins = []string{"app.shadway.com"} },
		func(c *Config) { c.AppBaseURL = "https://app.shadway.com/dashboard" },
		func(c *Config) { c.AppBaseURL = "app.shadway.com" },
		func(c *Config) { c.CORSAllowedOrigins = []string{"https://app.shadway.com/"} },
		func(c *Config) { c.CORSAllowedOrigins = []string{"*"} },
		func(c *Config) { c.ThreadModel = "openrouter/chat" },
	} {
		c := base
		mutate(&c)
		if c.Validate() == nil {
			t.Fatal("invalid admission configuration accepted")
		}
	}
}

func TestValidateBrowserDriver(t *testing.T) {
	cases := []struct {
		name    string
		driver  string
		url     string
		token   string
		wantErr bool
	}{
		{name: "default is pixel", driver: ""},
		{name: "pixel", driver: BrowserDriverPixel},
		{name: "dom with sidecar", driver: BrowserDriverDOM, url: "http://127.0.0.1:8095", token: "t"},
		{name: "dom without sidecar", driver: BrowserDriverDOM, wantErr: true},
		{name: "unknown driver", driver: "vision", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{
				RunMode: RunModeBoth, AppDatabaseURL: "postgres://app", SystemDatabaseURL: "postgres://sys",
				SigningSeed: "seed", WebhookMasterKey: "key",
			}
			c.BrowserDriver, c.BrowserdURL, c.BrowserdToken = tc.driver, tc.url, tc.token
			if err := c.Validate(); (err != nil) != tc.wantErr {
				t.Fatalf("Validate() = %v, want error %t", err, tc.wantErr)
			}
		})
	}
}

// TestOperationRunnerEnv proves the operation runner's concurrency and per-org
// cap are read from the environment, with defaults sized for a dedicated worker.
func TestOperationRunnerEnv(t *testing.T) {
	cases := []struct {
		name            string
		concurrency     string
		orgCap          string
		wantConcurrency int
		wantOrgCap      int
	}{
		{name: "defaults", wantConcurrency: DefaultOperationConcurrency, wantOrgCap: DefaultOperationOrgCap},
		{name: "overrides", concurrency: "64", orgCap: "8", wantConcurrency: 64, wantOrgCap: 8},
		{name: "cap disabled", orgCap: "0", wantConcurrency: DefaultOperationConcurrency, wantOrgCap: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHADWAYD_APP_DATABASE_URL", "postgres://app")
			t.Setenv("SHADWAYD_SYSTEM_DATABASE_URL", "postgres://sys")
			t.Setenv("SHADWAYD_SIGNING_SEED", "seed")
			t.Setenv("SHADWAYD_WEBHOOK_MASTER_KEY", "key")
			t.Setenv("SHADWAYD_OPERATION_CONCURRENCY", tc.concurrency)
			t.Setenv("SHADWAYD_OPERATION_ORG_CAP", tc.orgCap)
			c, err := Load()
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if c.OperationConcurrency != tc.wantConcurrency || c.OperationOrgCap != tc.wantOrgCap {
				t.Fatalf("concurrency, org cap = %d, %d; want %d, %d",
					c.OperationConcurrency, c.OperationOrgCap, tc.wantConcurrency, tc.wantOrgCap)
			}
		})
	}
}

// TestConnectionsPerProcess proves the per-process connection count tracks the
// pools and listeners each run mode actually opens, and that the default
// both-mode process fits a rolling deploy on a 50-connection instance.
func TestConnectionsPerProcess(t *testing.T) {
	cases := []struct {
		name   string
		mode   RunMode
		app    int32
		system int32
		want   int
	}{
		// app 8 + protected 4 + stream listener 1 + system 8 + readiness 1
		// + admission listener 1 + control listener 1
		{name: "both defaults", mode: RunModeBoth, want: 24},
		{name: "api only", mode: RunModeAPI, app: 20, want: 20 + 4 + 1},
		{name: "worker only", mode: RunModeWorker, app: 16, system: 12, want: 16 + 4 + 12 + 1 + 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{RunMode: tc.mode, AppDBMaxConns: tc.app, SystemDBMaxConns: tc.system}
			if got := c.ConnectionsPerProcess(); got != tc.want {
				t.Fatalf("ConnectionsPerProcess = %d, want %d", got, tc.want)
			}
		})
	}
	if both := (Config{RunMode: RunModeBoth}).ConnectionsPerProcess(); 2*both > 50 {
		t.Fatalf("two default processes hold %d connections, over a small instance's 50", 2*both)
	}
}

// TestValidatePoolSettings proves pool knobs are checked at boot, including the
// optional per-process budget.
func TestValidatePoolSettings(t *testing.T) {
	base := Config{
		RunMode: RunModeBoth, AppDatabaseURL: "postgres://app", SystemDatabaseURL: "postgres://sys",
		SigningSeed: "seed", WebhookMasterKey: "key",
	}
	cases := []struct {
		name   string
		mutate func(*Config)
		wantOK bool
	}{
		{name: "defaults", mutate: func(*Config) {}, wantOK: true},
		{name: "budget fits", mutate: func(c *Config) { c.DBConnectionBudget = 24 }, wantOK: true},
		{name: "budget exceeded", mutate: func(c *Config) { c.DBConnectionBudget = 23 }, wantOK: false},
		{name: "min above max", mutate: func(c *Config) { c.AppDBMinConns = 9 }, wantOK: false},
		{name: "negative min", mutate: func(c *Config) { c.AppDBMinConns = -1 }, wantOK: false},
		{name: "negative idle", mutate: func(c *Config) { c.DBMaxConnIdleTime = -1 }, wantOK: false},
		{name: "negative budget", mutate: func(c *Config) { c.DBConnectionBudget = -1 }, wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mutate(&c)
			if err := c.Validate(); (err == nil) != tc.wantOK {
				t.Fatalf("Validate = %v, want ok %v", err, tc.wantOK)
			}
		})
	}
}

// TestIngressEnv proves the async ingress knobs are read from the environment,
// with the inbox on by default so the edge answers without routing inline.
func TestIngressEnv(t *testing.T) {
	cases := []struct {
		name        string
		async, rate string
		wantAsync   bool
		wantRate    int
	}{
		{name: "defaults", wantAsync: true, wantRate: 50},
		{name: "inline routing", async: "false", wantAsync: false, wantRate: 50},
		{name: "no tenant limit", rate: "0", wantAsync: true, wantRate: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHADWAYD_APP_DATABASE_URL", "postgres://app")
			t.Setenv("SHADWAYD_SYSTEM_DATABASE_URL", "postgres://sys")
			t.Setenv("SHADWAYD_SIGNING_SEED", "seed")
			t.Setenv("SHADWAYD_WEBHOOK_MASTER_KEY", "key")
			t.Setenv("SHADWAYD_INGRESS_ASYNC", tc.async)
			t.Setenv("SHADWAYD_INGRESS_ORG_RPS", tc.rate)
			c, err := Load()
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if c.IngressAsync != tc.wantAsync || c.IngressOrgPerSecond != tc.wantRate || c.IngressDrainConcurrency != 8 {
				t.Fatalf("async, rate, concurrency = %v, %d, %d; want %v, %d, 8",
					c.IngressAsync, c.IngressOrgPerSecond, c.IngressDrainConcurrency, tc.wantAsync, tc.wantRate)
			}
		})
	}
}
