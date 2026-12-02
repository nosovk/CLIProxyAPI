package executor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const (
	antigravityDefaultTieredFallbackCooldown = 120 * time.Second
	antigravityMaxTieredFallbackCooldown     = 5 * time.Hour
	antigravityNegativeKVCacheTTL            = 30 * time.Second

	antigravityHeaderDisableTieredFallback         = "X-CPA-Disable-Tiered-Fallback"
	antigravityHeaderTieredFallbackModel           = "X-CPA-Tiered-Fallback-Model"
	antigravityHeaderTieredFallbackCooldownSeconds = "X-CPA-Tiered-Fallback-Cooldown-Seconds"
)

var antigravityDefaultTieredFallbacks = map[string]string{
	"gemini-4-hydrogen-xhigh":  "gemini-4-hydrogen-tiered-xhigh",
	"gemini-4-hydrogen-high":   "gemini-4-hydrogen-tiered-high",
	"gemini-4-hydrogen":        "gemini-4-hydrogen-tiered-xhigh",
	"gemini-3.8-flash-high":    "gemini-3.8-flash-tiered",
	"gemini-3.8-flash":         "gemini-3.8-flash-tiered",
	"gemini-3.8-flash-low":     "gemini-3.8-flash-tiered",
	"gemini-3.8-flash-minimal": "gemini-3.8-flash-tiered",
}

var antigravityResponseModelAliases = map[string]string{
	"gemini-4-hydrogen-tiered-xhigh": "gemini-4-hydrogen",
	"gemini-4-hydrogen-tiered-high":  "gemini-4-hydrogen",
	"gemini-4-hydrogen-tiered":       "gemini-4-hydrogen",
	"gemini-3.8-flash-tiered":        "gemini-3.8-flash",
	"gemini-4-argon-trial":           "gemini-4-argon",
}

type antigravityTieredFallbackEntry struct {
	tieredModel    string
	expiresAt      time.Time
	kvCheckedUntil time.Time
}

var antigravityTieredFallbackCache sync.Map

func antigravityTieredFallbackKey(auth *cliproxyauth.Auth, baseModel string) string {
	if auth == nil {
		return ""
	}
	scope := strings.TrimSpace(antigravityTransportScope(auth))
	normModel := strings.ToLower(strings.TrimSpace(baseModel))
	if scope == "" || normModel == "" {
		return ""
	}
	return scope + "|" + normModel
}

func antigravityTieredFallbackKVKey(auth *cliproxyauth.Auth, baseModel string) string {
	if auth == nil {
		return ""
	}
	authID := strings.TrimSpace(auth.ID)
	normModel := strings.ToLower(strings.TrimSpace(baseModel))
	if authID == "" || normModel == "" {
		return ""
	}
	return "cpa:antigravity:tiered-fallback:" + authID + ":" + homekv.HashKeyPart(normModel)
}

// antigravityResolveTieredFallback resolves the tiered fallback upstream model and
// short-circuit cache TTL for baseModel, honoring override and disable headers.
func antigravityResolveTieredFallback(baseModel string, headers http.Header) (string, time.Duration, bool) {
	trimmedBase := strings.TrimSpace(baseModel)
	if trimmedBase == "" {
		return "", 0, false
	}
	if headers != nil {
		disableRaw := strings.TrimSpace(headers.Get(antigravityHeaderDisableTieredFallback))
		if disableRaw == "1" || strings.EqualFold(disableRaw, "true") {
			return "", 0, false
		}
	}

	var fallbackModel string
	if headers != nil {
		fallbackModel = strings.TrimSpace(headers.Get(antigravityHeaderTieredFallbackModel))
	}
	if fallbackModel == "" {
		fallbackModel = antigravityDefaultTieredFallbacks[strings.ToLower(trimmedBase)]
	}
	if fallbackModel == "" || strings.EqualFold(fallbackModel, trimmedBase) {
		return "", 0, false
	}

	cooldownTTL := antigravityDefaultTieredFallbackCooldown
	if headers != nil {
		if rawTTL := strings.TrimSpace(headers.Get(antigravityHeaderTieredFallbackCooldownSeconds)); rawTTL != "" {
			if secs, err := strconv.Atoi(rawTTL); err == nil && secs >= 0 {
				cooldownTTL = time.Duration(secs) * time.Second
			}
		}
	}
	return fallbackModel, cooldownTTL, true
}

// antigravityEffectiveTieredFallbackTTL computes the cache TTL for a triggered
// tiered fallback by extending configuredTTL with Google's retry delay (when larger),
// capped at antigravityMaxTieredFallbackCooldown. A non-positive configuredTTL disables caching.
func antigravityEffectiveTieredFallbackTTL(configuredTTL time.Duration, body []byte, headers http.Header) time.Duration {
	if configuredTTL <= 0 {
		return 0
	}
	ttl := configuredTTL
	if retryAfter, err := helps.ParseRetryDelay(body); err == nil && retryAfter != nil && *retryAfter > ttl {
		ttl = *retryAfter
	}
	if headers != nil {
		if secs, err := strconv.Atoi(strings.TrimSpace(headers.Get("Retry-After"))); err == nil && secs > 0 {
			if headerTTL := time.Duration(secs) * time.Second; headerTTL > ttl {
				ttl = headerTTL
			}
		}
	}
	if ttl > antigravityMaxTieredFallbackCooldown {
		ttl = antigravityMaxTieredFallbackCooldown
	}
	return ttl
}

// antigravityAuthSupportsTieredModel checks whether auth supports and is currently
// eligible to serve tieredModel based on ModelStates, excluded_models, persisted
// antigravity_capability_hints, and the global model registry.
func antigravityAuthSupportsTieredModel(auth *cliproxyauth.Auth, baseModel, tieredModel string, now time.Time) bool {
	if auth == nil || strings.TrimSpace(tieredModel) == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	normTiered := strings.TrimSpace(tieredModel)

	for stateModel, state := range auth.ModelStates {
		if state == nil || !strings.EqualFold(strings.TrimSpace(stateModel), normTiered) {
			continue
		}
		if state.Status == cliproxyauth.StatusDisabled {
			return false
		}
		if !state.NextRetryAfter.IsZero() && now.Before(state.NextRetryAfter) {
			return false
		}
		if state.Quota.Exceeded && !state.Quota.NextRecoverAt.IsZero() && now.Before(state.Quota.NextRecoverAt) {
			return false
		}
	}

	if auth.Metadata != nil {
		if rawExcluded, exists := auth.Metadata["excluded_models"]; exists && metadataContainsAntigravityModel(rawExcluded, normTiered) {
			return false
		}
		if rawHints, ok := auth.Metadata["antigravity_capability_hints"].(map[string]any); ok && rawHints != nil {
			if rawModels, hasModels := rawHints["model_ids"]; hasModels && rawModels != nil {
				if models := extractAntigravityModelStrings(rawModels); len(models) > 0 {
					for _, id := range models {
						if strings.EqualFold(id, normTiered) {
							return true
						}
					}
					return false
				}
			}
		}
	}

	if authID := strings.TrimSpace(auth.ID); authID != "" {
		if reg := registry.GetGlobalRegistry(); reg != nil && reg.ClientSupportsModel(authID, baseModel) {
			return reg.ClientSupportsModel(authID, normTiered)
		}
	}
	return true
}

func extractAntigravityModelStrings(raw any) []string {
	switch items := raw.(type) {
	case []string:
		out := make([]string, 0, len(items))
		for _, item := range items {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(items))
		for _, item := range items {
			s, ok := item.(string)
			if !ok {
				continue
			}
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	default:
		return nil
	}
}

func metadataContainsAntigravityModel(raw any, target string) bool {
	for _, model := range extractAntigravityModelStrings(raw) {
		if strings.EqualFold(model, target) {
			return true
		}
	}
	return false
}

// antigravityShouldUseTieredImmediately reports whether recent 429 history for
// (auth, baseModel) warrants skipping straight to the tiered model, backed by
// both the in-process negative/positive cache and home KV storage.
func antigravityShouldUseTieredImmediately(ctx context.Context, auth *cliproxyauth.Auth, baseModel string, now time.Time) bool {
	key := antigravityTieredFallbackKey(auth, baseModel)
	if key == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	if raw, ok := antigravityTieredFallbackCache.Load(key); ok {
		entry, valid := raw.(antigravityTieredFallbackEntry)
		if !valid {
			antigravityTieredFallbackCache.Delete(key)
		} else if !entry.expiresAt.IsZero() {
			if now.Before(entry.expiresAt) {
				return true
			}
			antigravityTieredFallbackCache.Delete(key)
		} else if !entry.kvCheckedUntil.IsZero() && now.Before(entry.kvCheckedUntil) {
			return false
		}
	}

	kvKey := antigravityTieredFallbackKVKey(auth, baseModel)
	client, homeMode, errClient := currentAntigravityKVClient()
	if !homeMode || errClient != nil || client == nil || kvKey == "" {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, found, errGet := client.KVGet(ctx, kvKey)
	if errGet != nil {
		log.Debugf("antigravity executor: tiered fallback kv read error: %v", errGet)
		return false
	}
	if !found {
		antigravityTieredFallbackCache.Store(key, antigravityTieredFallbackEntry{
			kvCheckedUntil: now.Add(antigravityNegativeKVCacheTTL),
		})
		return false
	}

	nanoPart, tieredPart, _ := strings.Cut(strings.TrimSpace(string(raw)), "|")
	untilNano, errParse := strconv.ParseInt(strings.TrimSpace(nanoPart), 10, 64)
	if errParse != nil {
		return false
	}
	until := time.Unix(0, untilNano)
	if !now.Before(until) {
		return false
	}
	antigravityTieredFallbackCache.Store(key, antigravityTieredFallbackEntry{
		tieredModel:    strings.TrimSpace(tieredPart),
		expiresAt:      until,
		kvCheckedUntil: until,
	})
	return true
}

// antigravityRecordTieredFallback caches a temporary redirect from baseModel to
// tieredModel for (auth, baseModel) until now + ttl, in both memory and home KV.
func antigravityRecordTieredFallback(ctx context.Context, auth *cliproxyauth.Auth, baseModel, tieredModel string, ttl time.Duration, now time.Time) {
	trimmedTiered := strings.TrimSpace(tieredModel)
	if ttl <= 0 || trimmedTiered == "" {
		return
	}
	key := antigravityTieredFallbackKey(auth, baseModel)
	if key == "" {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	expiresAt := now.Add(ttl)
	antigravityTieredFallbackCache.Store(key, antigravityTieredFallbackEntry{
		tieredModel:    trimmedTiered,
		expiresAt:      expiresAt,
		kvCheckedUntil: expiresAt,
	})

	kvKey := antigravityTieredFallbackKVKey(auth, baseModel)
	client, homeMode, errClient := currentAntigravityKVClient()
	if !homeMode || errClient != nil || client == nil || kvKey == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload := []byte(fmt.Sprintf("%d|%s", expiresAt.UnixNano(), trimmedTiered))
	if _, errSet := client.KVSet(ctx, kvKey, payload, homekv.KVSetOptions{EX: ttl + 5*time.Second}); errSet != nil {
		log.Debugf("antigravity executor: tiered fallback kv write error: %v", errSet)
	}
}

// antigravityClearTieredFallback evicts any cached redirect for (auth, baseModel)
// from both memory and home KV when the tiered fallback itself returns 429.
func antigravityClearTieredFallback(ctx context.Context, auth *cliproxyauth.Auth, baseModel string) {
	if key := antigravityTieredFallbackKey(auth, baseModel); key != "" {
		antigravityTieredFallbackCache.Delete(key)
	}
	kvKey := antigravityTieredFallbackKVKey(auth, baseModel)
	client, homeMode, errClient := currentAntigravityKVClient()
	if !homeMode || errClient != nil || client == nil || kvKey == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, errDel := client.KVDel(ctx, kvKey); errDel != nil {
		log.Debugf("antigravity executor: tiered fallback kv delete error: %v", errDel)
	}
}

func resetAntigravityTieredFallbackCacheForTest() {
	antigravityTieredFallbackCache.Range(func(k, _ any) bool {
		antigravityTieredFallbackCache.Delete(k)
		return true
	})
}

func antigravityNormalizeModelVersionValue(modelVersion, requestedBaseModel string) (string, bool) {
	normMV := strings.ToLower(strings.TrimSpace(modelVersion))
	if normMV == "" {
		return "", false
	}
	normReq := strings.ToLower(strings.TrimSpace(requestedBaseModel))
	if normReq != "" && normReq == normMV {
		return "", false
	}
	if strings.Contains(normMV, "-tiered") && strings.Contains(normReq, "-tiered") {
		return "", false
	}
	if strings.Contains(normMV, "-trial") && strings.Contains(normReq, "-trial") {
		return "", false
	}
	mapped, ok := antigravityResponseModelAliases[normMV]
	return mapped, ok
}

// antigravityNormalizeResponseModelVersion rewrites tiered or trial upstream
// modelVersion values back to their canonical base model names so response
// mismatch checks and downstream translators observe consistent model IDs.
func antigravityNormalizeResponseModelVersion(payload []byte, requestedBaseModel, actualUpstreamModel string) []byte {
	if len(payload) == 0 {
		return payload
	}
	_ = actualUpstreamModel

	var doc *ojson.Doc
	for _, path := range []string{"response.modelVersion", "modelVersion"} {
		if res := ojson.GetBytesNoCopy(payload, path); res.Type == ojson.String {
			if mapped, ok := antigravityNormalizeModelVersionValue(res.String(), requestedBaseModel); ok {
				if doc == nil {
					doc = ojson.NewDoc(payload)
				}
				_ = doc.Set(path, mapped)
			}
		}
	}
	if doc != nil {
		return doc.Bytes()
	}
	return payload
}

// selectAntigravityUpstreamModel resolves the initial upstream model for an Antigravity
// request, factoring in account capability hints, the tiered fallback cache, and short cooldowns.
func (e *AntigravityExecutor) selectAntigravityUpstreamModel(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	baseModel string,
	headers http.Header,
) (upstreamModel, tieredModel string, tieredCooldownTTL time.Duration, hasTieredFallback bool, err error) {
	now := time.Now()
	tieredModel, tieredCooldownTTL, hasTieredFallback = antigravityResolveTieredFallback(baseModel, headers)
	if hasTieredFallback && (!antigravityAuthSupportsTieredModel(auth, baseModel, tieredModel, now) ||
		cliproxyauth.CheckAntigravityTargetModel(ctx, auth, tieredModel, now, antigravityShouldBypassShortCooldown(ctx, e.cfg)) != nil) {
		log.Debugf("antigravity executor: auth %s does not support or blocked tiered model %s, skipping fallback", antigravityAuthID(auth), tieredModel)
		hasTieredFallback = false
		tieredModel = ""
		tieredCooldownTTL = 0
	}
	upstreamModel = baseModel
	if hasTieredFallback && antigravityShouldUseTieredImmediately(ctx, auth, baseModel, now) {
		log.Debugf("antigravity executor: auth %s using cached tiered fallback %s -> %s", antigravityAuthID(auth), baseModel, tieredModel)
		upstreamModel = tieredModel
	}
	if antigravityCoolingDisabled(auth, e.cfg) {
		return upstreamModel, tieredModel, tieredCooldownTTL, hasTieredFallback, nil
	}
	if inCooldown, remaining, errCooldown := antigravityIsInShortCooldownRequired(ctx, auth, upstreamModel, now); errCooldown != nil {
		return "", "", 0, false, homeKVUnavailableStatusErr(errCooldown)
	} else if inCooldown && !antigravityShouldBypassShortCooldown(ctx, e.cfg) {
		if hasTieredFallback && upstreamModel == baseModel {
			if tieredInCooldown, _, errTieredCooldown := antigravityIsInShortCooldownRequired(ctx, auth, tieredModel, now); errTieredCooldown != nil {
				return "", "", 0, false, homeKVUnavailableStatusErr(errTieredCooldown)
			} else if !tieredInCooldown {
				log.Debugf("antigravity executor: auth %s base model %s in short cooldown (%s remaining), switching to tiered fallback %s", antigravityAuthID(auth), baseModel, remaining, tieredModel)
				return tieredModel, tieredModel, tieredCooldownTTL, hasTieredFallback, nil
			}
		}
		log.Debugf("antigravity executor: auth %s in short cooldown for model %s (%s remaining), returning 429 to switch auth", antigravityAuthID(auth), upstreamModel, remaining)
		d := remaining
		return "", "", 0, false, statusErr{code: http.StatusTooManyRequests, msg: fmt.Sprintf("auth in short cooldown, %s remaining", remaining), retryAfter: &d}
	}
	return upstreamModel, tieredModel, tieredCooldownTTL, hasTieredFallback, nil
}

// antigravityTieredAttempt tracks the tiered fallback of one upstream request:
// whether an immediate HTTP 429 on the base model may still switch to the tiered
// model, and whether the outcome must update the cached redirect.
type antigravityTieredAttempt struct {
	baseModel     string
	tieredModel   string
	configuredTTL time.Duration
	effectiveTTL  time.Duration
	// docSnapshot is the request document before the base-model build mutated it.
	docSnapshot []byte
	canSwitch   bool
	onTiered    bool
	switched    bool
	settled     bool
}

// newAntigravityTieredAttempt must run after every model-independent mutation of
// doc and immediately before the request is built for the selected model.
func newAntigravityTieredAttempt(prepared antigravityPreparedRequest, doc *ojson.Doc) *antigravityTieredAttempt {
	st := &antigravityTieredAttempt{
		baseModel:     prepared.tieredBaseModel,
		tieredModel:   prepared.tieredModel,
		configuredTTL: prepared.tieredCooldownTTL,
	}
	if !prepared.hasTieredFallback || st.tieredModel == "" || doc == nil {
		return st
	}
	switch prepared.model.ID {
	case st.baseModel:
		st.canSwitch = true
		st.docSnapshot = bytes.Clone(doc.Bytes())
	case st.tieredModel:
		st.onTiered = true
	}
	return st
}

// observeStatus persists the redirect once the tiered model answers 2xx after a
// switch, and evicts a cached redirect when the tiered model itself returns 429.
func (st *antigravityTieredAttempt) observeStatus(ctx context.Context, auth *cliproxyauth.Auth, statusCode int) {
	if st == nil || st.settled {
		return
	}
	switch {
	case st.switched && statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices:
		st.settled = true
		antigravityRecordTieredFallback(ctx, auth, st.baseModel, st.tieredModel, st.effectiveTTL, time.Now())
	case st.onTiered && statusCode == http.StatusTooManyRequests:
		st.settled = true
		antigravityClearTieredFallback(ctx, auth, st.baseModel)
	}
}

// shouldSwitchToTieredFallback reports whether a first-leg HTTP 429 on the base
// model should be retried on the tiered model within the same request. A 429 that
// a request-scoped stop rule or a terminal policy error owns is never replayed, and
// neither is a continuation: its token belongs to the model that issued it.
func (e *AntigravityExecutor) shouldSwitchToTieredFallback(ctx context.Context, auth *cliproxyauth.Auth, st *antigravityTieredAttempt, isContinuation bool, statusCode int, body []byte) bool {
	if st == nil || !st.canSwitch || st.switched || isContinuation || statusCode != http.StatusTooManyRequests {
		return false
	}
	if e.matchesRequestScopedStopRule(ctx, auth, statusCode, body) {
		return false
	}
	if _, credentialTerminal, requestTerminal := parseAntigravityPolicyErrorForStatus(statusCode, body); credentialTerminal || requestTerminal {
		return false
	}
	return true
}

// switchToTieredFallback rebuilds the request for the tiered model from the
// pre-build document. It returns the context carrying the tiered payload
// finalizer, the request-options context derived from it, the rebuilt request and
// the tiered model selection. The caller restarts its attempt loop with them.
func (e *AntigravityExecutor) switchToTieredFallback(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	prepared antigravityPreparedRequest,
	st *antigravityTieredAttempt,
	selection helps.AntigravityRequestModel,
	requestedModel, traceOp string,
	stream, captureUnfinalizedBase bool,
	baseURL string,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	reporter *helps.UsageReporter,
	body []byte,
	headers http.Header,
) (context.Context, context.Context, antigravityBuiltRequest, helps.AntigravityRequestModel, error) {
	st.effectiveTTL = antigravityEffectiveTieredFallbackTTL(st.configuredTTL, body, headers)
	log.Warnf("antigravity executor: auth %s %s model %s returned 429, falling back immediately to tiered model %s (ttl=%s)", antigravityAuthID(auth), traceOp, st.baseModel, st.tieredModel, st.effectiveTTL)
	if errTarget := cliproxyauth.CheckAntigravityTargetModel(ctx, auth, st.tieredModel, time.Now(), antigravityShouldBypassShortCooldown(ctx, e.cfg)); errTarget != nil {
		return ctx, nil, antigravityBuiltRequest{}, selection, cliproxyauth.RejectAntigravityTarget(errTarget)
	}
	finalize := helps.NewPayloadFinalizerWithSourceModels(e.cfg, e.Identifier(), st.tieredModel, "antigravity", "request", prepared.originalTranslated, req, opts, requestedModel, st.baseModel)
	ctx = helps.WithPayloadFinalizer(ctx, finalize)
	reqCtx := withAntigravityRequestOptions(ctx, opts, req)
	selection.AntigravityModelSelection = cliproxyauth.SelectAntigravityModel(ctx, auth, st.tieredModel, "", e.cfg)
	sessionID := helps.AntigravitySessionIDForAuth(antigravityAuthID(auth), opts.Metadata, req.Metadata)
	built, errBuild := e.buildRequestForModelDocRouted(reqCtx, auth, prepared.token, selection.AntigravityModelSelection, ojson.NewDoc(st.docSnapshot), stream, opts.Alt, baseURL, captureUnfinalizedBase, sessionID)
	if errBuild != nil {
		return ctx, reqCtx, built, selection, errBuild
	}
	st.switched = true
	cliproxyexecutor.SetUpstreamAttemptModel(ctx, st.tieredModel)
	reporter.SetAttemptModel(st.tieredModel)
	return ctx, reqCtx, built, selection, nil
}
