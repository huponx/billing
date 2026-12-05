package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/huponx/billing/internal/appconfig"
	"github.com/huponx/billing/internal/audit"
	"github.com/huponx/billing/internal/notify"
	"github.com/huponx/billing/internal/service"
	"github.com/huponx/billing/internal/store"
	"github.com/huponx/billing/internal/worker"
	"github.com/huponx/gocommon/auditclient"
	"github.com/huponx/gocommon/config"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/grpcclient"
	"github.com/huponx/gocommon/grpcserver"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/integrationclient"
	"github.com/huponx/gocommon/jwtx"
	"github.com/huponx/gocommon/logging"
	gometrics "github.com/huponx/gocommon/metrics"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/permsync"
	"github.com/huponx/gocommon/realtime"
	"github.com/huponx/gocommon/tlsconfig"
	"github.com/huponx/gocommon/tokenexchange"
	"github.com/huponx/gocommon/workspaceclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	identityv1 "github.com/huponx/protogen/go/identity/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

func main() {
	cfg := config.MustLoad[appconfig.Billing]()
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	log, err := logging.New(logging.Config{Level: cfg.Level, Encoding: cfg.Encoding, Service: serviceName(cfg.Service), Env: cfg.Env})
	if err != nil {
		panic(err)
	}
	defer logging.Sync(log)

	reg := gometrics.NewRegistry()
	rpc := gometrics.NewRPC(reg)
	defer gometrics.Serve(cfg.MetricsAddr, reg, log)()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.New(ctx, cfg.Postgres.URL())
	if err != nil {
		log.Fatal("postgres", zap.Error(err))
	}
	defer st.Close()

	// realtime events between the devices and replicas; without Redis billing still serves, it just does not push
	bus, err := realtime.New(ctx, cfg.Redis.URL())
	if err != nil {
		log.Warn("realtime is off: redis is not reachable", zap.Error(err))
		bus = nil
	}
	defer bus.Close()

	// gRPC API: the JWTs identity issues for this service (aud billing), exchanged by gatekeeper
	jwksClient, err := tlsconfig.HTTPClientForURL(cfg.JWKSURL, cfg.ClientTLS(), 5*time.Second)
	if err != nil {
		log.Fatal("jwks tls", zap.Error(err))
	}
	keys, err := jwtx.NewRemoteKeySet(jwtx.RemoteKeySetConfig{URL: cfg.JWKSURL, HTTPClient: jwksClient})
	if err != nil {
		log.Fatal("jwks", zap.Error(err))
	}
	verifier, err := jwtx.NewVerifier(jwtx.VerifierConfig{Issuer: cfg.Issuer, Audience: cfg.AuthAudience, Keys: keys})
	if err != nil {
		log.Fatal("jwt verifier", zap.Error(err))
	}

	// the token exchange: calls on behalf of the user of the request (workspace, finance) and as the service itself
	tokenClient, err := tlsconfig.HTTPClientForURL(cfg.TokenURL, cfg.ClientTLS(), 5*time.Second)
	if err != nil {
		log.Fatal("token endpoint tls", zap.Error(err))
	}
	exch, err := tokenexchange.New(tokenexchange.Config{TokenURL: cfg.TokenURL, ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, HTTPClient: tokenClient})
	if err != nil {
		log.Fatal("token exchange", zap.Error(err))
	}
	wsConn, err := grpcclient.Dial(ctx, cfg.WorkspaceAddr, append(clientTLS(cfg, cfg.WorkspaceInsecure),
		grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.WorkspaceInsecure),
		grpcclient.WithTokenExchange(exch, cfg.WorkspaceAudience))...)
	if err != nil {
		log.Fatal("workspace client", zap.Error(err))
	}
	defer wsConn.Close()
	members := workspaceclient.New(wsConn, workspaceclient.WithTTL(cfg.MembershipTTL))

	// workspace as the service itself (role workspace_directory_reader): the name and the members of a workspace for
	// the notifications and the hand-over of what a member who left owned; billing never reads the workspace tables
	wsDir, err := grpcclient.Dial(ctx, cfg.WorkspaceAddr, append(clientTLS(cfg, cfg.WorkspaceInsecure),
		grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.WorkspaceInsecure),
		grpcclient.WithServiceToken(exch, cfg.WorkspaceAudience))...)
	if err != nil {
		log.Fatal("workspace directory client", zap.Error(err))
	}
	defer wsDir.Close()
	st.SetDirectory(workspaceclient.NewDirectoryClient(wsDir, cfg.MembershipTTL))

	// finance: the accounts, the categories and the transactions of the payments are called as the user (the exchanged
	// token), the events and the reconciliation as the service (its own token, role finance_event_reader)
	finUser, err := grpcclient.Dial(ctx, cfg.FinanceAddr, append(clientTLS(cfg, cfg.FinanceInsecure),
		grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.FinanceInsecure),
		grpcclient.WithTokenExchange(exch, cfg.FinanceAudience))...)
	if err != nil {
		log.Fatal("finance client", zap.Error(err))
	}
	defer finUser.Close()
	finSvc, err := grpcclient.Dial(ctx, cfg.FinanceAddr, append(clientTLS(cfg, cfg.FinanceInsecure),
		grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.FinanceInsecure),
		grpcclient.WithServiceToken(exch, cfg.FinanceAudience))...)
	if err != nil {
		log.Fatal("finance service client", zap.Error(err))
	}
	defer finSvc.Close()
	fin := financeclient.New(finUser, finSvc, financeclient.WithTimeout(cfg.FinanceTimeout))
	st.SetFinance(fin)

	// courier: the notifications (reminders, a bill given to someone, a payment that needs a decision)
	var courier *notifyclient.Client
	if cfg.CourierTarget != "" {
		client, closeCourier, err := notifyclient.Dial(ctx, notifyclient.DialConfig{
			Target: cfg.CourierTarget, TokenFile: cfg.CourierTokenFile, Timeout: 10 * time.Second,
			Secure: !cfg.CourierInsecure, TLS: cfg.ClientTLS(), Logger: log,
		})
		if err != nil {
			log.Fatal("courier", zap.Error(err))
		}
		defer closeCourier()
		courier = client
	} else {
		log.Warn("BILLING_COURIER_TARGET is not set: billing sends no notifications")
	}
	// one notifier for the service (a bill given to someone) and the worker (reminders, payments that need a decision)
	var notifier *notify.Notifier
	if courier != nil {
		notifier, err = notify.New(st, courier, log, notify.WithOrigin(cfg.WebOrigin))
		if err != nil {
			log.Fatal("notifier", zap.Error(err))
		}
	}
	svcOpts := []service.Option{service.WithBus(bus)}
	if notifier != nil {
		svcOpts = append(svcOpts, service.WithNotifier(notifier))
	}

	// Audit: every call is seen after authentication and before the check of permissions, so a refused call is
	// recorded too.
	auditEm, closeAudit, err := auditclient.Connect(ctx, auditclient.ConnectConfig{
		Addr: cfg.AuditAddr, Audience: cfg.AuditAudience, Insecure: cfg.AuditInsecure, TLS: cfg.ClientTLS(),
		Tokens: exch, Client: auditclient.Config{Service: "billing", Registerer: reg}, Logger: log, Pool: st.Pool(),
	})
	if err != nil {
		log.Fatal("audit client", zap.Error(err))
	}
	defer closeAudit()
	if cfg.AuditAddr == "" {
		log.Warn("AUDIT_ADDR is not set: the actions of the billing API are not recorded in the audit log")
	}
	grpcOpts := []grpcserver.Option{
		grpcserver.WithAfterAuthUnary(auditclient.Interceptor{Rules: audit.Rules, Emitter: auditEm}.Unary()),
		grpcserver.WithLogger(log),
		grpcserver.WithMetrics(rpc),
		grpcserver.WithReflection(cfg.IsLocal()),
		grpcserver.WithJWTAuth(verifier),
		grpcserver.WithMethodPermissions(service.Permissions),
	}
	if t := cfg.ServerTLS(); t.Enabled() {
		tc, err := tlsconfig.Server(t)
		if err != nil {
			log.Fatal("grpc tls", zap.Error(err))
		}
		grpcOpts = append(grpcOpts, grpcserver.WithTLS(tc))
		log.Info("grpc serves TLS", zap.String("cert", t.CertFile))
	}
	srv := grpcserver.New(grpcOpts...)
	billingv1.RegisterBillingServiceServer(srv.GRPC, service.New(st, members, svcOpts...))

	// integration: the invoices of the providers, read as the service itself
	var integ integrationclient.Integration
	if cfg.IntegrationAddr != "" {
		intConn, err := grpcclient.Dial(ctx, cfg.IntegrationAddr, append(clientTLS(cfg, cfg.IntegrationInsecure),
			grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.IntegrationInsecure),
			grpcclient.WithServiceToken(exch, cfg.IntegrationAudience))...)
		if err != nil {
			log.Fatal("integration client", zap.Error(err))
		}
		defer intConn.Close()
		integ = integrationclient.New(intConn)
	} else {
		log.Warn("BILLING_INTEGRATION_ADDR is not set: billing imports no invoices from providers")
	}

	var registrar permsync.Registrar
	var purger identityclient.Purger
	if cfg.IdentityAddr != "" {
		// the permissions of this service: identity, called as the service itself
		regConn, err := grpcclient.Dial(ctx, cfg.IdentityAddr, append(clientTLS(cfg, cfg.IdentityInsecure),
			grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.IdentityInsecure),
			grpcclient.WithServiceToken(exch, cfg.IdentityAudience))...)
		if err != nil {
			log.Fatal("identity client", zap.Error(err))
		}
		defer regConn.Close()
		registrar = identityv1.NewIdentityServiceClient(regConn)
		// the same connection: names of users (role user_directory) and the deleted accounts (role identity_user_purger)
		st.SetUsers(identityclient.New(regConn, cfg.MembershipTTL))
		purger = identityclient.NewPurgeClient(regConn)
	}

	lis, err := net.Listen("tcp", cfg.Addr())
	if err != nil {
		log.Fatal("listen", zap.Error(err), zap.String("addr", cfg.Addr()))
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("billing grpc listening", zap.String("addr", cfg.Addr()))
		errCh <- srv.GRPC.Serve(lis)
	}()

	// ---- background worker ----------------------------------------------------------------------------------------
	// HOOK: the loops (period generation, notifications, finance poll and reconciliation, owner-left transfer, purge of
	// the idempotency keys) live in internal/worker; main only hands them what they need and starts them.
	if cfg.WorkerEnabled {
		worker.Start(ctx, worker.Deps{
			Store: st, Finance: fin, Integration: integ, Notifier: notifier, Purger: purger, Bus: bus, Log: log,
			Config: worker.Config{
				GenerateEvery: cfg.GenerateEvery, NotifyEvery: cfg.NotifyEvery, FinancePollEvery: cfg.FinancePollEvery,
				ReconcileEvery: cfg.ReconcileEvery, IntegrationPollEvery: cfg.IntegrationPollEvery,
				IntegrationReconcileEvery: cfg.IntegrationReconcileEvery, KeyPurgeEvery: cfg.KeyPurgeEvery, UserPurgeEvery: cfg.UserPurgeEvery, OrphanSweepEvery: cfg.OrphanSweepEvery, AuditRetention: cfg.AuditRetention, WebOrigin: cfg.WebOrigin,
			},
		})
	} else {
		log.Warn("BILLING_WORKER_ENABLED is false: no periods are generated and Finance is not followed by this replica")
	}

	if registrar != nil {
		srv.SetServing("", false)
		if err := permsync.RegisterWithRetry(ctx, log, registrar, "billing", cfg.PermissionsSyncTimeout,
			billingv1.File_billing_v1_permissions_proto); err != nil {
			if ctx.Err() == nil {
				log.Error("permission sync", zap.Error(err))
				os.Exit(1)
			}
		}
		srv.SetServing("", true)
	} else {
		log.Warn("BILLING_IDENTITY_ADDR is not set: the permissions of the billing service are not registered with identity")
	}

	select {
	case <-ctx.Done():
	case err := <-errCh:
		if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Error("serve", zap.Error(err))
		}
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	srv.Stop(shutCtx)
	if notifier != nil {
		notifier.Wait() // the notifications of the last writes
	}
}

func serviceName(name string) string {
	if name == "" || name == "app" {
		return "billing"
	}
	return name
}

// clientTLS is the TLS option of a dial, none while its INSECURE setting is true.
func clientTLS(cfg appconfig.Billing, insecure bool) []grpcclient.Option {
	if insecure {
		return nil
	}
	return []grpcclient.Option{grpcclient.WithTLSFiles(cfg.ClientTLS())}
}
