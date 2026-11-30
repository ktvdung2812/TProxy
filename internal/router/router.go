package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tproxy/tproxy/internal/canonical"
	"github.com/tproxy/tproxy/internal/config"
	"github.com/tproxy/tproxy/internal/intelligence"
	"github.com/tproxy/tproxy/internal/pricing"
	"github.com/tproxy/tproxy/internal/providers"
	"github.com/tproxy/tproxy/internal/resilience"
	"github.com/tproxy/tproxy/internal/store"
	"github.com/tproxy/tproxy/internal/thinking"
)

type Router struct {
	limitsMu              sync.Mutex
	providerRequests      map[string][]time.Time
	quotaMu               sync.Mutex
	quotaCache            map[string]QuotaSnapshot
	quotaInflight         map[string]*quotaFlight
	quotaSlots            chan struct{}
	quotaWarmupMu         sync.Mutex
	quotaWarmups          map[string]time.Time
	accountMu             sync.Mutex
	accounts              map[string]*AccountRuntime
	store                 *store.Store
	registry              *providers.Registry
	refresher             CredentialRefresher
	mu                    sync.Mutex
	selectionMu           sync.Mutex
	discoveryMu           sync.Mutex
	rotation              map[string]int
	discoveryCache        map[string]discoveryCacheEntry
	discoveryInflight     map[string]*discoveryFlight
	cooldown              time.Duration
	cooldowns             CooldownSettings
	retry                 RetrySettings
	allowUpstream         bool
	strategy              string
	stickyRoundRobinLimit int
	providerStrategies    map[string]store.ProviderRotationStrategy
	sessionAffinity       bool
	sessionTTL            time.Duration
	sessionSubagents      bool
	sessionRebindMode     string
	codexBootstrapBuffer  bool
	sessions              map[string]sessionBinding
	providerStreams       map[string]int
	modelCapacity         map[string]time.Time
	capacityReports       map[string]map[string]time.Time
	pricing               *pricing.Catalog
	modelsRegistry        *pricing.ModelsRegistry
	circuitBreakers       *resilience.Registry
	arena                 *intelligence.Arena
	cluster               clusterHook
}

type CredentialRefresher interface {
	EnsureValid(context.Context, store.Provider, store.Credential, bool) (store.Credential, error)
}

type sessionBinding struct {
	CredentialID string
	ExpiresAt    time.Time
}

type Selection struct {
	QueueMS       int64
	RoutingReason string
	StartedAt     time.Time
	Model         store.PublicModel
	Route         store.RouteTarget
	Provider      store.Provider
	Credential    store.Credential
	Attempt       int
}

type Result struct {
	Selection Selection
	Response  *canonical.Response
	CostUSD   float64
}

type StreamResult struct {
	Selection Selection
	Events    <-chan canonical.Event
}

type RawResult struct {
	Selection Selection
	Response  *providers.RawResponse
	// MediaReservation stays held until the caller persists the job.
	MediaReservation *store.MediaJobReservation
}

type RawProxyOptions struct {
	Method               string
	RawQuery             string
	Headers              http.Header
	RetryNetworkErrors   bool
	DisableFallback      bool
	ClientAPIKeyID       string
	ClusterBorrower      string
	AllowedCredentialIDs []string
	Team                 string
	PinnedProvider       string
	MediaScopes          []store.MediaJobScope
	// Relayed marks a request another cluster node relayed here; like every
	// relayed request it is served from local accounts only.
	Relayed bool
}

const AllowedCredentialIDsMetadataKey = "client_allowed_credential_ids"

func New(dataStore *store.Store, registry *providers.Registry) *Router {
	return &Router{
		store: dataStore, registry: registry, rotation: make(map[string]int), cooldown: time.Minute,
		cooldowns: CooldownSettingsFromConfig(config.CooldownConfig{}), strategy: StrategyRoundRobin,
		stickyRoundRobinLimit: defaultStickyRoundRobinLimit, providerStrategies: map[string]store.ProviderRotationStrategy{},
		sessionTTL: time.Hour, sessions: make(map[string]sessionBinding), providerStreams: make(map[string]int),
		sessionSubagents: true, sessionRebindMode: config.SessionRebindAny,
		modelCapacity: make(map[string]time.Time), quotaWarmups: make(map[string]time.Time),
		circuitBreakers: resilience.NewRegistry(),
		arena:           intelligence.NewArena(),
	}
}

func (r *Router) CircuitBreakers() *resilience.Registry {
	if r.circuitBreakers == nil {
		r.circuitBreakers = resilience.NewRegistry()
	}
	return r.circuitBreakers
}

// Registry returns the provider registry requests are dispatched through.
func (r *Router) Registry() *providers.Registry { return r.registry }

func (r *Router) SetCredentialRefresher(refresher CredentialRefresher) {
	r.mu.Lock()
	r.refresher = refresher
	r.mu.Unlock()
}

func (r *Router) SetAllowUpstreamModels(enabled bool) { r.allowUpstream = enabled }

func (r *Router) allowUpstreamModelResolution() bool {
	if r.allowUpstream {
		return true
	}
	registry := r.modelsRegistry
	return registry != nil && registry.FilteringEnabled()
}

func (r *Router) SetPricingCatalog(catalog *pricing.Catalog) {
	r.mu.Lock()
	r.pricing = catalog
	r.mu.Unlock()
}

func (r *Router) SetModelsRegistry(registry *pricing.ModelsRegistry) {
	r.mu.Lock()
	r.modelsRegistry = registry
	r.mu.Unlock()
}

type CatalogDisplayEntry struct {
	ID   string
	Name string
}

func (r *Router) CatalogDisplayEntry(ctx context.Context, model store.PublicModel) CatalogDisplayEntry {
	if len(model.ComboItems) > 0 {
		return CatalogDisplayEntry{ID: model.ID, Name: catalogDisplayName(model)}
	}
	registry := r.modelsRegistry
	upstream, known := r.catalogUpstreamModel(ctx, model)
	useUpstream := model.ExposeUpstreamName
	if registry != nil && registry.FilteringEnabled() && known {
		useUpstream = true
	}
	if useUpstream && upstream != "" {
		name := catalogDisplayName(model)
		if registry != nil {
			if catalogName, ok := registry.ModelDisplayName(upstream); ok {
				name = catalogName
			}
		}
		return CatalogDisplayEntry{ID: upstream, Name: name}
	}
	return CatalogDisplayEntry{ID: model.ID, Name: catalogDisplayName(model)}
}

func catalogDisplayName(model store.PublicModel) string {
	if strings.TrimSpace(model.DisplayName) != "" {
		return model.DisplayName
	}
	return model.ID
}

func (r *Router) catalogUpstreamModel(ctx context.Context, model store.PublicModel) (upstream string, known bool) {
	routes, err := r.store.Routes(ctx, model.ID)
	if err != nil {
		return "", false
	}
	registry := r.modelsRegistry
	for _, route := range routes {
		if !route.Enabled {
			continue
		}
		if registry == nil || !registry.FilteringEnabled() {
			return route.UpstreamModel, true
		}
		provider, err := r.store.Provider(ctx, route.ProviderID)
		if err != nil {
			continue
		}
		if registry.KnownRoute(*provider, route.UpstreamModel) {
			return route.UpstreamModel, true
		}
	}
	if _, _, ok := r.clusterRoute(model.ID); ok {
		return model.ID, true
	}
	return "", false
}

func (r *Router) IsModelCatalogVisible(ctx context.Context, model store.PublicModel) bool {
	registry := r.modelsRegistry
	if registry == nil || !registry.FilteringEnabled() {
		return true
	}
	if len(model.ComboItems) > 0 {
		return true
	}
	if registry.KnownModelRef(model.ID) {
		return true
	}
	if _, _, ok := r.clusterRoute(model.ID); ok {
		return true
	}
	for _, alias := range model.Aliases {
		if registry.KnownModelRef(alias) {
			return true
		}
	}
	routes, err := r.store.Routes(ctx, model.ID)
	if err != nil {
		return false
	}
	for _, route := range routes {
		if !route.Enabled {
			continue
		}
		provider, err := r.store.Provider(ctx, route.ProviderID)
		if err != nil {
			continue
		}
		if registry.KnownRoute(*provider, route.UpstreamModel) {
			return true
		}
	}
	return false
}

func (r *Router) ConfigureRouting(cfg config.RoutingConfig) {
	strategy := cfg.Strategy
	if strategy == "" {
		strategy = StrategyRoundRobin
	}
	ttl, err := time.ParseDuration(cfg.SessionAffinityTTL)
	if err != nil || ttl <= 0 {
		ttl = time.Hour
	}
	stickyLimit := cfg.StickyRoundRobinLimit
	if stickyLimit <= 0 {
		stickyLimit = defaultStickyRoundRobinLimit
	}
	providerStrategies := map[string]store.ProviderRotationStrategy{}
	for providerID, providerCfg := range cfg.ProviderStrategies {
		providerStrategies[providerID] = store.ProviderRotationStrategy{
			Strategy:              providerCfg.Strategy,
			StickyRoundRobinLimit: providerCfg.StickyRoundRobinLimit,
		}
	}
	r.mu.Lock()
	r.strategy = strategy
	r.stickyRoundRobinLimit = stickyLimit
	r.providerStrategies = providerStrategies
	r.sessionAffinity = cfg.SessionAffinity
	r.sessionTTL = ttl
	r.sessionSubagents = cfg.SubagentSessionsEnabled()
	r.sessionRebindMode = cfg.RebindMode()
	r.cooldowns = CooldownSettingsFromConfig(cfg.Cooldown)
	r.cooldown = r.cooldowns.Fallback
	r.retry = RetrySettingsFromConfig(cfg.Retry)
	r.mu.Unlock()
	r.configureFailover(cfg.Failover)
}

// ConfigureUpstream applies per-wire-family behaviours. Unlike routing policy
// these do not change which credential is chosen, only how a stream from that
// family is handed to the client.
func (r *Router) ConfigureUpstream(cfg config.UpstreamConfig) {
	r.mu.Lock()
	r.codexBootstrapBuffer = cfg.Codex.StreamBootstrapBuffering
	r.mu.Unlock()
}

// configureFailover applies the provider failover policy to the circuit breaker
// registry. Without this the registry ran on zero-value thresholds and never
// actually pulled a failing provider out of the priority chain.
func (r *Router) configureFailover(cfg config.FailoverConfig) {
	breakers := r.CircuitBreakers()
	breakers.SetEnabled(cfg.IsEnabled())
	breakers.SetCountAccountErrors(cfg.CountAccountErrors)
	defaults := resilience.DefaultConfig()
	breakers.SetDefaultConfig(resilience.Config{
		DegradedThreshold: cfg.DegradedThreshold,
		FailureThreshold:  cfg.FailureThreshold,
		ResetTimeout:      durationOr(cfg.ResetTimeout, defaults.ResetTimeout),
		MaxResetTimeout:   durationOr(cfg.MaxResetTimeout, defaults.MaxResetTimeout),
	})
	for providerID, providerCfg := range cfg.Providers {
		breakers.Configure(providerID, resilience.Config{
			DegradedThreshold: providerCfg.DegradedThreshold,
			FailureThreshold:  providerCfg.FailureThreshold,
			ResetTimeout:      durationOr(providerCfg.ResetTimeout, durationOr(cfg.ResetTimeout, defaults.ResetTimeout)),
			MaxResetTimeout:   durationOr(providerCfg.MaxResetTimeout, durationOr(cfg.MaxResetTimeout, defaults.MaxResetTimeout)),
		})
	}
}

// breakerAllows reports whether the provider is still eligible to serve this
// model. A provider that tripped mid-request is skipped for the rest of the
// chain walk, so traffic moves straight on to the next priority.
//
// The cluster provider is exempt here and in the record helpers: its
// credentials are independent peers, and per-peer cooldowns already take a
// failing one out without benching the healthy ones.
func (r *Router) breakerAllows(modelID, providerID string) bool {
	if r.circuitBreakers == nil || providerID == ClusterProviderID {
		return true
	}
	return r.circuitBreakers.CanExecute(modelID, providerID)
}

func (r *Router) recordProviderSuccess(modelID, providerID string) {
	if r.circuitBreakers == nil || providerID == ClusterProviderID {
		return
	}
	r.circuitBreakers.RecordSuccess(modelID, providerID)
}

func (r *Router) recordProviderFailure(modelID, providerID string, status int, err error) {
	if localPolicyError(err) {
		return
	}
	if r.circuitBreakers == nil || providerID == ClusterProviderID {
		return
	}
	reason := ""
	if err != nil {
		reason = err.Error()
	}
	r.circuitBreakers.RecordFailure(modelID, providerID, status, reason)
}

func (r *Router) SyncAccountRotationSettings(ctx context.Context) error {
	settings, err := r.store.AccountRotationSettings(ctx)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if settings.Strategy != "" {
		r.strategy = settings.Strategy
	}
	if settings.StickyRoundRobinLimit > 0 {
		r.stickyRoundRobinLimit = settings.StickyRoundRobinLimit
	}
	if len(settings.ProviderStrategies) > 0 {
		merged := map[string]store.ProviderRotationStrategy{}
		for key, value := range r.providerStrategies {
			merged[key] = value
		}
		for key, value := range settings.ProviderStrategies {
			merged[key] = value
		}
		r.providerStrategies = merged
	}
	r.mu.Unlock()
	return nil
}

func (r *Router) ResetRotationRuntimeState() {
	r.mu.Lock()
	r.rotation = make(map[string]int)
	r.modelCapacity = make(map[string]time.Time)
	r.capacityReports = make(map[string]map[string]time.Time)
	r.mu.Unlock()
}

func (r *Router) Resolve(ctx context.Context, requested string, apiKey *store.APIKey) (*store.PublicModel, error) {
	apiKeyID := ""
	teamID := ""
	if apiKey != nil {
		apiKeyID = apiKey.ID
		teamID = apiKey.Policy.Team
	}
	if variant, isAuto := ParseAutoModel(requested); isAuto {
		model, err := r.resolveAutoModel(ctx, variant, apiKey)
		if err != nil {
			return nil, err
		}
		return model, nil
	}
	if providerPrefix, alias, ok := splitProviderModelSelector(requested); ok {
		model, err := r.store.ResolveProviderModelScoped(ctx, providerPrefix, alias, apiKeyID, teamID)
		if errors.Is(err, sql.ErrNoRows) {
			model, err = r.resolveDirectProviderModel(ctx, providerPrefix, alias)
		}
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("model_not_found: %s", requested)
			}
			return nil, err
		}
		if !r.store.PublicModelAllowed(apiKey, model.ID) {
			return nil, fmt.Errorf("model_forbidden: %s", model.ID)
		}
		return model, nil
	}
	model, err := r.store.ResolveModelScoped(ctx, requested, apiKeyID, teamID)
	if errors.Is(err, sql.ErrNoRows) {
		model, err = r.store.ResolveCombo(ctx, requested)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) && r.allowUpstreamModelResolution() {
			model, err = r.store.ResolveUpstreamModel(ctx, requested)
		}
		if errors.Is(err, sql.ErrNoRows) {
			model, err = r.resolveCodexBareModel(ctx, requested)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("model_not_found: %s", requested)
		}
		if err != nil {
			return nil, err
		}
	}
	if model == nil {
		if model, err = r.resolveCodexBareModel(ctx, requested); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("model_not_found: %s", requested)
			}
			return nil, err
		}
	}
	if !r.store.PublicModelAllowed(apiKey, model.ID) {
		return nil, fmt.Errorf("model_forbidden: %s", model.ID)
	}
	return model, nil
}

// resolveCodexBareModel routes Codex-internal upstream slugs (e.g. codex-auto-review)
// that the CLI calls without a provider prefix when approvals_reviewer=auto_review.
func (r *Router) resolveCodexBareModel(ctx context.Context, requested string) (*store.PublicModel, error) {
	if !isCodexBareUpstreamModel(requested) {
		return nil, sql.ErrNoRows
	}
	return r.resolveDirectProviderModel(ctx, "codex", strings.TrimSpace(requested))
}

func isCodexBareUpstreamModel(requested string) bool {
	trimmed := strings.TrimSpace(requested)
	if trimmed == "" || strings.Contains(trimmed, ":") {
		return false
	}
	return strings.HasPrefix(trimmed, "codex-")
}

func splitProviderModelSelector(requested string) (providerPrefix, alias string, ok bool) {
	trimmed := strings.TrimSpace(requested)
	if trimmed == "" {
		return "", "", false
	}
	if providerPrefix, alias, ok := strings.Cut(trimmed, "::"); ok && providerPrefix != "" && alias != "" {
		return strings.TrimSpace(providerPrefix), strings.TrimSpace(alias), true
	}
	if providerPrefix, alias, ok := strings.Cut(trimmed, ":"); ok && providerPrefix != "" && alias != "" {
		return strings.TrimSpace(providerPrefix), strings.TrimSpace(alias), true
	}
	return "", "", false
}

func (r *Router) resolveDirectProviderModel(ctx context.Context, providerPrefix, upstreamModel string) (*store.PublicModel, error) {
	provider, err := r.store.ProviderByPrefix(ctx, providerPrefix)
	if err != nil {
		return nil, err
	}
	if !provider.Enabled {
		return nil, sql.ErrNoRows
	}
	credentials, err := r.store.Credentials(ctx, provider.ID)
	if err != nil {
		return nil, err
	}
	hasEnabled := false
	for _, credential := range credentials {
		if credential.Enabled || store.QuotaAutoDisabled(credential.Metadata) {
			hasEnabled = true
			break
		}
	}
	if !hasEnabled {
		return nil, sql.ErrNoRows
	}
	requested := formatProviderModelSelector(provider.ID, upstreamModel)
	return &store.PublicModel{
		ID:           requested,
		DisplayName:  upstreamModel,
		Enabled:      true,
		Capabilities: r.registry.Capabilities(provider.Type),
	}, nil
}

func formatProviderModelSelector(providerID, upstreamModel string) string {
	return strings.TrimSpace(providerID) + ":" + strings.TrimSpace(upstreamModel)
}

// ProviderHealth runs a lightweight adapter health check for every enabled
// credential on the provider, then aggregates provider status from the results.
func (r *Router) ProviderHealth(ctx context.Context, providerID string) error {
	provider, err := r.store.Provider(ctx, providerID)
	if err != nil {
		return err
	}
	credentials, err := r.store.Credentials(ctx, providerID)
	if err != nil {
		return err
	}
	var firstErr error
	checked := 0
	for _, credential := range credentials {
		if !credential.Enabled {
			continue
		}
		checked++
		if err := r.checkCredentialHealth(ctx, *provider, credential); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if checked == 0 {
		err = r.registry.HealthCheck(ctx, *provider, store.Credential{})
		status := "healthy"
		message := ""
		if err != nil {
			status = "degraded"
			message = err.Error()
			if providers.Status(err) == 401 || providers.Status(err) == 403 {
				status = "auth_required"
			}
			firstErr = err
		}
		_ = r.store.SetProviderHealth(ctx, providerID, status, message, time.Now())
		return firstErr
	}
	_ = r.store.SyncProviderHealth(ctx, providerID)
	return firstErr
}

// CredentialHealth runs the same adapter health check used by ProviderHealth for
// one credential and refreshes the parent provider status.
func (r *Router) CredentialHealth(ctx context.Context, credentialID string) error {
	credential, err := r.store.CredentialByID(ctx, credentialID)
	if err != nil {
		return err
	}
	if !credential.Enabled {
		return fmt.Errorf("credential %s is disabled", credentialID)
	}
	provider, err := r.store.Provider(ctx, credential.ProviderID)
	if err != nil {
		return err
	}
	err = r.checkCredentialHealth(ctx, *provider, credential)
	_ = r.store.SyncProviderHealth(ctx, credential.ProviderID)
	return err
}

// SyncProviderHealth recomputes provider status from its enabled credentials.
func (r *Router) SyncProviderHealth(ctx context.Context, providerID string) error {
	return r.store.SyncProviderHealth(ctx, providerID)
}

func (r *Router) checkCredentialHealth(ctx context.Context, provider store.Provider, credential store.Credential) error {
	err := r.registry.HealthCheck(ctx, provider, credential)
	if credential.ID == "" {
		return err
	}
	if err != nil {
		status := providers.Status(err)
		if status == 401 || status == 403 {
			_ = r.store.MarkCredentialAuthRequired(ctx, credential.ID, providers.Code(err))
		} else {
			r.setCredentialCooldown(ctx, provider.ID, credential.ID, "", err)
		}
		return err
	}
	_ = r.store.ClearCooldown(ctx, credential.ID)
	return nil
}

// CredentialQuota fetches upstream quota windows for a credential.
func (r *Router) fetchCredentialQuota(ctx context.Context, provider store.Provider, credential store.Credential) (providers.CredentialQuota, error) {
	quota, err := r.registry.CredentialQuota(ctx, provider, credential)
	if err != nil {
		return quota, err
	}
	if len(quota.Quotas) > 0 {
		r.observeQuota(credential.ID, quota)
		depleted := providers.QuotaAtZero(quota)
		var changed bool
		var syncErr error
		if depleted || quotaSnapshotState(quota) != "unknown" {
			changed, syncErr = r.store.SyncCredentialQuotaState(ctx, credential, depleted)
		}
		if syncErr == nil && changed {
			_ = r.store.SyncProviderHealth(ctx, provider.ID)
			if refreshed, refreshErr := r.store.CredentialByID(ctx, credential.ID); refreshErr == nil {
				enabled := refreshed.Enabled
				autoDisabled := store.QuotaAutoDisabled(refreshed.Metadata)
				quota.CredentialEnabled = &enabled
				quota.QuotaAutoDisabled = &autoDisabled
			}
		} else if len(quota.Quotas) > 0 {
			enabled := credential.Enabled
			autoDisabled := store.QuotaAutoDisabled(credential.Metadata)
			quota.CredentialEnabled = &enabled
			quota.QuotaAutoDisabled = &autoDisabled
		}
	}
	if credential.ID != "" {
		// Persist the renewal date so expiring-first routing can see it; the
		// value only changes when the subscription does, so this is cheap.
		_ = r.store.SyncCredentialRenewal(ctx, credential.ID, quota.RenewsAt)
	}
	return quota, nil
}

// CodexResetCredits fetches Codex reset-credit inventory for a credential.
func (r *Router) CodexResetCredits(ctx context.Context, provider store.Provider, credential store.Credential) (providers.CodexResetCredits, error) {
	return r.registry.CodexResetCredits(ctx, provider, credential)
}

// ConsumeCodexResetCredit spends one Codex reset credit for a credential.
func (r *Router) ConsumeCodexResetCredit(ctx context.Context, provider store.Provider, credential store.Credential) (providers.CodexResetConsumeResult, error) {
	return r.ConsumeCodexResetCreditWithID(ctx, provider, credential, "")
}

func (r *Router) ConsumeCodexResetCreditWithID(ctx context.Context, provider store.Provider, credential store.Credential, id string) (providers.CodexResetConsumeResult, error) {
	return r.registry.ConsumeCodexResetCredit(ctx, provider, credential, id)
}

// ClaudeLimitResets fetches the Claude limit-reset grants for a credential.
func (r *Router) ClaudeLimitResets(ctx context.Context, provider store.Provider, credential store.Credential) (providers.ClaudeLimitResets, error) {
	return r.registry.ClaudeLimitResets(ctx, provider, credential)
}

// ClaimClaudeLimitReset spends one Claude limit reset for a credential.
func (r *Router) ClaimClaudeLimitReset(ctx context.Context, provider store.Provider, credential store.Credential, program, grantID, requestID string) (providers.ClaudeResetClaimResult, error) {
	return r.registry.ClaimClaudeLimitReset(ctx, provider, credential, program, grantID, requestID)
}

func (r *Router) DiscoverCredentialModels(ctx context.Context, provider store.Provider, credential store.Credential) ([]providers.DiscoveredModel, error) {
	items, err := r.registry.DiscoverModels(ctx, provider, credential)
	if err != nil {
		if credential.ID != "" {
			r.setCredentialCooldown(ctx, provider.ID, credential.ID, "", err)
		}
		_ = r.store.SyncProviderHealth(ctx, provider.ID)
		return nil, err
	}
	if credential.ID != "" {
		_ = r.store.ClearCooldown(ctx, credential.ID)
	}
	for i := range items {
		if credential.ID != "" {
			items[i].CredentialIDs = []string{credential.ID}
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	_ = r.store.SyncProviderHealth(ctx, provider.ID)
	return items, nil
}

func (r *Router) ProviderDescriptor(ctx context.Context, providerID string) (providers.AdapterDescriptor, error) {
	provider, err := r.store.Provider(ctx, providerID)
	if err != nil {
		return providers.AdapterDescriptor{}, err
	}
	return r.registry.Describe(provider.Type)
}

func (r *Router) Execute(ctx context.Context, model store.PublicModel, request canonical.Request) (*Result, error) {
	// Resolve the client's thinking choice once, here, so every attempt of this
	// request (including failover) shares one decision and every adapter reads the
	// same shape.
	request = thinking.Normalize(request)
	if r.shouldExecuteFusion(model) && !fusionChildRequest(request) {
		return r.executeFusion(ctx, model, request)
	}
	start := time.Now()
	selections, err := r.selections(ctx, model, request)
	if err != nil {
		return nil, err
	}
	var lastErr error
	retry := r.retrySettings()
	credentialsTried := 0
	// previousFailure records why the request left the credential before this one,
	// so session affinity can decide whether the move deserves to stick.
	previousFailure := FailureNone
	for index, selection := range selections {
		if !retry.allowCredentialAttempt(credentialsTried) {
			break
		}
		selection.Attempt = index + 1
		request.PublicModelID = model.ID
		request.UpstreamModel = selection.Route.UpstreamModel
		if !r.breakerAllows(model.ID, selection.Provider.ID) {
			continue
		}
		if _, benched := r.modelCapacityUntil(selection.Provider.ID, selection.Route.UpstreamModel, time.Now()); benched {
			// An earlier attempt in this request already found this pair
			// saturated; don't probe the same upstream model with another
			// account.
			if lastErr == nil {
				lastErr = &providers.ProviderError{Status: http.StatusTooManyRequests, Code: providers.CodeUpstreamModelAtCapacity, Message: fmt.Sprintf("upstream model %s is at capacity on provider %s", selection.Route.UpstreamModel, selection.Provider.ID)}
			}
			continue
		}
		credentialsTried++
		prepared, prepareErr := r.prepareCredential(ctx, selection, false)
		if prepareErr != nil {
			lastErr = asCredentialError(prepareErr)
			previousFailure = failureReasonForStatus(providers.Status(lastErr))
			_ = r.store.AddUsage(ctx, store.UsageEvent{RequestID: request.RequestID, ClientAPIKeyID: requestClientAPIKeyID(request), ClusterBorrower: requestClusterBorrower(request), PublicModelID: model.ID, ProviderID: selection.Provider.ID, UpstreamModel: selection.Route.UpstreamModel, CredentialID: selection.Credential.ID, Attempt: selection.Attempt, Status: 401, QueueMS: selection.QueueMS, RoutingReason: selection.RoutingReason, LatencyMS: time.Since(start).Milliseconds(), ErrorCode: providers.Code(lastErr), CreatedAt: time.Now()})
			if disableFallback(request) {
				return nil, lastErr
			}
			continue
		}
		selection.Credential = prepared
		adapter, errAdapter := r.registry.Adapter(selection.Provider.Type)
		if errAdapter != nil {
			lastErr = errAdapter
			if disableFallback(request) {
				return nil, lastErr
			}
			continue
		}
		releaseAccount, admissionErr := r.admitSelection(ctx, &selection, selections[index+1:], disableFallback(request))
		if admissionErr != nil {
			credentialsTried--
			lastErr = admissionErr
			if ctx.Err() != nil || disableFallback(request) {
				return nil, admissionErr
			}
			continue
		}
		dispatched := false
		call := func() (*canonical.Response, error) {
			attemptRequest := requestForProvider(request, selection.Provider)
			if err := r.admitProviderRequest(ctx, selection.Provider, attemptRequest); err != nil {
				return nil, err
			}
			dispatched = true
			return adapter.Execute(ctx, selection.Provider, selection.Credential, attemptRequest)
		}
		response, errExecute := call()
		if errExecute != nil && (providers.Status(errExecute) == 401 || providers.Status(errExecute) == 403) {
			if refreshed, refreshErr, ok := r.refreshAfterAuthError(ctx, selection); ok {
				selection.Credential = refreshed
				response, errExecute = call()
			} else if refreshErr != nil {
				errExecute = asCredentialError(refreshErr)
			}
		}
		// Re-send to the same credential for a transient upstream failure before
		// giving up on it; a 502 blip should not cost the account a cooldown.
		for attempt := 0; retry.shouldRetrySameCredential(attempt, errExecute); attempt++ {
			if !retry.sleepBackoff(ctx) {
				break
			}
			response, errExecute = call()
		}
		releaseAccount()
		if !dispatched {
			credentialsTried--
		}
		if !localPolicyError(errExecute) {
			r.recordAccount(selection, outcomeStatus(errExecute), nil)
		}
		if errExecute == nil {
			r.bindSession(model.ID, routingSessionID(request), selection.Credential.ID, previousFailure)
			r.clearSuccessfulCooldown(ctx, selection)
			r.recordProviderSuccess(model.ID, selection.Provider.ID)
			if r.arena != nil {
				r.arena.RecordOutcome(selection.Credential, true)
			}
			_ = r.store.AddUsage(ctx, store.UsageEvent{RequestID: request.RequestID, ClientAPIKeyID: requestClientAPIKeyID(request), ClusterBorrower: requestClusterBorrower(request), PublicModelID: model.ID, ProviderID: selection.Provider.ID, UpstreamModel: selection.Route.UpstreamModel, CredentialID: selection.Credential.ID, Attempt: selection.Attempt, Status: 200, InputTokens: response.Usage.InputTokens, OutputTokens: response.Usage.OutputTokens, ReasoningTokens: response.Usage.ReasoningTokens, CachedTokens: response.Usage.CachedTokens, CacheCreationTokens: response.Usage.CacheCreationTokens, TokensSaved: requestTokensSaved(request), EstimatedCostUSD: r.estimateCost(response.Usage, selection), QueueMS: selection.QueueMS, RoutingReason: selection.RoutingReason, LatencyMS: time.Since(start).Milliseconds(), CreatedAt: time.Now()})
			if model.RewriteResponseModel {
				response.Model = model.ID
			}
			return &Result{Selection: selection, Response: response, CostUSD: r.estimateCost(response.Usage, selection)}, nil
		}
		lastErr = errExecute
		status := providers.Status(errExecute)
		code := providers.Code(errExecute)
		_ = r.store.AddUsage(ctx, store.UsageEvent{RequestID: request.RequestID, ClientAPIKeyID: requestClientAPIKeyID(request), ClusterBorrower: requestClusterBorrower(request), PublicModelID: model.ID, ProviderID: selection.Provider.ID, UpstreamModel: selection.Route.UpstreamModel, CredentialID: selection.Credential.ID, Attempt: selection.Attempt, Status: status, QueueMS: selection.QueueMS, RoutingReason: selection.RoutingReason, LatencyMS: time.Since(start).Milliseconds(), ErrorCode: code, CreatedAt: time.Now()})
		fallback := shouldFallbackStatus(status)
		if fallback {
			r.setCredentialCooldown(ctx, selection.Provider.ID, selection.Credential.ID, selection.Route.UpstreamModel, errExecute)
		}
		r.recordProviderFailure(model.ID, selection.Provider.ID, status, errExecute)
		if r.arena != nil && !localPolicyError(errExecute) {
			r.arena.RecordOutcome(selection.Credential, false)
		}
		previousFailure = failureReasonForStatus(status)
		if disableFallback(request) {
			return nil, errExecute
		}
		if fallback {
			continue
		}
		return nil, errExecute
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no available route for %s", model.ID)
	}
	return nil, lastErr
}

func (r *Router) ExecuteStream(ctx context.Context, model store.PublicModel, request canonical.Request) (*StreamResult, error) {
	// Same one-time normalization as Execute: HTTP and WebSocket both land here,
	// and a failover attempt must reuse the first decision.
	request = thinking.Normalize(request)
	start := time.Now()
	selections, err := r.selections(ctx, model, request)
	if err != nil {
		return nil, err
	}
	var lastErr error
	retry := r.retrySettings()
	credentialsTried := 0
	// previousFailure records why the request left the credential before this one,
	// so session affinity can decide whether the move deserves to stick.
	previousFailure := FailureNone
	for index, selection := range selections {
		if !retry.allowCredentialAttempt(credentialsTried) {
			break
		}
		selection.Attempt = index + 1
		request.PublicModelID = model.ID
		request.UpstreamModel = selection.Route.UpstreamModel
		request.Stream = true
		if !r.breakerAllows(model.ID, selection.Provider.ID) {
			continue
		}
		if _, benched := r.modelCapacityUntil(selection.Provider.ID, selection.Route.UpstreamModel, time.Now()); benched {
			if lastErr == nil {
				lastErr = &providers.ProviderError{Status: http.StatusTooManyRequests, Code: providers.CodeUpstreamModelAtCapacity, Message: fmt.Sprintf("upstream model %s is at capacity on provider %s", selection.Route.UpstreamModel, selection.Provider.ID)}
			}
			continue
		}
		credentialsTried++
		prepared, prepareErr := r.prepareCredential(ctx, selection, false)
		if prepareErr != nil {
			lastErr = asCredentialError(prepareErr)
			previousFailure = failureReasonForStatus(providers.Status(lastErr))
			_ = r.store.AddUsage(ctx, store.UsageEvent{RequestID: request.RequestID, ClientAPIKeyID: requestClientAPIKeyID(request), ClusterBorrower: requestClusterBorrower(request), PublicModelID: model.ID, ProviderID: selection.Provider.ID, UpstreamModel: selection.Route.UpstreamModel, CredentialID: selection.Credential.ID, Attempt: selection.Attempt, Status: 401, QueueMS: selection.QueueMS, RoutingReason: selection.RoutingReason, LatencyMS: time.Since(start).Milliseconds(), ErrorCode: providers.Code(lastErr), CreatedAt: time.Now()})
			if disableFallback(request) {
				return nil, lastErr
			}
			continue
		}
		selection.Credential = prepared
		adapter, errAdapter := r.registry.Adapter(selection.Provider.Type)
		if errAdapter != nil {
			lastErr = errAdapter
			if disableFallback(request) {
				return nil, lastErr
			}
			continue
		}
		releaseAccount, admissionErr := r.admitSelection(ctx, &selection, selections[index+1:], disableFallback(request))
		if admissionErr != nil {
			credentialsTried--
			lastErr = admissionErr
			if ctx.Err() != nil || disableFallback(request) {
				return nil, admissionErr
			}
			continue
		}
		if !r.acquireProviderStream(selection.Provider) {
			credentialsTried--
			releaseAccount()
			lastErr = &providers.ProviderError{Status: http.StatusTooManyRequests, Code: "provider_concurrency_limit", Message: fmt.Sprintf("provider %s concurrent stream limit is reached", selection.Provider.ID)}
			_ = r.store.AddUsage(ctx, store.UsageEvent{RequestID: request.RequestID, ClientAPIKeyID: requestClientAPIKeyID(request), ClusterBorrower: requestClusterBorrower(request), PublicModelID: model.ID, ProviderID: selection.Provider.ID, UpstreamModel: selection.Route.UpstreamModel, CredentialID: selection.Credential.ID, Attempt: selection.Attempt, Status: http.StatusTooManyRequests, QueueMS: selection.QueueMS, RoutingReason: selection.RoutingReason, LatencyMS: time.Since(start).Milliseconds(), ErrorCode: providers.Code(lastErr), CreatedAt: time.Now()})
			if disableFallback(request) {
				return nil, lastErr
			}
			continue
		}
		dispatched := false
		attemptCtx, cancelAttempt := context.WithCancel(ctx)
		call := func() (<-chan canonical.Event, error) {
			attemptRequest := requestForProvider(request, selection.Provider)
			if err := r.admitProviderRequest(attemptCtx, selection.Provider, attemptRequest); err != nil {
				return nil, err
			}
			dispatched = true
			return adapter.ExecuteStream(attemptCtx, selection.Provider, selection.Credential, attemptRequest)
		}
		buffered := r.bootstrapBufferingEnabled(selection.Provider, request)
		dial := func() (<-chan canonical.Event, error) {
			next, err := call()
			if err != nil || !buffered {
				return next, err
			}
			// Codex can hide an overload behind HTTP 200 and a few handshake
			// frames. Hold that handshake here so the failure becomes a retryable
			// error instead of a response that is already committed.
			held, err := readBootstrap(next)
			if err != nil {
				cancelAttempt()
				drainBootstrap(next)
				return nil, err
			}
			return replayBootstrap(held, next), nil
		}
		next, errExecute := dial()
		if errExecute != nil && (providers.Status(errExecute) == 401 || providers.Status(errExecute) == 403) {
			if refreshed, refreshErr, ok := r.refreshAfterAuthError(ctx, selection); ok {
				selection.Credential = refreshed
				next, errExecute = dial()
			} else if refreshErr != nil {
				errExecute = asCredentialError(refreshErr)
			}
		}
		errExecute = validateStreamResult(next, errExecute)
		// Streams have not emitted anything yet at this point, so re-dialling the
		// same credential after a transient failure is safe.
		for attempt := 0; retry.shouldRetrySameCredential(attempt, errExecute); attempt++ {
			if !retry.sleepBackoff(ctx) {
				break
			}
			next, errExecute = dial()
			errExecute = validateStreamResult(next, errExecute)
		}
		if errExecute != nil {
			cancelAttempt()
			releaseAccount()
			if !dispatched {
				credentialsTried--
			}
			if !localPolicyError(errExecute) {
				r.recordAccount(selection, outcomeStatus(errExecute), nil)
			}
			r.releaseProviderStream(selection.Provider)
			lastErr = errExecute
			status, code := providers.Status(errExecute), providers.Code(errExecute)
			_ = r.store.AddUsage(ctx, store.UsageEvent{RequestID: request.RequestID, ClientAPIKeyID: requestClientAPIKeyID(request), ClusterBorrower: requestClusterBorrower(request), PublicModelID: model.ID, ProviderID: selection.Provider.ID, UpstreamModel: selection.Route.UpstreamModel, CredentialID: selection.Credential.ID, Attempt: selection.Attempt, Status: status, QueueMS: selection.QueueMS, RoutingReason: selection.RoutingReason, LatencyMS: time.Since(start).Milliseconds(), ErrorCode: code, CreatedAt: time.Now()})
			fallback := shouldFallbackStatus(status)
			if fallback {
				r.setCredentialCooldown(ctx, selection.Provider.ID, selection.Credential.ID, selection.Route.UpstreamModel, errExecute)
			}
			r.recordProviderFailure(model.ID, selection.Provider.ID, status, errExecute)
			previousFailure = failureReasonForStatus(status)
			if disableFallback(request) {
				return nil, errExecute
			}
			if fallback {
				continue
			}
			return nil, errExecute
		}
		r.bindSession(model.ID, routingSessionID(request), selection.Credential.ID, previousFailure)
		wrapped := r.wrapEvents(ctx, model, selection, request, start, next, func() { cancelAttempt(); releaseAccount(); r.releaseProviderStream(selection.Provider) })
		return &StreamResult{Selection: selection, Events: wrapped}, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no available route for %s", model.ID)
	}
	return nil, lastErr
}

func validateStreamResult(events <-chan canonical.Event, err error) error {
	if err == nil && events == nil {
		return &providers.ProviderError{Status: http.StatusBadGateway, Code: "provider_protocol_error", Message: "provider returned no stream"}
	}
	return err
}

func (r *Router) Proxy(ctx context.Context, model store.PublicModel, requestID, path string, body []byte, contentType string) (*RawResult, error) {
	return r.ProxyWithOptions(ctx, model, requestID, path, body, contentType, RawProxyOptions{RetryNetworkErrors: true})
}

// RefreshMediaJob asks the originating provider for the current status of an
// asynchronous media job. It never creates a new job and therefore does not
// require an idempotency key.
func (r *Router) RefreshMediaJob(ctx context.Context, job store.MediaJob) (*RawResult, error) {
	provider, err := r.store.Provider(ctx, job.ProviderID)
	if err != nil {
		return nil, err
	}
	credentials, err := r.store.Credentials(ctx, job.ProviderID)
	if err != nil {
		return nil, err
	}
	var credential store.Credential
	for _, candidate := range credentials {
		if candidate.ID == job.CredentialID {
			credential = candidate
			break
		}
	}
	if credential.ID == "" {
		return nil, fmt.Errorf("media job credential %q is unavailable", job.CredentialID)
	}
	model, err := r.Resolve(ctx, job.PublicModelID, nil)
	if err != nil {
		return nil, err
	}
	selection := Selection{Model: *model, Provider: *provider, Credential: credential, Route: store.RouteTarget{PublicModelID: model.ID, ProviderID: provider.ID, UpstreamModel: job.UpstreamID}, Attempt: 1}
	if available, err := r.assignProxy(ctx, &selection); err != nil {
		return nil, err
	} else if !available {
		return nil, &providers.ProviderError{Status: http.StatusServiceUnavailable, Code: "proxy_unavailable", Message: "no enabled proxy pool is available for the job's source"}
	}
	adapter, err := r.registry.Adapter(provider.Type)
	if err != nil {
		return nil, err
	}
	rawAdapter, ok := adapter.(providers.RawProxyAdapter)
	if !ok {
		return nil, fmt.Errorf("provider %s does not support media status polling", provider.ID)
	}
	id := job.UpstreamID
	if id == "" {
		id = job.ID
	}
	release, admissionErr := r.admitSelection(ctx, &selection, nil, true)
	if admissionErr != nil {
		return nil, admissionErr
	}
	defer release()
	if err := r.admitProviderRPM(ctx, selection.Provider); err != nil {
		return nil, err
	}
	raw, err := rawAdapter.Proxy(ctx, selection.Provider, selection.Credential, providers.RawRequest{Method: http.MethodGet, Path: "/v1/videos/" + url.PathEscape(id), Headers: http.Header{"X-Request-ID": []string{job.ID}}})
	if err != nil {
		return nil, err
	}
	if model.RewriteResponseModel && strings.Contains(strings.ToLower(raw.ContentType), "json") {
		raw.Body = rewriteResponseModel(raw.Body, model.ID)
	}
	return &RawResult{Selection: selection, Response: raw}, nil
}

func (r *Router) ProxyWithOptions(ctx context.Context, model store.PublicModel, requestID, path string, body []byte, contentType string, options RawProxyOptions) (*RawResult, error) {
	start := time.Now()
	rawRequestContext := canonical.Request{RequestID: requestID, PublicModelID: model.ID, Source: canonical.ProtocolOpenAI, Metadata: map[string]any{"capability": rawCapability(path), "path": path, "client_api_key_id": options.ClientAPIKeyID, "team": options.Team}}
	rawRequestContext.Metadata["cluster_borrower"] = options.ClusterBorrower
	rawRequestContext.Metadata[InputBytesMetadataKey] = int64(len(body))
	if strings.Contains(contentType, "json") {
		_ = json.Unmarshal(body, &rawRequestContext.Raw)
		rawRequestContext.MaxTokens = conditionInt(rawRequestContext.Raw["max_tokens"])
	}
	if len(options.AllowedCredentialIDs) > 0 {
		rawRequestContext.Metadata[AllowedCredentialIDsMetadataKey] = append([]string(nil), options.AllowedCredentialIDs...)
	}
	if options.PinnedProvider != "" {
		rawRequestContext.Metadata["pinned_provider"] = options.PinnedProvider
	}
	if options.DisableFallback {
		rawRequestContext.Metadata["disable_fallback"] = true
	}
	if options.Relayed {
		rawRequestContext.Metadata[ClusterRelayedMetadataKey] = true
	}
	selections, err := r.selections(ctx, model, rawRequestContext)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for index, selection := range selections {
		selection.Attempt = index + 1
		if !r.breakerAllows(model.ID, selection.Provider.ID) {
			continue
		}
		if _, benched := r.modelCapacityUntil(selection.Provider.ID, selection.Route.UpstreamModel, time.Now()); benched {
			if lastErr == nil {
				lastErr = &providers.ProviderError{Status: http.StatusTooManyRequests, Code: providers.CodeUpstreamModelAtCapacity, Message: fmt.Sprintf("upstream model %s is at capacity on provider %s", selection.Route.UpstreamModel, selection.Provider.ID)}
			}
			continue
		}
		prepared, prepareErr := r.prepareCredential(ctx, selection, false)
		if prepareErr != nil {
			lastErr = asCredentialError(prepareErr)
			_ = r.store.AddUsage(ctx, store.UsageEvent{RequestID: requestID, ClientAPIKeyID: options.ClientAPIKeyID, ClusterBorrower: requestClusterBorrower(rawRequestContext), PublicModelID: model.ID, ProviderID: selection.Provider.ID, UpstreamModel: selection.Route.UpstreamModel, CredentialID: selection.Credential.ID, Attempt: selection.Attempt, Status: 401, QueueMS: selection.QueueMS, RoutingReason: selection.RoutingReason, LatencyMS: time.Since(start).Milliseconds(), ErrorCode: providers.Code(lastErr), CreatedAt: time.Now()})
			if options.DisableFallback {
				return nil, lastErr
			}
			continue
		}
		selection.Credential = prepared
		adapter, errAdapter := r.registry.Adapter(selection.Provider.Type)
		if errAdapter != nil {
			lastErr = errAdapter
			if options.DisableFallback {
				return nil, lastErr
			}
			continue
		}
		rawAdapter, ok := adapter.(providers.RawProxyAdapter)
		if !ok {
			lastErr = fmt.Errorf("provider %s does not support raw endpoint %s", selection.Provider.ID, path)
			if options.DisableFallback {
				return nil, lastErr
			}
			continue
		}
		releaseAccount, admissionErr := r.admitSelection(ctx, &selection, selections[index+1:], options.DisableFallback)
		if admissionErr != nil {
			lastErr = admissionErr
			if ctx.Err() != nil || options.DisableFallback {
				return nil, admissionErr
			}
			continue
		}
		var reservation *store.MediaJobReservation
		if isMediaCreation(path, options.Method) {
			scopes := append([]store.MediaJobScope(nil), options.MediaScopes...)
			scopes = append(scopes, store.MediaJobScope{Kind: "provider", ID: selection.Provider.ID, Limit: selection.Provider.Limits.MediaJobs})
			reservation, err = r.store.ReserveMediaJob(ctx, store.MediaJobOwner{ProviderID: selection.Provider.ID, ClientAPIKeyID: options.ClientAPIKeyID, Team: options.Team}, scopes)
			if err != nil {
				releaseAccount()
				var limitErr *store.MediaJobLimitError
				if !errors.As(err, &limitErr) {
					return nil, err
				}
				lastErr = &providers.ProviderError{Status: http.StatusTooManyRequests, Code: "media_job_limit_exceeded", Message: err.Error(), RetryAfter: "1"}
				if options.DisableFallback || limitErr.Scope.Kind != "provider" {
					return nil, lastErr
				}
				continue
			}
		}
		requestBody := rewriteRequestModel(body, contentType, selection.Route.UpstreamModel)
		rawRequest := providers.RawRequest{Method: options.Method, Path: path, RawQuery: options.RawQuery, ClientID: options.ClientAPIKeyID, UpstreamModel: selection.Route.UpstreamModel, Body: requestBody, ContentType: contentType, Headers: options.Headers.Clone()}
		if rawRequest.UpstreamModel == "" {
			rawRequest.UpstreamModel = model.ID
		}
		call := func() (*providers.RawResponse, error) {
			if err := r.admitProviderRequest(ctx, selection.Provider, rawRequestContext); err != nil {
				return nil, err
			}
			return rawAdapter.Proxy(ctx, selection.Provider, selection.Credential, rawRequest)
		}
		raw, errProxy := call()
		if errProxy != nil && (providers.Status(errProxy) == 401 || providers.Status(errProxy) == 403) {
			if refreshed, refreshErr, ok := r.refreshAfterAuthError(ctx, selection); ok {
				selection.Credential = refreshed
				requestBody = rewriteRequestModel(body, contentType, selection.Route.UpstreamModel)
				rawRequest.Body = requestBody
				raw, errProxy = call()
			} else if refreshErr != nil {
				errProxy = asCredentialError(refreshErr)
			}
		}
		releaseAccount()
		if !localPolicyError(errProxy) {
			r.recordAccount(selection, outcomeStatus(errProxy), nil)
		}
		if errProxy == nil {
			if model.RewriteResponseModel && strings.Contains(strings.ToLower(raw.ContentType), "json") {
				raw.Body = rewriteResponseModel(raw.Body, model.ID)
			}
			r.clearSuccessfulCooldown(ctx, selection)
			r.recordProviderSuccess(model.ID, selection.Provider.ID)
			_ = r.store.AddUsage(ctx, store.UsageEvent{RequestID: requestID, ClientAPIKeyID: options.ClientAPIKeyID, ClusterBorrower: requestClusterBorrower(rawRequestContext), PublicModelID: model.ID, ProviderID: selection.Provider.ID, UpstreamModel: selection.Route.UpstreamModel, CredentialID: selection.Credential.ID, Attempt: selection.Attempt, Status: raw.Status, EstimatedCostUSD: r.estimateCost(canonical.Usage{}, selection), QueueMS: selection.QueueMS, RoutingReason: selection.RoutingReason, LatencyMS: time.Since(start).Milliseconds(), CreatedAt: time.Now()})
			return &RawResult{Selection: selection, Response: raw, MediaReservation: reservation}, nil
		}
		reservation.Release()
		lastErr = errProxy
		status, code := providers.Status(errProxy), providers.Code(errProxy)
		r.recordProviderFailure(model.ID, selection.Provider.ID, status, errProxy)
		_ = r.store.AddUsage(ctx, store.UsageEvent{RequestID: requestID, ClientAPIKeyID: options.ClientAPIKeyID, ClusterBorrower: requestClusterBorrower(rawRequestContext), PublicModelID: model.ID, ProviderID: selection.Provider.ID, UpstreamModel: selection.Route.UpstreamModel, CredentialID: selection.Credential.ID, Attempt: selection.Attempt, Status: status, QueueMS: selection.QueueMS, RoutingReason: selection.RoutingReason, LatencyMS: time.Since(start).Milliseconds(), ErrorCode: code, CreatedAt: time.Now()})
		if status == 0 && !options.RetryNetworkErrors {
			if options.DisableFallback {
				return nil, errProxy
			}
			return nil, &providers.ProviderError{Status: http.StatusBadGateway, Code: "ambiguous_upstream_failure", Message: "upstream connection failed after dispatch; request was not retried without an idempotency key", Err: errProxy}
		}
		fallback := shouldFallbackStatus(status)
		// A caller supplied an idempotency key, so retrying another provider is
		// safe even when the transport failed before an HTTP status was received.
		if status == 0 && options.RetryNetworkErrors {
			fallback = true
		}
		if fallback {
			r.setCredentialCooldown(ctx, selection.Provider.ID, selection.Credential.ID, selection.Route.UpstreamModel, errProxy)
		}
		if options.DisableFallback {
			return nil, errProxy
		}
		if fallback {
			continue
		}
		return nil, errProxy
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no available route for %s", model.ID)
	}
	return nil, lastErr
}

func rewriteRequestModel(body []byte, contentType, upstreamModel string) []byte {
	mediaType, params, _ := mime.ParseMediaType(contentType)
	if strings.HasPrefix(mediaType, "multipart/") {
		return rewriteMultipartModel(body, params["boundary"], upstreamModel)
	}
	if !strings.Contains(strings.ToLower(contentType), "json") {
		return body
	}
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return body
	}
	payload["model"] = upstreamModel
	data, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return data
}

func rewriteMultipartModel(body []byte, boundary, upstreamModel string) []byte {
	if boundary == "" {
		return body
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	var output bytes.Buffer
	writer := multipart.NewWriter(&output)
	if writer.SetBoundary(boundary) != nil {
		return body
	}
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return body
		}
		data, err := io.ReadAll(part)
		if err != nil {
			return body
		}
		target, err := writer.CreatePart(part.Header)
		if err != nil {
			return body
		}
		if part.FormName() == "model" {
			data = []byte(upstreamModel)
		}
		if _, err = target.Write(data); err != nil {
			return body
		}
	}
	if writer.Close() != nil {
		return body
	}
	return output.Bytes()
}

func rewriteResponseModel(body []byte, publicModelID string) []byte {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return body
	}
	if _, ok := payload["model"]; ok {
		payload["model"] = publicModelID
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return data
}

func requestTokensSaved(request canonical.Request) int {
	if request.Metadata == nil {
		return 0
	}
	switch value := request.Metadata["tokens_saved"].(type) {
	case int:
		if value > 0 {
			return value
		}
	case int8:
		return clampSignedTokenCount(int64(value))
	case int16:
		return clampSignedTokenCount(int64(value))
	case int32:
		return clampSignedTokenCount(int64(value))
	case int64:
		return clampSignedTokenCount(value)
	case uint:
		return clampUnsignedTokenCount(uint64(value))
	case uint8:
		return clampUnsignedTokenCount(uint64(value))
	case uint16:
		return clampUnsignedTokenCount(uint64(value))
	case uint32:
		return clampUnsignedTokenCount(uint64(value))
	case uint64:
		return clampUnsignedTokenCount(value)
	case float32:
		return clampFloatTokenCount(float64(value))
	case float64:
		return clampFloatTokenCount(value)
	case json.Number:
		if parsed, err := value.Int64(); err == nil {
			return clampSignedTokenCount(parsed)
		}
		if parsed, err := value.Float64(); err == nil {
			return clampFloatTokenCount(parsed)
		}
	}
	return 0
}

func clampSignedTokenCount(value int64) int {
	if value <= 0 {
		return 0
	}
	return clampUnsignedTokenCount(uint64(value))
}

func clampUnsignedTokenCount(value uint64) int {
	maximum := uint64(^uint(0) >> 1)
	if value > maximum {
		return int(maximum)
	}
	return int(value)
}

func clampFloatTokenCount(value float64) int {
	if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return 0
	}
	maximum := int(^uint(0) >> 1)
	if value >= float64(maximum) {
		return maximum
	}
	return int(value)
}

func requestClusterBorrower(request canonical.Request) string {
	borrower, _ := request.Metadata["cluster_borrower"].(string)
	return borrower
}

func requestClientAPIKeyID(request canonical.Request) string {
	if request.Metadata == nil {
		return ""
	}
	value, exists := request.Metadata["client_api_key_id"]
	if !exists || value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func (r *Router) wrapEvents(ctx context.Context, model store.PublicModel, selection Selection, request canonical.Request, start time.Time, input <-chan canonical.Event, release func()) <-chan canonical.Event {
	out := make(chan canonical.Event, 16)
	go func() {
		defer close(out)
		if release != nil {
			defer release()
		}
		status := 200
		terminal := false
		errorCode := ""
		errorMessage := ""
		// upstreamFailed records that the upstream already reported this
		// attempt as failed. Codex hangs up the moment it reads an error frame,
		// often before the response.failed that follows it, so a cancellation
		// after a failure is the client reacting to that failure, not abandoning
		// a healthy stream. The failure must stay on record so the cooldown it
		// calls for still applies.
		upstreamFailed := false
		clientCanceled := func() {
			if upstreamFailed {
				return
			}
			status = 499
			errorCode = "client_canceled"
		}
		noteResponsesFailure := func(data []byte) {
			failedStatus, failedCode, failedMessage := responsesFailure(data)
			// An error frame and the response.failed after it describe the same
			// failure; never let a generic frame overwrite a capacity verdict.
			if upstreamFailed && errorCode == providers.CodeUpstreamModelAtCapacity && failedCode != errorCode {
				return
			}
			upstreamFailed = true
			status, errorCode, errorMessage = failedStatus, failedCode, failedMessage
		}
		var terminalErr error
		var usage canonical.Usage
		var ttft *int64
	stream:
		for {
			var event canonical.Event
			select {
			case <-ctx.Done():
				clientCanceled()
				break stream
			case next, ok := <-input:
				if !ok {
					break stream
				}
				event = next
			}
			if ttft == nil && firstContentEvent(event) {
				elapsed := time.Since(selection.StartedAt).Milliseconds()
				ttft = &elapsed
			}
			if ctx.Err() != nil {
				clientCanceled()
				break
			}
			if model.RewriteResponseModel {
				event.Model = model.ID
			}
			if event.Type == canonical.EventResponsesSSE {
				switch event.SSEEvent {
				case "response.completed", "response.incomplete":
					terminal = true
					usage = mergeCanonicalUsage(usage, providers.UsageFromResponsesSSEData(event.SSEData))
				case "response.failed":
					terminal = true
					noteResponsesFailure(event.SSEData)
				case "error":
					// Not terminal: the upstream normally follows it with
					// response.failed, which the client should still receive.
					noteResponsesFailure(event.SSEData)
				}
			}
			if event.Usage != nil {
				usage = mergeCanonicalUsage(usage, *event.Usage)
			}
			if event.Type == canonical.EventError {
				terminalErr = event.Err
				status = providers.Status(event.Err)
				if status < http.StatusBadRequest {
					status = http.StatusBadGateway
				}
				errorCode = providers.Code(event.Err)
				if providerErr, ok := event.Err.(*providers.ProviderError); ok {
					errorMessage = providerErr.Message
				}
				upstreamFailed = true
				terminal = true
			} else if event.Type == canonical.EventMessageEnd {
				terminal = true
			}
			select {
			case out <- event:
			case <-ctx.Done():
				clientCanceled()
				break stream
			}
			if terminal {
				break
			}
		}
		if status == 200 && !terminal {
			if ctx.Err() != nil {
				status = 499
				errorCode = "client_canceled"
			} else {
				status = http.StatusBadGateway
				errorCode = "upstream_stream_incomplete"
				streamErr := &providers.ProviderError{Status: http.StatusBadGateway, Code: "upstream_stream_incomplete", Message: "upstream stream ended before a terminal event"}
				select {
				case out <- canonical.Event{Type: canonical.EventError, Err: streamErr}:
				case <-ctx.Done():
					status = 499
				}
			}
		}
		r.recordAccount(selection, status, ttft)
		switch {
		case status == 200:
			r.clearSuccessfulCooldown(context.Background(), selection)
			r.recordProviderSuccess(model.ID, selection.Provider.ID)
		case status == 499:
			// Client hung up. Not the provider's fault, so leave its circuit alone.
		default:
			r.recordProviderFailure(model.ID, selection.Provider.ID, status, fmt.Errorf("%s", errorCode))
			if selection.Provider.Type == providers.ClusterProviderType && terminalErr != nil && !errors.Is(terminalErr, context.Canceled) && ctx.Err() == nil && !localPolicyError(terminalErr) {
				r.setCredentialCooldown(context.Background(), selection.Provider.ID, selection.Credential.ID, selection.Route.UpstreamModel, terminalErr)
			} else if errorCode == providers.CodeUpstreamModelAtCapacity {
				// The stream had already started, so failover was impossible —
				// but rest this account for the model so the session's next
				// request moves to another account instead of repeating the
				// failing stream (escalating to the whole pair if accounts agree).
				if errorMessage == "" {
					errorMessage = "Selected model is at capacity"
				}
				r.setCredentialCooldown(context.Background(), selection.Provider.ID, selection.Credential.ID, selection.Route.UpstreamModel, &providers.ProviderError{Status: http.StatusTooManyRequests, Code: errorCode, Message: errorMessage})
			}
		}
		_ = r.store.AddUsage(context.Background(), store.UsageEvent{RequestID: request.RequestID, ClientAPIKeyID: requestClientAPIKeyID(request), ClusterBorrower: requestClusterBorrower(request), PublicModelID: model.ID, ProviderID: selection.Provider.ID, UpstreamModel: selection.Route.UpstreamModel, CredentialID: selection.Credential.ID, Attempt: selection.Attempt, Status: status, InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens, ReasoningTokens: usage.ReasoningTokens, CachedTokens: usage.CachedTokens, CacheCreationTokens: usage.CacheCreationTokens, TTFTMS: ttft, TokensSaved: requestTokensSaved(request), EstimatedCostUSD: r.estimateCost(usage, selection), QueueMS: selection.QueueMS, RoutingReason: selection.RoutingReason, LatencyMS: time.Since(start).Milliseconds(), ErrorCode: errorCode, CreatedAt: time.Now()})
	}()
	return out
}

// responsesFailure maps a passthrough failure frame (response.failed or error)
// onto the status and code the stream is recorded with.
func responsesFailure(data []byte) (status int, code, message string) {
	if message, ok := providers.ModelAtCapacitySSE(data); ok {
		return http.StatusTooManyRequests, providers.CodeUpstreamModelAtCapacity, message
	}
	return http.StatusBadGateway, "upstream_response_failed", ""
}

func mergeCanonicalUsage(current, update canonical.Usage) canonical.Usage {
	if update.CacheCreationTokens != 0 {
		current.CacheCreationTokens = update.CacheCreationTokens
	}
	if update.InputTokens != 0 {
		current.InputTokens = update.InputTokens
	}
	if update.OutputTokens != 0 {
		current.OutputTokens = update.OutputTokens
	}
	if update.ReasoningTokens != 0 {
		current.ReasoningTokens = update.ReasoningTokens
	}
	if update.CachedTokens != 0 {
		current.CachedTokens = update.CachedTokens
	}
	return current
}

func (r *Router) acquireProviderStream(provider store.Provider) bool {
	limit := provider.Limits.ConcurrentStreams
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.providerStreams == nil {
		r.providerStreams = make(map[string]int)
	}
	if limit > 0 && r.providerStreams[provider.ID] >= limit {
		return false
	}
	r.providerStreams[provider.ID]++
	return true
}

func (r *Router) releaseProviderStream(provider store.Provider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.providerStreams[provider.ID] > 1 {
		r.providerStreams[provider.ID]--
	} else {
		delete(r.providerStreams, provider.ID)
	}
}

func (r *Router) estimateCost(usage canonical.Usage, selection Selection) float64 {
	if pricing.Configured(selection.Route.Pricing) {
		return pricing.EstimateFromConfig(usage, selection.Route.Pricing)
	}
	r.mu.Lock()
	catalog := r.pricing
	r.mu.Unlock()
	if catalog != nil {
		if rates, ok := catalog.Lookup(selection.Provider, selection.Route.UpstreamModel); ok {
			return pricing.EstimateCost(usage, rates)
		}
	}
	return 0
}

func (r *Router) prepareCredential(ctx context.Context, selection Selection, force bool) (store.Credential, error) {
	r.mu.Lock()
	refresher := r.refresher
	r.mu.Unlock()
	credential := selection.Credential
	if refresher == nil {
		return credential, nil
	}
	switch {
	case credential.AuthType == "oauth", credential.AuthType == "service_account", selection.Provider.Type == "copilot":
		updated, err := refresher.EnsureValid(ctx, selection.Provider, credential, force)
		if err == nil {
			r.recordActivity(refresher, selection.Provider, updated)
		}
		return updated, err
	default:
		return credential, nil
	}
}

func (r *Router) recordActivity(refresher CredentialRefresher, provider store.Provider, credential store.Credential) {
	if recorder, ok := refresher.(interface {
		RecordActivity(store.Provider, store.Credential)
	}); ok {
		recorder.RecordActivity(provider, credential)
	}
}

func (r *Router) refreshAfterAuthError(ctx context.Context, selection Selection) (store.Credential, error, bool) {
	if selection.Credential.AuthType != "oauth" {
		return selection.Credential, nil, false
	}
	credential, err := r.prepareCredential(ctx, selection, true)
	if err != nil {
		return selection.Credential, err, false
	}
	return credential, nil, true
}

func filterAllowedCredentials(credentials []store.Credential, metadata map[string]any) []store.Credential {
	if metadata == nil {
		return credentials
	}
	rawAllowed, restricted := metadata[AllowedCredentialIDsMetadataKey]
	if !restricted {
		return credentials
	}
	allowed := make(map[string]struct{})
	switch values := rawAllowed.(type) {
	case []string:
		for _, credentialID := range values {
			if credentialID = strings.TrimSpace(credentialID); credentialID != "" {
				allowed[credentialID] = struct{}{}
			}
		}
	case []any:
		for _, value := range values {
			credentialID, ok := value.(string)
			if !ok {
				continue
			}
			if credentialID = strings.TrimSpace(credentialID); credentialID != "" {
				allowed[credentialID] = struct{}{}
			}
		}
	}
	filtered := make([]store.Credential, 0, len(credentials))
	for _, credential := range credentials {
		if _, ok := allowed[credential.ID]; ok {
			filtered = append(filtered, credential)
		}
	}
	return filtered
}

func asCredentialError(err error) error {
	if err == nil {
		return nil
	}
	code := "oauth_error"
	var coded interface{ Code() string }
	if errors.As(err, &coded) && coded.Code() != "" {
		code = coded.Code()
	}
	return &providers.ProviderError{Status: http.StatusUnauthorized, Code: code, Message: err.Error(), Err: err}
}

func (r *Router) selections(ctx context.Context, model store.PublicModel, request canonical.Request) ([]Selection, error) {
	// Provider selection for a public model ID is driven by route_targets configured in PPM
	// (Provider Priority Manager). Order, enablement, and fallback all come from that table.
	routes, err := r.routesForModel(ctx, model)
	if err != nil {
		return nil, err
	}
	var selections []Selection
	var policyLimitErr error
	policyLimited := false
	modelCooldownLimited := false
	failoverSkipped := false
	providerBlocked := false
	capabilityUnsupported := false
	proxyExhausted := false
	routesConsidered := 0
	var outlook credentialOutlook
	var quotaErr error
	now := time.Now()
	retry := r.retrySettings()
	for _, route := range routes {
		if !route.Enabled {
			continue
		}
		if !routeMatches(route, request) {
			continue
		}
		routesConsidered++
		provider, errProvider := r.store.Provider(ctx, route.ProviderID)
		if errProvider == nil && provider.Type == ClusterProviderID && IsClusterRelayed(request) {
			// A relayed request is served from local accounts only: one hop, no loops.
			continue
		}
		// Provider status is a cached summary of the last health sync and can lag
		// behind reality, so treat it as advisory: only a provider that is
		// actually switched off is skipped here. Credential eligibility below is
		// the real gate, which keeps a stale auth_required or cooldown status from
		// hiding credentials that work right now.
		if errProvider != nil || !provider.Enabled || provider.Status == "disabled" {
			providerBlocked = true
			continue
		}
		if !r.breakerAllows(model.ID, provider.ID) {
			failoverSkipped = true
			continue
		}
		if pin := pinnedProvider(request); pin != "" && !providerMatchesPin(*provider, pin) {
			continue
		}
		if !r.providerSupports(*provider, request) {
			capabilityUnsupported = true
			continue
		}
		withinPolicy, policyErr := r.providerWithinPolicy(ctx, *provider, request)
		if policyErr != nil {
			if !localPolicyError(policyErr) {
				return nil, policyErr
			}
			policyLimitErr = policyErr
		}
		if !withinPolicy {
			policyLimited = true
			continue
		}
		if until, benched := r.modelCapacityUntil(provider.ID, route.UpstreamModel, now); benched {
			// The upstream reported this model at capacity for the whole
			// provider. Waiting out a bench that ends within the wait budget
			// beats probing a saturated model with another account.
			if until.Sub(now) > retry.MaxWait || !retry.waitForCooldown(ctx, until, now) {
				modelCooldownLimited = true
				continue
			}
			now = time.Now()
		}
		credentials, errCredentials := r.store.Credentials(ctx, provider.ID)
		if errCredentials != nil {
			return nil, errCredentials
		}
		credentials = filterAllowedCredentials(credentials, request.Metadata)
		if provider.Type == providers.ClusterProviderType {
			credentials = filterServedModels(credentials, route.UpstreamModel)
		}
		eligible := store.EligibleCredentials(credentials, now)
		if len(eligible) == 0 {
			// Nothing usable here: remember why so the final error names the real
			// cause instead of a bare "no_available_credential", and give an
			// account-level cooldown the same short grace model-level ones get.
			if err := r.quotaBlockedError(credentials, provider.Type, now); err != nil {
				if quotaErr == nil || providers.RetryAfter(err) != "" {
					quotaErr = err
				}
			}
			outlook.observe(credentials, now)
			eligible = r.waitForCredentialCooldown(ctx, credentials, now)
		}
		beforeModelCooldown := len(eligible)
		eligible = r.filterModelCooldowns(ctx, eligible, route.UpstreamModel, now)
		if beforeModelCooldown > 0 && len(eligible) == 0 {
			modelCooldownLimited = true
		}
		eligible, errOrder := r.orderCredentials(ctx, provider.ID, route.ID, route.Priority, eligible, taskHintFromRequest(request.Metadata))
		if errOrder != nil {
			return nil, errOrder
		}
		for _, credential := range eligible {
			selection := Selection{Model: model, Route: route, Provider: *provider, Credential: credential}
			proxyAvailable, proxyErr := r.assignProxy(ctx, &selection)
			if proxyErr != nil {
				return nil, proxyErr
			}
			if !proxyAvailable {
				proxyExhausted = true
				continue
			}
			selection.RoutingReason = r.rotationPolicyForProvider(provider.ID).strategy
			selections = append(selections, selection)
		}
	}
	if len(selections) == 0 {
		if quotaErr != nil {
			return nil, quotaErr
		}
		if policyLimited {
			if policyLimitErr != nil {
				return nil, policyLimitErr
			}
			return nil, &providers.ProviderError{Status: http.StatusTooManyRequests, Code: "provider_limit_exceeded", Message: "all eligible providers are outside configured resource or budget limits"}
		}
		if pin := pinnedProvider(request); pin != "" {
			return nil, &providers.ProviderError{Status: http.StatusBadGateway, Code: "provider_unavailable", Message: fmt.Sprintf("no available credential for provider %s on %s", pin, model.ID)}
		}
		if modelCooldownLimited {
			return nil, &providers.ProviderError{
				Status:  http.StatusTooManyRequests,
				Code:    "upstream_rate_limited",
				Message: fmt.Sprintf("all credentials are temporarily rate-limited for %s; retry shortly or use another model", model.ID),
			}
		}
		if outlook.cooldown {
			wait := time.Until(outlook.cooldownUntil)
			if wait < time.Second {
				wait = time.Second
			}
			return nil, &providers.ProviderError{
				Status:     http.StatusTooManyRequests,
				Code:       "upstream_rate_limited",
				RetryAfter: strconv.Itoa(int(math.Ceil(wait.Seconds()))),
				Message:    fmt.Sprintf("every credential for %s is cooling down after an upstream failure; the next one frees up in %s", model.ID, wait.Round(time.Second)),
			}
		}
		if failoverSkipped {
			return nil, &providers.ProviderError{
				Status:  http.StatusServiceUnavailable,
				Code:    "all_providers_failed_over",
				Message: fmt.Sprintf("every provider in the priority chain for %s has been disabled by repeated failures; they will be probed again automatically", model.ID),
			}
		}
		if outlook.authRequired {
			return nil, &providers.ProviderError{
				Status:  http.StatusServiceUnavailable,
				Code:    "credential_auth_required",
				Message: fmt.Sprintf("every credential for %s needs to be re-authorized; sign in again from the dashboard", model.ID),
			}
		}
		if outlook.disabled {
			return nil, &providers.ProviderError{
				Status:  http.StatusServiceUnavailable,
				Code:    "no_enabled_credential",
				Message: fmt.Sprintf("every credential for %s is disabled; enable one from the dashboard", model.ID),
			}
		}
		if proxyExhausted {
			return nil, &providers.ProviderError{
				Status:  http.StatusServiceUnavailable,
				Code:    "proxy_unavailable",
				Message: fmt.Sprintf("no enabled proxy pool is available for the credentials serving %s", model.ID),
			}
		}
		if routesConsidered > 0 && !outlook.configured && !providerBlocked && !capabilityUnsupported {
			return nil, &providers.ProviderError{
				Status:  http.StatusServiceUnavailable,
				Code:    "no_credential_configured",
				Message: fmt.Sprintf("no credential is configured for the providers serving %s", model.ID),
			}
		}
		if capabilityUnsupported {
			return nil, &providers.ProviderError{
				Status:  http.StatusBadGateway,
				Code:    "capability_unsupported",
				Message: fmt.Sprintf("no provider routed to %s supports %s requests", model.ID, requestCapability(request)),
			}
		}
		if providerBlocked {
			return nil, &providers.ProviderError{
				Status:  http.StatusServiceUnavailable,
				Code:    "provider_unavailable",
				Message: fmt.Sprintf("every provider routed to %s is disabled or needs attention", model.ID),
			}
		}
		if routesConsidered == 0 {
			return nil, &providers.ProviderError{
				Status:  http.StatusBadGateway,
				Code:    "no_route",
				Message: fmt.Sprintf("no enabled provider route is configured for %s", model.ID),
			}
		}
		return nil, &providers.ProviderError{
			Status:  http.StatusServiceUnavailable,
			Code:    "no_available_credential",
			Message: fmt.Sprintf("no provider is currently able to serve %s", model.ID),
		}
	}
	selections = r.preferSession(model.ID, routingSessionID(request), routingParentSessionID(request), selections)
	return selections, nil
}

func (r *Router) providerWithinPolicy(ctx context.Context, provider store.Provider, request canonical.Request) (bool, error) {
	limits := provider.Limits
	defaulted, _ := request.Metadata[DefaultOutputLimitMetadataKey].(bool)
	if limits.MaxOutputTokens > 0 && request.MaxTokens > limits.MaxOutputTokens && !defaulted {
		return false, nil
	}
	if limits.MaxInputBytes > 0 {
		encoded, _ := json.Marshal(request.Raw)
		inputBytes := int64(len(encoded))
		if actual, ok := request.Metadata[InputBytesMetadataKey].(int64); ok {
			inputBytes = actual
		}
		if inputBytes > limits.MaxInputBytes {
			return false, nil
		}
	}
	now := time.Now().UTC()
	if limits.BudgetUSDPerDay > 0 {
		start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		cost, err := r.store.ProviderEstimatedCostSince(ctx, provider.ID, start)
		if err != nil {
			return false, err
		}
		if cost >= limits.BudgetUSDPerDay {
			return false, providerLimited("daily budget limit exceeded for provider:"+provider.ID, strconv.Itoa(max(1, int(math.Ceil(start.Add(24*time.Hour).Sub(now).Seconds())))))
		}
	}
	return true, nil
}

// requestCapability is the capability a request asks for, defaulting to text.
func requestCapability(request canonical.Request) string {
	if request.Metadata != nil {
		if value, exists := request.Metadata["capability"]; exists && strings.TrimSpace(fmt.Sprint(value)) != "" {
			return strings.TrimSpace(fmt.Sprint(value))
		}
	}
	return "text"
}

// credentialOutlook records why a provider contributed no usable credential, so
// a failed selection can report the real cause instead of a bare
// "no_available_credential" that clients see as a plain 502.
type credentialOutlook struct {
	configured    bool
	cooldown      bool
	cooldownUntil time.Time
	authRequired  bool
	disabled      bool
}

func (o *credentialOutlook) observe(credentials []store.Credential, now time.Time) {
	for _, credential := range credentials {
		o.configured = true
		switch {
		case !credential.Enabled || credential.Status == "disabled":
			o.disabled = true
		case credential.Status == "auth_required":
			o.authRequired = true
		case !credential.CooldownUntil.IsZero() && credential.CooldownUntil.After(now):
			o.cooldown = true
			if o.cooldownUntil.IsZero() || credential.CooldownUntil.Before(o.cooldownUntil) {
				o.cooldownUntil = credential.CooldownUntil
			}
		}
	}
}

// waitForCredentialCooldown gives account-level cooldowns the same short grace
// filterModelCooldowns gives model-level ones: when every credential is benched
// but one comes back within the retry wait budget, waiting beats failing the
// request. It returns the credentials that are usable again, if any.
func (r *Router) waitForCredentialCooldown(ctx context.Context, credentials []store.Credential, now time.Time) []store.Credential {
	retry := r.retrySettings()
	if retry.MaxWait <= 0 {
		return nil
	}
	var waitable []store.Credential
	var waitUntil time.Time
	for _, credential := range credentials {
		if !credential.Enabled || credential.Status == "auth_required" || credential.Status == "disabled" {
			continue
		}
		until := credential.CooldownUntil
		if until.IsZero() || !until.After(now) || until.Sub(now) > retry.MaxWait {
			continue
		}
		waitable = append(waitable, credential)
		if waitUntil.IsZero() || until.Before(waitUntil) {
			waitUntil = until
		}
	}
	if len(waitable) == 0 || !retry.waitForCooldown(ctx, waitUntil, now) {
		return nil
	}
	return store.EligibleCredentials(waitable, time.Now())
}

func (r *Router) providerSupports(provider store.Provider, request canonical.Request) bool {
	capability := requestCapability(request)
	for _, supported := range r.registry.Capabilities(provider.Type) {
		if supported == "*" || supported == capability {
			return true
		}
	}
	return false
}

// routesForModel loads the provider priority chain saved by PPM (route_targets) for a public model ID.
// This is the runtime source of truth for which provider handles a model request.
func (r *Router) routesForModel(ctx context.Context, model store.PublicModel) ([]store.RouteTarget, error) {
	return r.modelRoutes(ctx, model, true)
}

// modelRoutes also serves capacity inspection, which must not advance rotation.
func (r *Router) modelRoutes(ctx context.Context, model store.PublicModel, rotate bool) ([]store.RouteTarget, error) {
	routeModelID := model.ID
	if model.Limits != nil {
		if source, ok := model.Limits["_auto_source_model"].(string); ok && strings.TrimSpace(source) != "" {
			routeModelID = source
		}
	}
	if len(model.ComboItems) == 0 {
		routes, err := r.store.Routes(ctx, routeModelID)
		if err != nil {
			return nil, err
		}
		if len(routes) > 0 {
			routes = r.withClusterRoute(routeModelID, routes)
			if rotate {
				routes = r.rotateRoutes(model.ID, routes)
			}
			return routes, nil
		}
		if providerPrefix, upstreamModel, ok := splitProviderModelSelector(model.ID); ok {
			provider, providerErr := r.store.ProviderByPrefix(ctx, providerPrefix)
			if providerErr == nil && provider.Enabled {
				return []store.RouteTarget{{
					ID:            "direct:" + model.ID,
					PublicModelID: model.ID,
					ProviderID:    provider.ID,
					UpstreamModel: upstreamModel,
					Priority:      100,
					Weight:        1,
					Enabled:       true,
				}}, nil
			}
		}
		return r.withClusterRoute(routeModelID, nil), nil
	}
	var result []store.RouteTarget
	for index, comboItem := range model.ComboItems {
		routes, err := r.store.Routes(ctx, comboItem.PublicModelID)
		if err != nil {
			return nil, err
		}
		filtered := make([]store.RouteTarget, 0, len(routes))
		for _, route := range routes {
			if comboItem.RouteTargetID == "" || route.ID == comboItem.RouteTargetID {
				filtered = append(filtered, route)
			}
		}
		direct := false
		if len(filtered) == 0 {
			if providerPrefix, upstreamModel, ok := splitProviderModelSelector(comboItem.PublicModelID); ok {
				provider, providerErr := r.store.ProviderByPrefix(ctx, providerPrefix)
				if providerErr == nil && provider.Enabled {
					filtered = []store.RouteTarget{{
						ID:            "direct:" + comboItem.PublicModelID,
						PublicModelID: comboItem.PublicModelID,
						ProviderID:    provider.ID,
						UpstreamModel: upstreamModel,
						Priority:      100,
						Weight:        1,
						Enabled:       true,
					}}
					direct = true
				}
			}
		}
		if comboItem.RouteTargetID == "" && !direct {
			filtered = r.withClusterRoute(comboItem.PublicModelID, filtered)
		}
		if rotate {
			filtered = r.rotateRoutes(comboItem.PublicModelID, filtered)
		}
		basePriority := (len(model.ComboItems) - index) * 1_000_000
		for _, route := range filtered {
			route.Priority = basePriority + route.Priority
			result = append(result, route)
		}
	}
	return result, nil
}

func (r *Router) assignProxy(ctx context.Context, selection *Selection) (bool, error) {
	poolIDs := selection.Credential.ProxyPoolIDs
	if len(poolIDs) == 0 {
		poolIDs = selection.Provider.ProxyPoolIDs
	}
	if len(poolIDs) == 0 {
		return true, nil
	}
	key := "proxy:" + selection.Provider.ID + ":" + selection.Credential.ID
	r.mu.Lock()
	start := r.rotation[key] % len(poolIDs)
	r.rotation[key] = (start + 1) % len(poolIDs)
	r.mu.Unlock()
	for offset := 0; offset < len(poolIDs); offset++ {
		poolID := poolIDs[(start+offset)%len(poolIDs)]
		pool, err := r.store.ProxyPool(ctx, poolID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !pool.Enabled {
			continue
		}
		selection.Credential.ProxyURL = pool.URL
		return true, nil
	}
	return false, nil
}

func (r *Router) rotateRoutes(modelID string, routes []store.RouteTarget) []store.RouteTarget {
	if len(routes) < 2 {
		return routes
	}
	r.mu.Lock()
	strategy := r.strategy
	r.mu.Unlock()
	if strategy == StrategyFillFirst {
		return routes
	}
	result := make([]store.RouteTarget, 0, len(routes))
	for start := 0; start < len(routes); {
		end := start + 1
		for end < len(routes) && routes[end].Priority == routes[start].Priority {
			end++
		}
		group := append([]store.RouteTarget(nil), routes[start:end]...)
		if len(group) > 1 {
			key := fmt.Sprintf("model:%s:%d", modelID, group[0].Priority)
			r.mu.Lock()
			total := 0
			for _, route := range group {
				weight := route.Weight
				if weight <= 0 {
					weight = 1
				}
				total += weight
			}
			slot := r.rotation[key] % total
			r.rotation[key] = (slot + 1) % total
			r.mu.Unlock()
			index := 0
			for candidateIndex, route := range group {
				weight := route.Weight
				if weight <= 0 {
					weight = 1
				}
				if slot < weight {
					index = candidateIndex
					break
				}
				slot -= weight
			}
			group = append(group[index:], group[:index]...)
		}
		result = append(result, group...)
		start = end
	}
	return result
}

// bootstrapBufferingEnabled reports whether a Codex stream from this provider
// should hold its handshake before the first byte reaches the client.
func (r *Router) bootstrapBufferingEnabled(provider store.Provider, request canonical.Request) bool {
	if provider.Type == ClusterProviderID && request.Source == canonical.ProtocolResponses {
		// A peer's failure before any output then fails over to the next route.
		return true
	}
	if provider.Type != "codex" || request.Source != canonical.ProtocolResponses {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.codexBootstrapBuffer
}

// sessionStartCredential resolves which credential a request should start from.
//
// The child's own binding always wins. A subagent (a request carrying a parent
// session id) with no binding of its own inherits the parent's credential when
// that credential can still serve this selection set. Looking up the parent never
// extends the parent's TTL: an active child must not keep a finished parent's
// binding alive. Returns "" when there is nothing to prefer.
func (r *Router) sessionStartCredential(modelID, sessionID, parentSessionID string) (credentialID, reason string) {
	if sessionID == "" {
		return "", ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.sessionAffinity {
		return "", ""
	}
	if own := r.liveSessionLocked(modelID + ":" + sessionID); own != "" {
		return own, "session-affinity"
	}
	if parentSessionID != "" && r.sessionSubagents {
		if inherited := r.liveSessionLocked(modelID + ":" + parentSessionID); inherited != "" {
			return inherited, "session-affinity-parent"
		}
	}
	return "", ""
}

// preferSession puts the session's credential at the head of selections. The
// credential only wins when it is still in the list, so a benched or removed
// account never resurrects itself through an old binding.
func (r *Router) preferSession(modelID, sessionID, parentSessionID string, selections []Selection) []Selection {
	if len(selections) < 2 {
		return selections
	}
	credentialID, reason := r.sessionStartCredential(modelID, sessionID, parentSessionID)
	if credentialID == "" {
		return selections
	}
	for index, selection := range selections {
		if selection.Credential.ID == credentialID {
			selection.RoutingReason = reason
			result := make([]Selection, 0, len(selections))
			result = append(result, selection)
			result = append(result, selections[:index]...)
			result = append(result, selections[index+1:]...)
			return result
		}
	}
	return selections
}

// liveSessionLocked returns the credential a live binding points at, deleting it
// when expired. Callers hold r.mu.
func (r *Router) liveSessionLocked(key string) string {
	binding, exists := r.sessions[key]
	if !exists {
		return ""
	}
	if time.Now().After(binding.ExpiresAt) {
		delete(r.sessions, key)
		return ""
	}
	return binding.CredentialID
}

// bindSession records that sessionID succeeded on credentialID.
//
// rebindOn decides whether a failover should move an existing binding:
// "any" always rebinds (the historical behaviour), "quota" moves it only when
// the previous credential failed with quota or auth status. A transient failure
// or an unavailable sticky credential therefore moves one request without
// dragging the session onto another account.
func (r *Router) bindSession(modelID, sessionID, credentialID string, previous FailureReason) {
	if sessionID == "" || credentialID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.sessionAffinity {
		return
	}
	key := modelID + ":" + sessionID
	if existingCredential := r.liveSessionLocked(key); existingCredential != "" && existingCredential != credentialID {
		if r.sessionRebindMode == config.SessionRebindQuota && !previous.IsQuota() {
			return
		}
	}
	if len(r.sessions) >= 4096 {
		now := time.Now()
		oldest := ""
		for key, binding := range r.sessions {
			if !binding.ExpiresAt.After(now) {
				delete(r.sessions, key)
				continue
			}
			if oldest == "" || binding.ExpiresAt.Before(r.sessions[oldest].ExpiresAt) {
				oldest = key
			}
		}
		if len(r.sessions) >= 4096 {
			delete(r.sessions, oldest)
		}
	}
	r.sessions[key] = sessionBinding{CredentialID: credentialID, ExpiresAt: time.Now().Add(r.sessionTTL)}
}

func routeMatches(route store.RouteTarget, request canonical.Request) bool {
	conditions := route.Conditions
	if len(conditions) == 0 {
		return true
	}
	if expected, exists := conditions["protocol"]; exists && !conditionContains(expected, string(request.Source)) {
		return false
	}
	if expected, exists := conditions["capability"]; exists {
		capability := ""
		if request.Metadata != nil {
			capability = fmt.Sprint(request.Metadata["capability"])
		}
		if !conditionContains(expected, capability) {
			return false
		}
	}
	if expected, exists := conditions["path"]; exists {
		path := ""
		if request.Metadata != nil {
			path = fmt.Sprint(request.Metadata["path"])
		}
		if !conditionContains(expected, path) {
			return false
		}
	}
	if expected, exists := conditions["stream"]; exists {
		if value, ok := expected.(bool); ok && value != request.Stream {
			return false
		}
	}
	if expected, exists := conditions["session_required"]; exists {
		if value, ok := expected.(bool); ok && value != (request.SessionID != "") {
			return false
		}
	}
	if maximum := conditionInt(conditions["max_tokens"]); maximum > 0 && request.MaxTokens > maximum {
		return false
	}
	if minimum := conditionInt(conditions["min_tokens"]); minimum > 0 && request.MaxTokens < minimum {
		return false
	}
	if expected, exists := conditions["api_key_id"]; exists {
		apiKeyID := ""
		if request.Metadata != nil {
			apiKeyID = fmt.Sprint(request.Metadata["client_api_key_id"])
		}
		if !conditionContains(expected, apiKeyID) {
			return false
		}
	}
	if expected, exists := conditions["team"]; exists {
		team := ""
		if request.Metadata != nil {
			team = fmt.Sprint(request.Metadata["team"])
		}
		if !conditionContains(expected, team) {
			return false
		}
	}
	return true
}

func conditionContains(expected any, actual string) bool {
	switch value := expected.(type) {
	case string:
		return value == "*" || value == actual
	case []string:
		for _, item := range value {
			if item == "*" || item == actual {
				return true
			}
		}
	case []any:
		for _, item := range value {
			if text := fmt.Sprint(item); text == "*" || text == actual {
				return true
			}
		}
	}
	return false
}

func conditionInt(value any) int {
	switch item := value.(type) {
	case int:
		return item
	case float64:
		return int(item)
	case json.Number:
		parsed, _ := item.Int64()
		return int(parsed)
	default:
		return 0
	}
}

func rawCapability(path string) string {
	switch {
	case path == "/v1/embeddings":
		return "embedding"
	case strings.HasPrefix(path, "/v1/images/"):
		return "image-output"
	case path == "/v1/audio/speech":
		return "tts"
	case path == "/v1/audio/transcriptions":
		return "stt"
	case strings.HasPrefix(path, "/v1/videos"):
		return "video-output"
	case path == "/v1/search":
		return "web-search"
	default:
		return ""
	}
}

func pinnedProvider(request canonical.Request) string {
	if request.Metadata == nil {
		return ""
	}
	value, ok := request.Metadata["pinned_provider"].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func providerMatchesPin(provider store.Provider, pin string) bool {
	pin = strings.TrimSpace(pin)
	if pin == "" {
		return true
	}
	if strings.EqualFold(provider.ID, pin) || strings.EqualFold(provider.Name, pin) || strings.EqualFold(provider.Type, pin) {
		return true
	}
	if strings.EqualFold(pin, "chatgpt") && provider.Type == "codex" {
		return true
	}
	return false
}

func disableFallback(request canonical.Request) bool {
	if request.Metadata == nil {
		return false
	}
	value, ok := request.Metadata["disable_fallback"].(bool)
	return ok && value
}

func shouldFallbackStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden || status == http.StatusNotFound || store.IsRetryableStatus(status)
}

func (r *Router) clearSuccessfulCooldown(ctx context.Context, selection Selection) {
	// A successful dispatch means upstream capacity for the pair has returned.
	r.clearModelAtCapacity(selection.Provider.ID, selection.Route.UpstreamModel)
	if selection.Credential.ID == "" {
		return
	}
	// Successful dispatch restores account health and clears only the attempted
	// upstream model; unrelated model backoffs on this account remain active.
	_ = r.store.ClearCredentialCooldown(ctx, selection.Credential.ID)
	_ = r.store.ClearModelCooldown(ctx, selection.Credential.ID, selection.Route.UpstreamModel)
}

func (r *Router) retrySettings() RetrySettings {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.retry
}

func (r *Router) setCredentialCooldown(ctx context.Context, providerID, credentialID, upstreamModel string, err error) {
	if localPolicyError(err) {
		return
	}
	if err == nil {
		return
	}
	status := providers.Status(err)
	if r.cooldowns.SkipCooldown(status) {
		return
	}
	if providers.Code(err) == providers.CodeUpstreamModelAtCapacity {
		// "Selected model is at capacity" is usually a short blip on one
		// account: rest that account for this model only and let the request
		// move on, benching the whole pair only when several accounts agree.
		r.noteModelAtCapacity(ctx, providerID, credentialID, upstreamModel, err)
		return
	}
	if credentialID == "" {
		return
	}
	count := 0
	if upstreamModel != "" {
		count = r.store.ModelCooldownCount(ctx, credentialID, upstreamModel)
	}
	until := credentialCooldownUntil(time.Now(), r.cooldowns, err, count)
	code := providers.Code(err)
	message := err.Error()
	if r.cooldowns.accountLevel(status) || upstreamModel == "" {
		_ = r.store.SetCooldown(ctx, credentialID, code, message, until)
		return
	}
	_ = r.store.SetModelCooldown(ctx, credentialID, upstreamModel, code, message, until, status, count+1)
}

func (r *Router) filterModelCooldowns(ctx context.Context, credentials []store.Credential, upstreamModel string, now time.Time) []store.Credential {
	if upstreamModel == "" {
		return credentials
	}
	retry := r.retrySettings()
	filtered := make([]store.Credential, 0, len(credentials))
	var waitable []store.Credential
	var waitUntil time.Time
	for _, credential := range credentials {
		until, err := r.store.ModelCooldownUntil(ctx, credential.ID, upstreamModel, now)
		if err != nil || until.IsZero() {
			filtered = append(filtered, credential)
			continue
		}
		// Remember credentials whose cooldown ends within the wait budget: if every
		// candidate is benched, waiting a moment for the best one beats failing or
		// falling through to a worse provider.
		if retry.MaxWait > 0 && until.Sub(now) <= retry.MaxWait {
			waitable = append(waitable, credential)
			if waitUntil.IsZero() || until.Before(waitUntil) {
				waitUntil = until
			}
		}
	}
	if len(filtered) == 0 && len(waitable) > 0 && retry.waitForCooldown(ctx, waitUntil, now) {
		return waitable
	}
	return filtered
}

func routingSessionID(request canonical.Request) string {
	if request.SessionID == "" {
		return ""
	}
	return sessionKey(request, request.SessionID)
}

// routingParentSessionID hashes the parent session a subagent turn reports. The
// hash includes the same client key and team as the child's, so a session from
// another key or team can never be inherited even if the raw id collides.
func routingParentSessionID(request canonical.Request) string {
	parent, _ := request.Metadata[config.ParentSessionMetadataKey].(string)
	if strings.TrimSpace(parent) == "" {
		return ""
	}
	return sessionKey(request, strings.TrimSpace(parent))
}

func sessionKey(request canonical.Request, sessionID string) string {
	// JSON tuple avoids ambiguous separators and includes authenticated ownership.
	encoded, _ := json.Marshal([]string{requestClientAPIKeyID(request), fmt.Sprint(request.Metadata["team"]), sessionID})
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}
