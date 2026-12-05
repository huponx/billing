// Package appconfig is the environment configuration of the billing service.
package appconfig

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/huponx/gocommon/config"
)

// Billing is the configuration of the gRPC server. Every variable has the prefix BILLING_ except the shared blocks of
// gocommon (HOST, PORT, LOG_*, POSTGRES_*, REDIS_*, METRICS_ADDR).
type Billing struct {
	config.Log
	config.Postgres
	// REDIS_*: the bus of the realtime events. Optional at runtime: without a reachable Redis billing works, only the
	// other devices do not learn of a change at once.
	config.Redis
	config.Metrics
	// GRPCTLS: the certificate billing serves gRPC with and the CA it trusts when it dials the other services securely.
	config.GRPCTLS
	// Audit: where the events of this API are recorded (AUDIT_ADDR; empty switches auditing off).
	config.Audit

	Host            string        `env:"HOST" envDefault:"0.0.0.0"`
	Port            int           `env:"PORT" envDefault:"9096"`
	ShutdownTimeout time.Duration `env:"SHUTDOWN_TIMEOUT" envDefault:"15s"`

	// Issuer, JWKSURL and AuthAudience verify the tokens identity issues for this service.
	Issuer       string `env:"BILLING_ISSUER,required"`
	JWKSURL      string `env:"BILLING_JWKS_URL,required"`
	AuthAudience string `env:"BILLING_AUTH_AUDIENCE" envDefault:"billing"`

	// The client of this service at identity: it exchanges the token of a request for the audiences below (RFC 8693) and
	// asks for service tokens (finance events, permission registration).
	TokenURL     string `env:"BILLING_TOKEN_URL,required"`
	ClientID     string `env:"BILLING_CLIENT_ID,required"`
	ClientSecret string `env:"BILLING_CLIENT_SECRET,required"`

	// The workspace service tells who belongs to a workspace; required: nobody may enter a workspace unchecked.
	WorkspaceAddr     string        `env:"BILLING_WORKSPACE_ADDR,required"`
	WorkspaceInsecure bool          `env:"BILLING_WORKSPACE_INSECURE" envDefault:"true"`
	WorkspaceAudience string        `env:"BILLING_WORKSPACE_AUDIENCE" envDefault:"workspace"`
	MembershipTTL     time.Duration `env:"BILLING_MEMBERSHIP_TTL" envDefault:"10s"`

	// Finance owns the money: accounts, categories and the transaction of a payment. The calls of a user carry the
	// exchanged token of the request, the events and the reconciliation carry the token of the service.
	FinanceAddr     string        `env:"BILLING_FINANCE_ADDR,required"`
	FinanceInsecure bool          `env:"BILLING_FINANCE_INSECURE" envDefault:"true"`
	FinanceAudience string        `env:"BILLING_FINANCE_AUDIENCE" envDefault:"finance"`
	FinanceTimeout  time.Duration `env:"BILLING_FINANCE_TIMEOUT" envDefault:"10s"`

	// IntegrationAddr is the integration service, followed for the invoices of the providers (consumer `bill`), called as
	// the service itself. Empty: no integration poll, a warning is logged.
	IntegrationAddr      string        `env:"BILLING_INTEGRATION_ADDR"`
	IntegrationInsecure  bool          `env:"BILLING_INTEGRATION_INSECURE" envDefault:"true"`
	IntegrationAudience  string        `env:"BILLING_INTEGRATION_AUDIENCE" envDefault:"integration"`
	IntegrationPollEvery time.Duration `env:"BILLING_INTEGRATION_POLL_EVERY" envDefault:"30s"`
	// IntegrationReconcileEvery is how often the cursor is checked against the log the service still keeps.
	IntegrationReconcileEvery time.Duration `env:"BILLING_INTEGRATION_RECONCILE_EVERY" envDefault:"24h"`

	// IdentityAddr is where the permissions of this service are registered (permissions.proto), as the service itself
	// (a client with the role service_registrar). Empty: not registered, a warning is logged.
	IdentityAddr           string        `env:"BILLING_IDENTITY_ADDR"`
	IdentityInsecure       bool          `env:"BILLING_IDENTITY_INSECURE" envDefault:"true"`
	IdentityAudience       string        `env:"BILLING_IDENTITY_AUDIENCE" envDefault:"identity"`
	PermissionsSyncTimeout time.Duration `env:"PERMISSIONS_SYNC_TIMEOUT" envDefault:"2m"`

	// Courier sends the notifications; empty target = billing sends none.
	CourierTarget    string `env:"BILLING_COURIER_TARGET"`
	CourierTokenFile string `env:"BILLING_COURIER_TOKEN_FILE"`
	CourierInsecure  bool   `env:"BILLING_COURIER_INSECURE" envDefault:"true"`
	// WebOrigin is what the links of the notifications start with (https://bill.example.com).
	WebOrigin string `env:"BILLING_WEB_ORIGIN"`

	// The background worker (internal/worker).
	WorkerEnabled    bool          `env:"BILLING_WORKER_ENABLED" envDefault:"true"`
	GenerateEvery    time.Duration `env:"BILLING_GENERATE_EVERY" envDefault:"1h"`
	NotifyEvery      time.Duration `env:"BILLING_NOTIFY_EVERY" envDefault:"1h"`
	FinancePollEvery time.Duration `env:"BILLING_FINANCE_POLL_EVERY" envDefault:"30s"`
	ReconcileEvery   time.Duration `env:"BILLING_RECONCILE_EVERY" envDefault:"24h"`
	// KeyPurgeEvery is how often the idempotency keys older than 7 days are deleted.
	KeyPurgeEvery time.Duration `env:"BILLING_KEY_PURGE_EVERY" envDefault:"1h"`
	// UserPurgeEvery is how often the data of deleted accounts is purged (needs BILLING_IDENTITY_ADDR).
	UserPurgeEvery time.Duration `env:"BILLING_USER_PURGE_EVERY" envDefault:"10m"`
	// OrphanSweepEvery is how often the rows of workspaces that no longer exist are removed (a delete that stopped half
	// way, a page that kept a deleted workspace alive for a moment); 0 turns the sweep off. Needs the workspace
	// directory.
	OrphanSweepEvery time.Duration `env:"BILLING_ORPHAN_SWEEP_EVERY" envDefault:"6h"`
	// AuditRetention is how long the activity trail ("recent activity") is kept; 0 keeps it for ever.
	AuditRetention time.Duration `env:"BILLING_AUDIT_RETENTION" envDefault:"8760h"`
}

// Addr is the gRPC listen address.
func (c Billing) Addr() string { return fmt.Sprintf("%s:%d", c.Host, c.Port) }

// IsLocal reports a local development run (reflection on, http JWKS allowed).
func (c Billing) IsLocal() bool { return strings.EqualFold(c.Env, "local") }

func httpURL(name, v string) error {
	if u, err := url.Parse(v); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%s must be an http(s) URL, got %q", name, v)
	}
	return nil
}

// Validate rejects settings that would start the service unsafely or uselessly.
func (c Billing) Validate() error {
	if err := config.ValidatePort(c.Port); err != nil {
		return err
	}
	if strings.TrimSpace(c.AuthAudience) == "" || strings.TrimSpace(c.WorkspaceAudience) == "" || strings.TrimSpace(c.FinanceAudience) == "" {
		return fmt.Errorf("BILLING_AUTH_AUDIENCE, BILLING_WORKSPACE_AUDIENCE and BILLING_FINANCE_AUDIENCE must not be blank")
	}
	if !c.IsLocal() && !strings.HasPrefix(c.Issuer, "https://") {
		return fmt.Errorf("BILLING_ISSUER must be https outside ENV=local")
	}
	if err := httpURL("BILLING_JWKS_URL", c.JWKSURL); err != nil {
		return err
	}
	if err := httpURL("BILLING_TOKEN_URL", c.TokenURL); err != nil {
		return err
	}
	if c.IdentityAddr != "" && strings.TrimSpace(c.IdentityAudience) == "" {
		return fmt.Errorf("BILLING_IDENTITY_AUDIENCE must not be blank")
	}
	if c.MembershipTTL < 0 || c.MembershipTTL > time.Minute {
		return fmt.Errorf("BILLING_MEMBERSHIP_TTL must be between 0 and 1m (a removed member keeps access for that long)")
	}
	if c.FinanceTimeout < time.Second || c.FinanceTimeout > time.Minute {
		return fmt.Errorf("BILLING_FINANCE_TIMEOUT must be between 1s and 1m")
	}
	if c.KeyPurgeEvery < time.Minute {
		return fmt.Errorf("BILLING_KEY_PURGE_EVERY must be at least 1m")
	}
	if c.UserPurgeEvery < time.Minute {
		return fmt.Errorf("BILLING_USER_PURGE_EVERY must be at least 1m")
	}
	if c.OrphanSweepEvery != 0 && c.OrphanSweepEvery < 10*time.Minute {
		return fmt.Errorf("BILLING_ORPHAN_SWEEP_EVERY must be 0 (off) or at least 10m")
	}
	if c.AuditRetention != 0 && c.AuditRetention < 24*time.Hour {
		return fmt.Errorf("BILLING_AUDIT_RETENTION must be 0 (keep for ever) or at least 24h")
	}
	if c.GenerateEvery < time.Minute || c.NotifyEvery < time.Minute || c.ReconcileEvery < time.Minute {
		return fmt.Errorf("BILLING_GENERATE_EVERY, BILLING_NOTIFY_EVERY and BILLING_RECONCILE_EVERY must be at least 1m")
	}
	if c.FinancePollEvery < time.Second {
		return fmt.Errorf("BILLING_FINANCE_POLL_EVERY must be at least 1s")
	}
	if c.IntegrationAddr != "" && strings.TrimSpace(c.IntegrationAudience) == "" {
		return fmt.Errorf("BILLING_INTEGRATION_AUDIENCE must not be blank")
	}
	if c.IntegrationPollEvery < time.Second {
		return fmt.Errorf("BILLING_INTEGRATION_POLL_EVERY must be at least 1s")
	}
	if c.IntegrationReconcileEvery < time.Minute {
		return fmt.Errorf("BILLING_INTEGRATION_RECONCILE_EVERY must be at least 1m")
	}
	return nil
}
