// Package gateway implements the request pipeline (PRD §8):
// auth key -> guard -> route resolve -> provider adapter -> normalize -> log.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/myrouter/myrouter/internal/guard"
	"github.com/myrouter/myrouter/internal/logx"
	"github.com/myrouter/myrouter/internal/model"
	"github.com/myrouter/myrouter/internal/provider"
	"github.com/myrouter/myrouter/internal/secret"
	"github.com/myrouter/myrouter/internal/store"
)

// Gateway executes OpenAI-compatible gateway requests.
type Gateway struct {
	db       *store.DB
	registry *provider.Registry
	box      *secret.Box
	guard    *guard.Engine
	identity *guard.Identity
	client   *http.Client
	log      *logx.Logger
	version  string
	live     *liveTracker
	breaker  *breaker

	identityMu sync.RWMutex
	rrMu       sync.Mutex
	rr         map[string]uint64

	// stickyMu guards prefix→target affinity (prefix-aware routing).
	stickyMu sync.Mutex
	sticky   map[string]stickyEntry
}

// stickyEntry pins a skills-context hash to a target index with a short TTL.
// Fail-open: expired or failing targets are simply skipped.
type stickyEntry struct {
	targetID string
	exp      time.Time
}

// stickyTTL bounds how long a prefix affinity lasts.
const stickyTTL = 60 * time.Second

// stickyKey hashes the skills context prefix for a route.
func stickyKey(routeID, prefixHash string) string { return routeID + "|" + prefixHash }

// Options configures a Gateway.
type Options struct {
	DB       *store.DB
	Registry *provider.Registry
	Box      *secret.Box
	Guard    *guard.Engine
	Identity *guard.Identity
	Client   *http.Client
	Log      *logx.Logger
	Version  string
}

// New builds a Gateway.
func New(o Options) *Gateway {
	if o.Client == nil {
		o.Client = provider.NewHTTPClient()
	}
	if o.Log == nil {
		o.Log = logx.Default()
	}
	return &Gateway{
		db: o.DB, registry: o.Registry, box: o.Box, guard: o.Guard,
		identity: o.Identity, client: o.Client, log: o.Log, version: o.Version,
		live: newLiveTracker(), breaker: newBreaker(), rr: map[string]uint64{},
		sticky: map[string]stickyEntry{},
	}
}

// SetIdentity swaps the trusted-proxy configuration (called when settings change).
func (g *Gateway) SetIdentity(id *guard.Identity) {
	g.identityMu.Lock()
	g.identity = id
	g.identityMu.Unlock()
}

func (g *Gateway) identityFor() *guard.Identity {
	g.identityMu.RLock()
	defer g.identityMu.RUnlock()
	return g.identity
}

// OpenAIModel is the /v1/models entry shape.
type OpenAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// ListModels returns enabled route aliases as OpenAI-style models.
func (g *Gateway) ListModels(ctx context.Context) ([]OpenAIModel, error) {
	routes, err := g.db.ListRoutes()
	if err != nil {
		return nil, err
	}
	out := make([]OpenAIModel, 0, len(routes))
	for _, r := range routes {
		if !r.Enabled || !routeHasUsableTarget(r) {
			continue
		}
		out = append(out, OpenAIModel{ID: r.Alias, Object: "model", Created: r.CreatedAt, OwnedBy: "myrouter"})
	}
	return out, nil
}

// routeHasUsableTarget reports whether any target can serve. The store folds
// provider.enabled and model.available into Target.Available, so a route that
// only points at disabled providers is not advertised to clients.
func routeHasUsableTarget(r model.Route) bool {
	for _, t := range r.Targets {
		if t.Available {
			return true
		}
	}
	return false
}

// AuthResult is the outcome of API-key authentication.
type AuthResult struct {
	Key *model.APIKey
	IP  string
}

// Authenticate resolves a bearer token to an API key.
func (g *Gateway) Authenticate(r *http.Request) (*AuthResult, error) {
	token := bearerToken(r)
	if token == "" {
		return nil, errUnauthorized("missing API key")
	}
	key, err := g.db.APIKeyByHash(store.HashToken(token))
	if err != nil {
		return nil, errUnauthorized("invalid API key")
	}
	if !key.Enabled {
		return nil, errUnauthorized("API key is disabled")
	}
	if key.ExpiresAt != nil && *key.ExpiresAt <= store.Now() {
		return nil, errUnauthorized("API key has expired")
	}
	return &AuthResult{Key: key, IP: g.identityFor().ClientIP(r)}, nil
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	// OpenAI clients sometimes use api-key header (Azure style).
	if v := r.Header.Get("api-key"); v != "" {
		return strings.TrimSpace(v)
	}
	return ""
}

// ChatInput is a parsed OpenAI chat request.
type ChatInput struct {
	Model       string
	Messages    []provider.ChatMessage
	System      string
	MaxTokens   int
	Temperature *float64
	TopP        *float64
	Stream      bool
	Headers     http.Header
	Extra       map[string]any
	// SystemExtra is server-side context assembled by skills (retrieval, notes,
	// vision). Adapters merge it after the client's own system prompt.
	SystemExtra string
}

// ParseChat decodes an OpenAI chat completions body.
func ParseChat(body []byte) (*ChatInput, error) {
	var raw struct {
		Model       string                 `json:"model"`
		Messages    []provider.ChatMessage `json:"messages"`
		MaxTokens   int                    `json:"max_tokens"`
		Temperature *float64               `json:"temperature"`
		TopP        *float64               `json:"top_p"`
		Stream      bool                   `json:"stream"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("invalid JSON body")
	}
	if strings.TrimSpace(raw.Model) == "" {
		return nil, fmt.Errorf("model is required")
	}
	if len(raw.Messages) == 0 {
		return nil, fmt.Errorf("messages must not be empty")
	}
	in := &ChatInput{
		Model: raw.Model, Messages: raw.Messages, MaxTokens: raw.MaxTokens,
		Temperature: raw.Temperature, TopP: raw.TopP, Stream: raw.Stream,
		Extra: map[string]any{},
	}
	var generic map[string]any
	if err := json.Unmarshal(body, &generic); err == nil {
		for _, k := range []string{"stop", "presence_penalty", "frequency_penalty", "seed", "response_format", "user", "top_k", "tools", "tool_choice", "parallel_tool_calls", "reasoning_effort", "reasoning"} {
			if v, ok := generic[k]; ok {
				in.Extra[k] = v
			}
		}
	}
	for _, m := range in.Messages {
		if m.Role == "system" {
			if in.System != "" {
				in.System += "\n\n"
			}
			in.System += m.Text()
		}
	}
	return in, nil
}

// EstimateTokens approximates input tokens (4 chars ≈ 1 token).
func EstimateTokens(messages []provider.ChatMessage) int {
	n := 0
	for _, m := range messages {
		n += len(m.Content)/4 + 4
	}
	if n < 1 {
		n = 1
	}
	return n
}

// contextExceededMessage fail-fast pre-flight: returns "" when the request
// fits, otherwise a clear message with the remaining budget. EstTokens is a
// coarse len/4 estimate, so this only catches requests that definitely cannot
// fit — preventing a mysterious mid-stream "out of context" death.
func contextExceededMessage(estTokens, maxTokens, window int) string {
	if window <= 0 {
		return ""
	}
	want := estTokens + maxTokens
	if want <= 0 {
		want = estTokens
	}
	if want <= window {
		return ""
	}
	budget := window - estTokens
	if budget < 0 {
		budget = 0
	}
	return fmt.Sprintf("context exceeded: estimated input %d tokens + max_tokens %d exceeds model context window %d (remaining budget ~%d tokens); shorten the conversation or raise the route to a larger-context model",
		estTokens, maxTokens, window, budget)
}

// PreparedRequest bundles everything needed to execute a call.
type PreparedRequest struct {
	RequestID string
	Input     *ChatInput
	Route     *model.Route
	APIKey    *model.APIKey
	IP        string
	DeviceID  string
	DeviceFP  string
	UserAgent string
	EstTokens int
	Started   time.Time

	// Skills state for this request.
	SkillTrace    string
	CaptureSkills []model.Skill
	CaptureUser   string
}

// GuardRequest builds the Guard evaluation request.
func (p *PreparedRequest) GuardRequest(prov *model.Provider) *guard.Request {
	return &guard.Request{
		APIKey: p.APIKey, Route: p.Route, Provider: prov, IP: p.IP,
		DeviceID: p.DeviceID, DeviceFP: p.DeviceFP, UserAgent: p.UserAgent,
		Model: p.Input.Model, EstTokens: p.EstTokens,
	}
}

// Outcome is the result of executing a request.
type Outcome struct {
	Response *provider.ChatResponse
	Stream   <-chan provider.StreamEvent
	Model    *model.Model
	Provider *model.Provider
	Trace    []model.TraceStep
	Err      *provider.Error
	Fallback bool
	Latency  time.Duration
	// StreamStarted reports whether the upstream stream began successfully.
	StreamStarted bool
	InTokens      int
	OutTokens     int
}

// AttemptResult is the normalized result of one target attempt.
type AttemptResult struct {
	Resp    *provider.ChatResponse
	Stream  <-chan provider.StreamEvent
	Err     *provider.Error
	Latency time.Duration
}

// decryptCredential loads and decrypts a provider credential.
func (g *Gateway) decryptCredential(providerID string) (string, error) {
	ct, nonce, err := g.db.CredentialFor(providerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	return g.box.Decrypt(ct, nonce)
}

// SkillPrefixHash is the short hash of the injected skills context used for
// prefix-aware routing. Empty when no skills context was injected.
func (p *PreparedRequest) SkillPrefixHash() string {
	s := strings.TrimSpace(p.Input.SystemExtra)
	if s == "" {
		return ""
	}
	if len(s) > 2000 {
		s = s[:2000]
	}
	sum := 0
	for i := 0; i < len(s); i++ {
		sum = sum*31 + int(s[i])
	}
	return fmt.Sprintf("%x", sum)
}

// stickyOrder moves the pinned target (if still present) to the front.
// Expired entries are dropped. Never reorders on miss.
func (g *Gateway) stickyOrder(routeID, prefix string, targets []model.RouteTarget) []model.RouteTarget {
	g.stickyMu.Lock()
	defer g.stickyMu.Unlock()
	e, ok := g.sticky[stickyKey(routeID, prefix)]
	if !ok || time.Now().After(e.exp) {
		delete(g.sticky, stickyKey(routeID, prefix))
		return targets
	}
	for i, t := range targets {
		if t.ModelID == e.targetID {
			if i == 0 {
				return targets
			}
			out := make([]model.RouteTarget, 0, len(targets))
			out = append(out, t)
			out = append(out, targets[:i]...)
			out = append(out, targets[i+1:]...)
			return out
		}
	}
	return targets
}

// stickyRecord pins prefix→target after a success.
func (g *Gateway) stickyRecord(routeID, prefix, targetID string) {
	if prefix == "" || targetID == "" {
		return
	}
	g.stickyMu.Lock()
	g.sticky[stickyKey(routeID, prefix)] = stickyEntry{targetID: targetID, exp: time.Now().Add(stickyTTL)}
	g.stickyMu.Unlock()
}

// maxTargetAttempts bounds how many real upstream calls one request may make
// when a route contains a large account pool. Cheap skips (disabled provider,
// cooldown) do not count; only calls that reach a provider do.
const maxTargetAttempts = 12

// Streaming lifecycle: a stream is killed when no chunk arrives for
// streamIdleTimeout (stalled upstream) or after streamMaxTotal (absolute
// cap). A slow-but-flowing generation is never cut — cutting a healthy
// stream wastes upstream quota and pushes clients into retry storms.
// Override via MYROUTER_STREAM_IDLE / MYROUTER_STREAM_MAX (Go durations).
const (
	defaultStreamIdle = 90 * time.Second
	defaultStreamMax  = 15 * time.Minute
)

func streamIdleTimeout() time.Duration {
	if v := os.Getenv("MYROUTER_STREAM_IDLE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultStreamIdle
}

func streamMaxTotal() time.Duration {
	if v := os.Getenv("MYROUTER_STREAM_MAX"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultStreamMax
}

// cooldownWaitMax bounds how long a request is held when every route target
// is in breaker cooldown. Holding instead of failing immediately turns a hard
// 429 into visible latency — the client shows "loading" and continues the
// same turn instead of being cut and retried by hand. 0 disables the wait.
func cooldownWaitMax() time.Duration {
	if v := os.Getenv("MYROUTER_COOLDOWN_WAIT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			return d
		}
	}
	return 90 * time.Second
}

// execute attempts the primary target then each fallback in order. Fallback is
// only triggered for categories listed in the route's fallback_on set
// (default: 429, timeout, 5xx, network).
func (g *Gateway) execute(ctx context.Context, prep *PreparedRequest) (*Outcome, error) {
	route, err := g.db.RouteByID(prep.Route.ID)
	if err != nil {
		return nil, err
	}
	if !route.Enabled {
		return nil, &AuthError{Message: "route is disabled"}
	}
	if len(route.Targets) == 0 {
		return nil, &AuthError{Message: "route has no targets"}
	}

	eligible := fallbackSet(route.FallbackOn)
	retries := route.Retry
	if retries < 0 {
		retries = 0
	}
	timeout := time.Duration(route.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	budget := len(route.Targets)
	if budget > maxTargetAttempts {
		budget = maxTargetAttempts
	}
	totalDeadline := prep.Started.Add(timeout + time.Duration(budget)*timeout/2)
	if prep.Input.Stream {
		// Streaming gets a generous absolute cap instead of the retry-window
		// math above; per-chunk liveness is enforced by the idle watchdog.
		totalDeadline = prep.Started.Add(timeout + streamMaxTotal())
	}

	// round_robin rotates the starting account per request so a pool of
	// accounts shares load. priority keeps the declared order and only moves
	// to the next target when the current one fails.
	targets := route.Targets
	if route.Strategy == "round_robin" && len(targets) > 1 {
		start := g.nextRR(route.ID, len(targets))
		ordered := make([]model.RouteTarget, 0, len(targets))
		ordered = append(ordered, targets[start:]...)
		ordered = append(ordered, targets[:start]...)
		targets = ordered
	}
	// Prefix-aware routing (after RR so equal prefixes converge): same
	// skills-context hash sticks to the same target within TTL (cache hit).
	// Fail-open: miss/expired/down falls through to the current order.
	// Fallback chain is preserved.
	if prefix := prep.SkillPrefixHash(); prefix != "" && len(targets) > 1 {
		targets = g.stickyOrder(route.ID, prefix, targets)
	}

	out := &Outcome{Trace: []model.TraceStep{}, Provider: &model.Provider{}}
	var lastCooldown *provider.Error
	attempt := 0
	networkAttempts := 0
	waitMax := cooldownWaitMax()
	for pass := 0; ; pass++ {
		lastCooldown = nil
		var minCooldown time.Duration
		for idx, t := range targets {
			if networkAttempts >= maxTargetAttempts {
				break
			}
			mdl, err := g.db.ModelByID(t.ModelID)
			if err != nil {
				continue
			}
			prov, err := g.db.ProviderByID(mdl.ProviderID)
			if err != nil || !prov.Enabled || !mdl.Available {
				out.Trace = append(out.Trace, model.TraceStep{
					Attempt: attempt + 1, Target: mdl.ModelID, Provider: provName(prov), Outcome: "skipped",
					Category: "unavailable", Message: "provider disabled or model unavailable",
				})
				attempt++
				continue
			}
			if allowed, cooldownCat := g.breaker.allow(prov.ID, mdl.ModelID); !allowed {
				if d := g.breaker.remaining(prov.ID, mdl.ModelID); d > 0 && (minCooldown == 0 || d < minCooldown) {
					minCooldown = d
				}
				lastCooldown = &provider.Error{
					Category: cooldownCat,
					Message:  "provider cooling down after " + string(cooldownCat),
				}
				out.Trace = append(out.Trace, model.TraceStep{
					Attempt: attempt + 1, Target: mdl.ModelID, Provider: prov.Name, Outcome: "skipped",
					Category: "cooldown", Message: lastCooldown.Message,
				})
				attempt++
				continue
			}

			var lastErr *provider.Error
			for r := 0; r <= retries; r++ {
				if networkAttempts >= maxTargetAttempts {
					break
				}
				networkAttempts++
				attempt++
				var attemptCtx context.Context
				var cancel context.CancelFunc
				var connGuard *time.Timer
				if prep.Input.Stream {
					// A stream must not be bounded by the route timeout: a slow
					// but flowing generation would be cut mid-stream, and every
					// cut still burns upstream quota. The stream watchdog (below)
					// owns the stream lifetime; this guard only covers the
					// connection phase (no response headers within the timeout).
					attemptCtx, cancel = context.WithCancel(ctx)
					connGuard = time.AfterFunc(timeout, cancel)
				} else {
					attemptCtx, cancel = context.WithDeadline(ctx, minTime(totalDeadline, time.Now().Add(timeout)))
				}
				start := time.Now()
				res, perr := g.attemptOnce(attemptCtx, prep, mdl, prov)
				if connGuard != nil {
					connGuard.Stop()
				}
				latency := time.Since(start)

				// An upstream HTTP 200 whose message carries no content is not an
				// answer. Reasoning models can end their turn inside the
				// reasoning block, so the client would see an empty turn and
				// the agent would keep retrying without progress. When another
				// target is available in the chain, treat this as a failed
				// attempt so the route advances to the next model. The last
				// target keeps its current behavior (return what upstream
				// gave us).
				if perr == nil && idx+1 < len(targets) {
					if res.Stream != nil {
						peeked, ok, perr2 := awaitFirstContent(attemptCtx, res.Stream, streamIdleTimeout())
						switch {
						case perr2 != nil:
							perr = perr2
						case !ok:
							perr = &provider.Error{Category: provider.CatEmptyResponse, Message: "upstream returned an empty stream"}
						default:
							res.Stream = peeked
						}
					} else if isEmptyResponse(res.Resp) {
						perr = &provider.Error{Category: provider.CatEmptyResponse, Message: "upstream returned an empty response"}
					}
				}

				if perr == nil {
					out.Trace = append(out.Trace, model.TraceStep{
						Attempt: attempt, Target: mdl.ModelID, Provider: prov.Name, Outcome: "success",
						StatusCode: res.StatusCode, LatencyMS: latency.Milliseconds(),
					})
					out.Model = mdl
					out.Provider = prov
					out.Response = res.Resp
					// Streaming responses return while the upstream body is still
					// being read. The per-attempt context must stay alive until the
					// stream is drained, otherwise cancel() would abort it before
					// the first chunk reaches the client.
					if res.Stream != nil {
						out.Stream = streamWatchdog(ctx, res.Stream, cancel, streamIdleTimeout(), time.Until(totalDeadline))
					} else {
						out.Stream = nil
						cancel()
					}
					out.StreamStarted = res.Stream != nil
					out.Fallback = idx > 0
					out.Latency = latency
					out.Err = nil // a later target succeeded; clear earlier failures
					g.breaker.success(prov.ID, mdl.ModelID)
					g.stickyRecord(route.ID, prep.SkillPrefixHash(), mdl.ID)
					return out, nil
				}
				cancel()

				lastErr = perr
				out.Trace = append(out.Trace, model.TraceStep{
					Attempt: attempt, Target: mdl.ModelID, Provider: prov.Name, Outcome: "error",
					Category: string(perr.Category), StatusCode: perr.StatusCode,
					LatencyMS: latency.Milliseconds(), Message: perr.Message,
				})
				g.breaker.fail(prov.ID, mdl.ModelID, perr.Category)
				if !provider.FallbackEligible(perr.Category) || !eligible[string(perr.Category)] {
					out.Err = perr
					out.Model = mdl
					out.Provider = prov
					out.Latency = latency
					return out, nil
				}
				// A billing block or a rate limit will not clear inside a retry
				// window; move to the next target immediately instead of burning
				// another upstream call for the same rejection.
				if perr.Category == provider.CatBilling || perr.Category == provider.CatRateLimit {
					break
				}
				// Bounded exponential backoff with jitter before retrying.
				if r < retries {
					select {
					case <-time.After(jitter(50 * time.Millisecond)):
					case <-ctx.Done():
						out.Err = &provider.Error{Category: provider.CatTimeout, Message: "request cancelled"}
						return out, nil
					}
				}
			}
			if lastErr != nil {
				out.Err = lastErr
				out.Model = mdl
				out.Provider = prov
			}
		}
		// Cooldown wait: every target was skipped because the breaker is
		// cooling down. Hold the request until the earliest cooldown clears
		// (bounded by MYROUTER_COOLDOWN_WAIT) and run the target loop once
		// more. The client sees latency ("loading") instead of a 429.
		if pass > 0 || out.Err != nil || lastCooldown == nil || minCooldown <= 0 || waitMax <= 0 {
			break
		}
		wait := minCooldown
		if wait > waitMax {
			wait = waitMax
		}
		out.Trace = append(out.Trace, model.TraceStep{
			Attempt: attempt + 1, Target: "-", Outcome: "waited", Category: "cooldown",
			Message: fmt.Sprintf("waiting %s for cooldown", wait.Round(time.Millisecond)),
		})
		attempt++
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			out.Err = &provider.Error{Category: provider.CatTimeout, Message: "request cancelled while waiting for cooldown"}
			return out, nil
		}
	}
	if out.Err == nil {
		if lastCooldown != nil {
			out.Err = lastCooldown
		} else {
			out.Err = &provider.Error{Category: provider.CatUnknown, Message: "all route targets failed"}
		}
	}
	return out, nil
}

type singleResult struct {
	Resp       *provider.ChatResponse
	Stream     <-chan provider.StreamEvent
	StatusCode int
}

// cancelWhenDone forwards the provider stream and releases the per-attempt
// context only after the upstream stream ends (or the client goes away).
// Without this, cancelling right after StreamChat returns kills the in-flight
// HTTP response before the first chunk can be proxied.
func cancelWhenDone(ctx context.Context, in <-chan provider.StreamEvent, cancel context.CancelFunc) <-chan provider.StreamEvent {
	out := make(chan provider.StreamEvent)
	go func() {
		defer close(out)
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-in:
				if !ok {
					return
				}
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

// streamWatchdog forwards the provider stream and releases the per-attempt
// context when the stream ends, when no chunk arrives within idle (stalled
// upstream), or when maxWait elapses (absolute cap). The idle timer resets on
// every upstream event, so generation speed no longer matters — only
// liveness does. A background drain keeps reading `in` after the watchdog
// returns so the adapter goroutine can finish and close its channel.
func streamWatchdog(ctx context.Context, in <-chan provider.StreamEvent, cancel context.CancelFunc, idle, maxWait time.Duration) <-chan provider.StreamEvent {
	out := make(chan provider.StreamEvent)
	go func() {
		defer close(out)
		defer cancel()
		if maxWait <= 0 {
			maxWait = idle
		}
		idleT := time.NewTimer(idle)
		defer idleT.Stop()
		maxT := time.NewTimer(maxWait)
		defer maxT.Stop()
		defer func() {
			go func() {
				for range in {
				}
			}()
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-idleT.C:
				return
			case <-maxT.C:
				return
			case ev, ok := <-in:
				if !ok {
					return
				}
				if !idleT.Stop() {
					select {
					case <-idleT.C:
					default:
					}
				}
				idleT.Reset(idle)
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

// attemptOnce performs a single provider call (streaming or not).
func (g *Gateway) attemptOnce(ctx context.Context, prep *PreparedRequest, mdl *model.Model, prov *model.Provider) (*singleResult, *provider.Error) {
	apiKey, err := g.decryptCredential(prov.ID)
	if err != nil {
		return nil, &provider.Error{Category: provider.CatUnknown, Message: "cannot decrypt provider credential", Err: err}
	}
	adapter := g.registry.Get(prov.Type)
	creds := provider.Credentials{APIKey: apiKey, BaseURL: prov.BaseURL}
	req := provider.ChatRequest{
		Model: mdl.ModelID, Messages: prep.Input.Messages, MaxTokens: prep.Input.MaxTokens,
		Temperature: prep.Input.Temperature, TopP: prep.Input.TopP, Stream: prep.Input.Stream,
		System: prep.Input.System, SystemExtra: prep.Input.SystemExtra,
		Headers: prep.Input.Headers, Extra: prep.Input.Extra,
		Effort: provider.NormalizeEffort(prep.Route.Effort),
	}
	if req.MaxTokens == 0 {
		req.MaxTokens = 16384
	}
	// Cap output at 384K (OpenCode limit.output); never lower a user value,
	// pass streaming and non-streaming through identically.
	if req.MaxTokens > 384000 {
		req.MaxTokens = 384000
	}
	if prep.Input.Stream {
		ch, err := adapter.StreamChat(ctx, creds, mdl.ModelID, req)
		if err != nil {
			return nil, provider.AsError(err)
		}
		return &singleResult{Stream: ch, StatusCode: http.StatusOK}, nil
	}
	resp, err := adapter.Chat(ctx, creds, mdl.ModelID, req)
	if err != nil {
		return nil, provider.AsError(err)
	}
	return &singleResult{Resp: resp, StatusCode: http.StatusOK}, nil
}

func provName(p *model.Provider) string {
	if p == nil {
		return ""
	}
	return p.Name
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func fallbackSet(csv string) map[string]bool {
	if strings.TrimSpace(csv) == "" {
		csv = "rate_limit,timeout,upstream_5xx,network,billing,empty_response"
	}
	out := map[string]bool{}
	for _, p := range store.SplitCSV(csv) {
		out[p] = true
	}
	return out
}

// errUnauthorized builds a 401.
func errUnauthorized(msg string) error { return &AuthError{Message: msg} }

// AuthError signals an authentication failure at the gateway boundary.
type AuthError struct{ Message string }

func (e *AuthError) Error() string { return e.Message }

// WriteOpenAIError writes an OpenAI-style error body.
func WriteOpenAIError(w http.ResponseWriter, status int, errType, code, message string, retryAfter int) {
	w.Header().Set("Content-Type", "application/json")
	if retryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    code,
		},
	})
}

// jitter returns a randomized backoff duration.
func jitter(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	return base + time.Duration(rand.Int63n(int64(base)))
}

var _ = io.EOF
