// Package server holds the single route table of the router0 gateway. Both
// cmd/router and the integration tests build the HTTP handler here, so tests
// exercise exactly the production wiring.
package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/zer0-router/zer0/internal/auth"
	"github.com/zer0-router/zer0/internal/balance"
	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/handlers"
	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/keystate"
	"github.com/zer0-router/zer0/internal/mcp"
	"github.com/zer0-router/zer0/internal/metadata"
	"github.com/zer0-router/zer0/internal/models"
	"github.com/zer0-router/zer0/internal/orgs"
	"github.com/zer0-router/zer0/internal/providers"
	"github.com/zer0-router/zer0/internal/routing"
	"github.com/zer0-router/zer0/internal/tokens"
	"github.com/zer0-router/zer0/internal/zer0"
)

// Deps are the injectable inputs of the server. Provider base URLs are read by
// the adapters from *_BASE_URL env vars at call time (tests use t.Setenv), and
// the AES key from AES_KEY, so neither appears here.
type Deps struct {
	Pool      *pgxpool.Pool
	JWTSecret string

	// TokenCacheTTL is the service-token cache TTL (0 = ROUTER0 default, 30 s).
	TokenCacheTTL time.Duration
	// KeyStateOptions tunes the key-state store (cache TTL, cooldown lengths, clock).
	KeyStateOptions keystate.Options
	// ExecutorConfig lets tests tune attempts/timeouts. States, Auth and Catalog are always set by Build.
	ExecutorConfig routing.Config
	// Inference tunes the inference handler (FirstByteTimeout, Decrypt). Wiring fields are set by Build.
	Inference handlers.InferenceConfig
	// Balance tunes the balance poller (interval, fetcher). Its loop is started by main, not Build.
	Balance balance.Options
	// MCP overrides the MCP server config; nil reads ROUTER0_MCP_TOKEN / ROUTER0_MCP_ORG.
	MCP *mcp.Config
	// Zer0 overrides the Zer0 identity config; nil reads ROUTER0_ZER0_* (cmd/router refuses
	// to start without them). The MCP identity gate is always built from it (also when MCP is overridden).
	Zer0 *zer0.Config
}

// App is a built gateway: the HTTP handler plus the components main needs for
// background jobs and shutdown.
type App struct {
	Handler   http.Handler
	Recorder  *metadata.Recorder
	KeyState  *keystate.PGStore
	Catalog   *catalog.Repository
	Discovery *catalog.Discovery
	Scheduler *catalog.Scheduler
	Balance   *balance.Poller
}

// Close flushes the request-log recorder.
func (a *App) Close(ctx context.Context) error { return a.Recorder.Close(ctx) }

// New builds the gateway HTTP handler. Callers that need to flush the request
// log on shutdown use Build instead.
func New(d Deps) http.Handler { return Build(d).Handler }

// Build wires repositories, handlers and the route table.
func Build(d Deps) *App {
	pool := d.Pool

	orgRepo := orgs.NewRepository(pool)
	tokenRepo := tokens.NewRepository(pool)
	verifier := tokens.NewVerifier(tokenRepo, d.TokenCacheTTL, 10000)

	keyRepo := keys.NewRepository(pool)
	catalogRepo := catalog.NewRepository(pool)
	discovery := catalog.NewDiscovery(catalogRepo, catalog.NewKeySource(keyRepo))
	resolver := catalog.NewResolver(catalogRepo, discovery)
	keyStates := keystate.New(pool, d.KeyStateOptions)
	poller := balance.New(pool, keyStates, d.Balance)

	modelRegistry := models.NewRegistry(pool)
	legacyDiscovery := models.NewDiscoveryJob(pool)

	// Zer0 identity (contract v1): MCP X-Zer0-Identity checks and dashboard sign-in.
	var zcfg zer0.Config
	if d.Zer0 != nil {
		zcfg = *d.Zer0
	} else {
		c, err := zer0.ConfigFromEnv(os.Getenv)
		if err != nil {
			slog.Error("zer0: sign-in and MCP tool calls refused, bad config", "error", err)
		}
		zcfg = c
	}
	var zprov *zer0.Provider
	if zcfg.Issuer != "" {
		zprov = zer0.NewProvider(zcfg.Issuer, nil)
	}
	if zcfg.Issuer != "" && !zcfg.WebEnabled() {
		slog.Info("zer0: web sign-in off (needs ROUTER0_ZER0_CLIENT_ID, ROUTER0_ZER0_CLIENT_SECRET and ROUTER0_PUBLIC_URL or ROUTER0_ZER0_REDIRECT_URL)")
	}
	slog.Info("zer0: identity config", "issuer", zcfg.Issuer, "web_sign_in", zcfg.WebEnabled(),
		"tenants", len(zcfg.TenantOrgs), "redirect_uri", zcfg.RedirectURL)

	authHandler := handlers.NewAuthHandler(pool, d.JWTSecret)
	var webProv *zer0.Provider
	if zcfg.WebEnabled() {
		webProv = zprov
	}
	zer0Auth := handlers.NewZer0AuthHandler(pool, authHandler, zcfg, webProv)
	tokenBudgets := tokens.NewBudgetGuard(pool, 0)
	tokensHandler := handlers.NewTokensHandler(tokenRepo).WithBudgetGuard(tokenBudgets)
	adminHandler := handlers.NewAdminHandler(pool, modelRegistry, legacyDiscovery)
	keysHandler := handlers.NewKeysHandler(pool, handlers.KeysDeps{
		ValidProviders:   providers.ValidProviders,
		Discoverer:       discovery,
		KeyState:         keyStates,
		Balances:         poller,
		BalanceSupported: balance.Supported,
	})
	priorityHandler := handlers.NewPriorityHandler(keysHandler.Priority(), providers.ValidProviders)
	v1Catalog := handlers.NewCatalogHandler(catalogRepo, discovery, func(r *http.Request) string {
		p, _ := auth.PrincipalFromCtx(r.Context())
		return p.OrgID
	}).WithModelFilter(func(r *http.Request) func(canonical, requested string) bool {
		p, _ := auth.PrincipalFromCtx(r.Context())
		return tokenBudgets.Policy(r.Context(), p.TokenID).Allows
	})
	apiCatalog := handlers.NewCatalogHandler(catalogRepo, discovery, func(r *http.Request) string {
		return auth.OrgIDFromCtx(r.Context())
	})
	aliasesHandler := handlers.NewAliasesHandler(catalogRepo, func(r *http.Request) string {
		return auth.OrgIDFromCtx(r.Context())
	}, func(r *http.Request) string {
		return auth.UserIDFromCtx(r.Context())
	})
	requestLog := handlers.NewRequestLogHandler(pool)
	analyticsHandler := handlers.NewAnalyticsHandler(pool)

	// Each spend write evicts the key's cached state so a reached budget blocks
	// the very next request.
	recorder := metadata.NewRecorder(pool, metadata.Options{OnSpend: keyStates.SpendChanged, OnTokenSpend: tokenBudgets.SpendChanged})
	execCfg := d.ExecutorConfig
	execCfg.States = keyStates
	execCfg.Auth = keyRepo
	execCfg.Catalog = catalogRepo
	inf := d.Inference
	inf.Resolver = resolver
	inf.Priority = keysHandler.Priority()
	inf.Keys = keyRepo
	inf.Executor = routing.NewExecutor(execCfg)
	inf.Recorder = recorder
	inf.Pricing = catalogRepo
	inf.TokenBudgets = tokenBudgets
	inf.Aliases = catalogRepo
	inferenceHandler := handlers.NewInferenceHandler(inf)

	jwt := auth.JWTMiddleware(d.JWTSecret, orgRepo)
	serviceToken := auth.ServiceTokenMiddleware(verifier)
	orgWrite := auth.RequireOrgRole(orgs.RoleOwner, orgs.RoleAdmin)

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)

	r.Get("/healthz", healthz(pool))
	// Cloud Run's front end reserves /healthz on *.run.app and answers it with its own
	// 404 page, so the same handler is also served at /health for platform smoke tests.
	r.Get("/health", healthz(pool))
	// The API root answers like /health too: uptime pingers (the staging cron
	// pinger) hit https://api.router0.smalltech.in/ and should get a real
	// health check rather than a 404.
	r.Get("/", healthz(pool))

	// Auth (humans): the only sign-in is Google via Zer0; these keep router0's own session.
	r.Post("/auth/logout", authHandler.Logout)
	r.Post("/auth/refresh", authHandler.Refresh)
	r.With(jwt).Get("/auth/me", authHandler.Me)
	// Sign in with Google via Zer0 (the dashboard's /auth/zer0/callback page posts to /exchange).
	r.Get("/auth/config", zer0Auth.Config)
	r.Post("/auth/zer0/start", zer0Auth.Start)
	r.Post("/auth/zer0/exchange", zer0Auth.Exchange)

	// Inference (service tokens)
	r.Group(func(r chi.Router) {
		r.Use(serviceToken)
		r.Get("/v1/models", v1Catalog.ListModels)
		r.Post("/v1/chat/completions", inferenceHandler.ChatCompletions)
		r.Post("/v1/embeddings", inferenceHandler.Embeddings)
		r.Post("/v1/search", inferenceHandler.Search)
	})

	// MCP (for the Zer0 master agent): reads for any Zer0 router0 role, org-admin
	// writes for Zer0 admins. Own bearer token, bound to one org; with no token
	// configured it is disabled and answers 401. Writes reuse the dashboard API's
	// repositories (same token repo as the verifier, so revocation evicts its cache).
	mcpCfg := mcp.Config{}
	if d.MCP != nil {
		mcpCfg = *d.MCP
	} else if c, err := mcp.ConfigFromEnv(os.Getenv); err != nil {
		slog.Error("mcp: disabled", "error", err)
	} else {
		mcpCfg = c
	}
	if mcpCfg.Identity == nil {
		mcpCfg.Identity = &zer0.Gate{Provider: zprov, Config: zcfg, OrgID: mcpCfg.OrgID}
	}
	if len(mcpCfg.Tokens) > 0 && mcpCfg.OrgID == "" {
		slog.Error("mcp: disabled, ROUTER0_MCP_ORG missing")
		mcpCfg.Tokens = nil
	}
	mcpServer := mcp.New(mcpCfg, mcp.NewPGStore(pool, catalogRepo, keyRepo)).WithWriter(mcp.NewPGWriter(pool, mcp.WriteDeps{
		Tokens:       tokenRepo,
		TokenBudgets: tokenBudgets,
		Keys:         keyRepo,
		Priority:     keysHandler.Priority(),
		KeyState:     keyStates,
		Catalog:      catalogRepo,
	}))
	r.Method(http.MethodPost, "/mcp", mcpServer)
	r.Get("/mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
	})

	// Dashboard API (JWT, org-scoped). Writes need org role owner/admin.
	r.Group(func(r chi.Router) {
		r.Use(jwt)

		r.Get("/api/tokens", tokensHandler.List)
		r.With(orgWrite).Post("/api/tokens", tokensHandler.Create)
		r.With(orgWrite).Delete("/api/tokens/{id}", tokensHandler.Revoke)
		r.With(orgWrite).Patch("/api/tokens/{id}", tokensHandler.Update)

		r.Get("/api/providers", priorityHandler.ListProviders)
		r.Get("/api/keys", keysHandler.ListKeys)
		r.With(orgWrite).Post("/api/keys", keysHandler.AddKey)
		r.With(orgWrite).Delete("/api/keys/{id}", keysHandler.DeleteKey)
		r.With(orgWrite).Post("/api/keys/{id}/test", keysHandler.TestKey)
		r.With(orgWrite).Patch("/api/keys/{id}", keysHandler.UpdateKey)
		r.With(orgWrite).Post("/api/keys/{id}/reset-state", keysHandler.ResetKeyState)
		r.With(orgWrite).Post("/api/keys/poll-balances", keysHandler.PollBalances)

		r.Get("/api/routing/priority", priorityHandler.GetPriority)
		r.With(orgWrite).Put("/api/routing/priority", priorityHandler.PutPriority)

		r.Get("/api/catalog", apiCatalog.GetCatalog)
		r.With(orgWrite).Post("/api/catalog/refresh", apiCatalog.RefreshCatalog)

		r.Get("/api/aliases", aliasesHandler.List)
		r.Get("/api/aliases/{alias}", aliasesHandler.Get)
		r.With(orgWrite).Post("/api/aliases", aliasesHandler.Create)
		r.With(orgWrite).Put("/api/aliases/{alias}", aliasesHandler.Replace)
		r.With(orgWrite).Delete("/api/aliases/{alias}", aliasesHandler.Delete)
		r.Get("/api/catalog/providers", aliasesHandler.ProviderModels)

		r.Get("/api/requests", requestLog.ListRequests)
		r.Get("/api/requests/{id}", requestLog.GetRequest)
		r.Get("/api/costs", requestLog.GetCosts)
		r.Get("/api/analytics", analyticsHandler.Overview)
		r.Get("/api/analytics/agents/{token_id}", analyticsHandler.Agent)
	})

	// Platform admin (JWT + role=admin)
	r.Group(func(r chi.Router) {
		r.Use(jwt)
		r.Use(auth.AdminOnly)
		// Spend and traffic per provider across every org, so not public.
		r.Get("/metrics", promhttp.Handler().ServeHTTP)
		r.Get("/admin/users", adminHandler.ListUsers)
		r.Get("/admin/orgs", adminHandler.ListOrgs)
		r.Post("/admin/provider-keys", adminHandler.SetProviderKey)
		r.Get("/admin/provider-keys", adminHandler.ListProviderKeys)
		r.Get("/admin/models", adminHandler.ListModels)
		r.Post("/admin/discovery", adminHandler.TriggerDiscovery)
		r.Post("/admin/perf-test", adminHandler.PerfTest)
	})

	return &App{
		Handler:   r,
		Recorder:  recorder,
		KeyState:  keyStates,
		Catalog:   catalogRepo,
		Discovery: discovery,
		Scheduler: catalog.NewScheduler(catalogRepo, discovery, catalog.IntervalFromEnv()),
		Balance:   poller,
	}
}

// version is the deployed commit (short SHA) from ROUTER0_VERSION, set by the
// deploy; "dev" when unset.
func version() string {
	if v := strings.TrimSpace(os.Getenv("ROUTER0_VERSION")); v != "" {
		return v
	}
	return "dev"
}

// healthz is the public health probe (agent standard): {"status":"ok","version":"<sha>","db":"ok"},
// or HTTP 503 with status "error" when the database does not answer.
func healthz(pool *pgxpool.Pool) http.HandlerFunc {
	ver := version()
	return func(w http.ResponseWriter, r *http.Request) {
		resp := struct {
			Status  string `json:"status"`
			Version string `json:"version"`
			DB      string `json:"db"`
		}{Status: "ok", Version: ver, DB: "ok"}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := pool.Ping(ctx); err != nil {
			resp.Status, resp.DB = "error", "error"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if resp.Status != "ok" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
}
