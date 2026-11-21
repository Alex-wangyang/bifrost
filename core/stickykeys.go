package bifrost

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

const stickyQuotaKeyPrefix = "sticky-quota:"

// stickyRetryObserver receives retry lifecycle events without retaining request
// bodies or otherwise changing the retry policy for ordinary requests.
type stickyRetryObserver interface {
	observeRetry(*schemas.BifrostError, bool)
	observeSuccess(string)
}

// stickyKeyPlan owns one request's fixed session binding and optional quota
// migration. The candidate pool is captured once so retries cannot broaden it.
type stickyKeyPlan struct {
	mu sync.Mutex

	ctx                 *schemas.BifrostContext
	store               schemas.KVStore
	cas                 schemas.ConditionalStringKVStore
	key                 string
	ttl                 time.Duration
	provider            schemas.ModelProvider
	model               string
	pool                []schemas.Key
	selector            schemas.KeySelector
	filter              schemas.KeyPoolFilter
	current             schemas.Key
	bound               schemas.Key
	casReady            bool
	rotate              bool
	persistAfterSuccess string
	// A rejected initial filter produces the same 503/no_eligible_keys from the
	// retry loop for unary and stream requests.
	selectionErr error
}

// buildStickyQuotaKey uses a separate namespace so quota migration cannot
// rewrite the native session-affinity binding used by other request paths.
func buildStickyQuotaKey(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string) string {
	return stickyQuotaKeyPrefix + SessionStateKey(ctx, SessionStateKindKey, string(provider), model)
}

func (bifrost *Bifrost) shouldBuildStickyQuotaPlan(ctx *schemas.BifrostContext, requestType schemas.RequestType, req *schemas.BifrostChatRequest) bool {
	if !bifrost.stickyQuotaFailover || !schemas.IsSessionAffinityActive(ctx) {
		return false
	}
	if requestType != schemas.ChatCompletionRequest && requestType != schemas.ChatCompletionStreamRequest {
		return false
	}
	return stickyChatPayloadEligible(req)
}

// stickyChatPayloadEligible is the replay-safety boundary: only request state
// represented entirely in the neutral typed Chat schema can cross credentials.
func stickyChatPayloadEligible(req *schemas.BifrostChatRequest) bool {
	if req == nil || req.Input == nil || req.RawRequestBody != nil {
		return false
	}
	if params := req.Params; params != nil {
		if params.Container != nil || len(params.ContextManagement) > 0 || len(params.MCPServers) > 0 || len(params.ExtraParams) > 0 {
			return false
		}
		if params.Store != nil && *params.Store {
			return false
		}
		if params.Audio != nil || stickyHasAudioModality(params.Modalities) {
			return false
		}
		if params.IncludeServerSideToolInvocations != nil && *params.IncludeServerSideToolInvocations {
			return false
		}
		if params.WebSearchOptions != nil {
			return false
		}
		for _, tool := range params.Tools {
			if tool.Type != schemas.ChatToolTypeFunction || tool.Function == nil || strings.TrimSpace(tool.Function.Name) == "" {
				return false
			}
			if tool.Annotations != nil || tool.MCP != nil || tool.DeferLoading != nil || len(tool.AllowedCallers) > 0 || len(tool.InputExamples) > 0 || tool.EagerInputStreaming != nil {
				return false
			}
		}
	}
	for _, message := range req.Input {
		if !stickyChatMessageEligible(message) {
			return false
		}
	}
	return true
}

func stickyHasAudioModality(modalities []string) bool {
	for _, modality := range modalities {
		if strings.EqualFold(strings.TrimSpace(modality), "audio") {
			return true
		}
	}
	return false
}

func stickyChatMessageEligible(message schemas.ChatMessage) bool {
	switch message.Role {
	case schemas.ChatMessageRoleAssistant, schemas.ChatMessageRoleDeveloper, schemas.ChatMessageRoleSystem, schemas.ChatMessageRoleTool, schemas.ChatMessageRoleUser:
	default:
		return false
	}
	if message.ChatToolMessage != nil && message.ChatAssistantMessage != nil {
		return false
	}
	if message.ChatToolMessage != nil && message.ChatToolMessage.IsError != nil {
		return false
	}
	if message.Content != nil && !stickyChatContentEligible(message.Content) {
		return false
	}
	if message.ChatAssistantMessage != nil && !stickyChatAssistantMessageEligible(message.ChatAssistantMessage) {
		return false
	}
	return message.Content != nil || message.ChatToolMessage != nil || message.ChatAssistantMessage != nil
}

func stickyChatContentEligible(content *schemas.ChatMessageContent) bool {
	if content == nil || (content.ContentStr != nil && content.ContentBlocks != nil) {
		return false
	}
	if content.ContentStr != nil {
		return true
	}
	if content.ContentBlocks == nil || len(content.ContentBlocks) == 0 {
		return false
	}
	for _, block := range content.ContentBlocks {
		if block.Citations != nil {
			return false
		}
		switch block.Type {
		case schemas.ChatContentBlockTypeText:
			if block.Text == nil || block.Refusal != nil || block.ImageURLStruct != nil || block.InputAudio != nil || block.File != nil {
				return false
			}
		case schemas.ChatContentBlockTypeImage:
			if block.ImageURLStruct == nil || block.Text != nil || block.Refusal != nil || block.InputAudio != nil || block.File != nil {
				return false
			}
			image := block.ImageURLStruct
			if image.FileID != nil || strings.TrimSpace(image.URL) == "" || !stickyIsInlineDataURL(image.URL) {
				return false
			}
		case schemas.ChatContentBlockTypeInputAudio:
			if block.InputAudio == nil || strings.TrimSpace(block.InputAudio.Data) == "" || block.Text != nil || block.Refusal != nil || block.ImageURLStruct != nil || block.File != nil {
				return false
			}
		case schemas.ChatContentBlockTypeFile:
			if block.File == nil || block.Text != nil || block.Refusal != nil || block.ImageURLStruct != nil || block.InputAudio != nil {
				return false
			}
			file := block.File
			if file.FileID != nil || file.FileURL != nil || file.FileData == nil || strings.TrimSpace(*file.FileData) == "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func stickyIsInlineDataURL(value string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "data:")
}

func stickyChatAssistantMessageEligible(message *schemas.ChatAssistantMessage) bool {
	if len(message.Context) > 0 || len(message.Images) > 0 {
		return false
	}
	if message.Audio != nil && strings.TrimSpace(message.Audio.ID) != "" {
		return false
	}
	if message.Refusal != nil || message.Reasoning != nil || len(message.ReasoningDetails) > 0 || len(message.Annotations) > 0 {
		return false
	}
	for _, call := range message.ToolCalls {
		if call.Type != nil && strings.TrimSpace(*call.Type) != "" && !strings.EqualFold(strings.TrimSpace(*call.Type), string(schemas.ChatToolTypeFunction)) {
			return false
		}
		if len(call.ExtraContent) > 0 {
			return false
		}
	}
	return true
}

type processLocalCASDiscriminator interface {
	SupportsProcessLocalCAS() bool
}

// buildStickyKeyPlan returns handled=false when this request or store cannot
// provide the feature's guarantees. The native selector then remains in charge.
func (bifrost *Bifrost) buildStickyKeyPlan(ctx *schemas.BifrostContext, requestType schemas.RequestType, providerKey schemas.ModelProvider, model string, baseProviderType schemas.ModelProvider) (*stickyKeyPlan, bool, error) {
	if !bifrost.stickyQuotaFailover || bifrost.kvStore == nil || ctx == nil || !schemas.IsSessionAffinityActive(ctx) {
		return nil, false, nil
	}
	if requestType != schemas.ChatCompletionRequest && requestType != schemas.ChatCompletionStreamRequest {
		return nil, false, nil
	}
	if _, ok := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); ok {
		return nil, false, nil
	}
	if skip, _ := ctx.Value(schemas.BifrostContextKeySkipKeySelection).(bool); skip && isKeySkippingAllowed(baseProviderType, requestType) {
		return nil, false, nil
	}
	if raw, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); raw {
		return nil, false, nil
	}
	if keyID, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); strings.TrimSpace(keyID) != "" {
		return nil, false, nil
	}
	if keyName, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyName).(string); strings.TrimSpace(keyName) != "" {
		return nil, false, nil
	}
	if fallbackIndex, _ := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); fallbackIndex != 0 {
		return nil, false, nil
	}

	cas, ok := bifrost.kvStore.(schemas.ConditionalStringKVStore)
	if !ok {
		return nil, false, nil
	}
	if discriminator, ok := cas.(processLocalCASDiscriminator); ok && !discriminator.SupportsProcessLocalCAS() {
		return nil, false, nil
	}

	keys, err := bifrost.account.GetKeysForProvider(ctx, providerKey)
	if err != nil {
		return nil, false, nil
	}
	pool := eligibleStickyKeys(bifrost, keys, model, baseProviderType, providerKey)
	if len(pool) < 2 {
		return nil, false, nil
	}
	if bifrost.keyPoolFilter != nil {
		filtered, filterErr := bifrost.keyPoolFilter(ctx, providerKey, model, append([]schemas.Key(nil), pool...))
		if filterErr != nil {
			bifrost.logger.Warn("key pool filter failed for provider %s, using unfiltered keys: %v", providerKey, filterErr)
		} else {
			canonical := make([]schemas.Key, 0, len(filtered))
			seen := make(map[string]bool, len(filtered))
			for _, key := range filtered {
				original, valid := stickyKeyByID(key.ID, pool)
				if !valid {
					return &stickyKeyPlan{selectionErr: fmt.Errorf("%w: provider %s", errAllKeysFiltered, providerKey)}, true, nil
				}
				if !seen[key.ID] {
					canonical = append(canonical, original)
					seen[key.ID] = true
				}
			}
			if len(canonical) == 0 {
				return &stickyKeyPlan{selectionErr: fmt.Errorf("%w: provider %s", errAllKeysFiltered, providerKey)}, true, nil
			}
			pool = canonical
		}
	}

	ttl, _ := ctx.Value(schemas.BifrostContextKeySessionTTL).(time.Duration)
	if ttl <= 0 {
		ttl = schemas.DefaultSessionStickyTTL
	}
	plan := &stickyKeyPlan{
		ctx: ctx, store: bifrost.kvStore, cas: cas,
		key: buildStickyQuotaKey(ctx, providerKey, model), ttl: ttl,
		provider: providerKey, model: model, pool: pool,
		selector: bifrost.keySelector, filter: bifrost.keyPoolFilter, casReady: true,
	}
	if err := plan.initialize(); err != nil {
		return nil, true, err
	}
	return plan, true, nil
}

func eligibleStickyKeys(bifrost *Bifrost, keys []schemas.Key, model string, baseProviderType, providerKey schemas.ModelProvider) []schemas.Key {
	pool := make([]schemas.Key, 0, len(keys))
	for _, key := range keys {
		if key.Enabled != nil && !*key.Enabled {
			continue
		}
		if err := validateKey(baseProviderType, &key); err != nil {
			bifrost.logger.Warn("error validating key %s (%s) for provider %s: %s, skipping key", key.Name, key.ID, providerKey, err.Error())
			continue
		}
		if (strings.TrimSpace(key.Value.GetValue()) == "" && !keyValueMayBeEmpty(baseProviderType, &key)) || !keySupportsModel(baseProviderType, &key, model) {
			continue
		}
		pool = append(pool, key)
	}
	return pool
}

func (p *stickyKeyPlan) initialize() error {
	if value, err := p.store.Get(p.key); err == nil {
		if bound, ok := stickyKeyByID(value, p.pool); ok {
			p.current, p.bound = bound, bound
			p.refreshExisting()
			return nil
		}
		p.current = p.pool[0]
		p.casReady = false
		return nil
	}

	nativeKey := strings.TrimPrefix(p.key, stickyQuotaKeyPrefix)
	if nativeValue, nativeErr := p.store.Get(nativeKey); nativeErr == nil {
		if bound, ok := stickyKeyByID(nativeValue, p.pool); ok {
			p.current, p.bound = bound, bound
		} else {
			p.current = p.pool[0]
			p.casReady = false
			return nil
		}
	} else {
		selected, selectErr := p.selector(p.ctx, p.pool, p.provider, p.model)
		if selectErr != nil {
			return selectErr
		}
		canonical, ok := stickyKeyByID(selected.ID, p.pool)
		if !ok {
			p.current = p.pool[0]
			p.casReady = false
			return nil
		}
		p.current, p.bound = canonical, canonical
	}

	wasSet, setErr := p.store.SetNXWithTTL(p.key, p.current.ID, p.ttl)
	if setErr != nil {
		p.casReady = false
		return nil
	}
	if wasSet {
		return nil
	}
	if winner, ok := stickyKeyByIDFromStore(p.store, p.key, p.pool); ok {
		p.current, p.bound = winner, winner
		return nil
	}
	p.casReady = false
	return nil
}

func (p *stickyKeyPlan) refreshExisting() {
	swapped, err := p.cas.CompareAndSwapStringWithTTL(p.key, p.current.ID, p.current.ID, p.ttl)
	if err != nil {
		p.casReady = false
		return
	}
	if swapped {
		return
	}
	if winner, ok := stickyKeyByIDFromStore(p.store, p.key, p.pool); ok {
		p.current, p.bound = winner, winner
		return
	}
	p.casReady = false
}

func stickyKeyByID(raw any, pool []schemas.Key) (schemas.Key, bool) {
	id := ""
	switch value := raw.(type) {
	case string:
		id = value
	case []byte:
		if err := sonic.Unmarshal(value, &id); err != nil {
			id = string(value)
		}
	}
	for _, key := range pool {
		if key.ID == id {
			return key, true
		}
	}
	return schemas.Key{}, false
}

func stickyKeyByIDFromStore(store schemas.KVStore, key string, pool []schemas.Key) (schemas.Key, bool) {
	raw, err := store.Get(key)
	if err != nil {
		return schemas.Key{}, false
	}
	return stickyKeyByID(raw, pool)
}

func (p *stickyKeyPlan) keyProvider() func(map[string]bool, map[string]bool) (schemas.Key, error) {
	return func(usedKeyIDs, deadKeyIDs map[string]bool) (schemas.Key, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.selectionErr != nil {
			return schemas.Key{}, p.selectionErr
		}
		currentDead := deadKeyIDs != nil && deadKeyIDs[p.current.ID]
		if p.rotate && !currentDead && !p.casReady {
			// Quota migration requires a live conditional binding. Keep the
			// current key when CAS is unavailable, but still allow native
			// permanent-key walking below.
			p.rotate = false
			return p.current, nil
		}
		if !p.rotate && !currentDead {
			return p.current, nil
		}
		quotaMigration := p.rotate && !currentDead && p.casReady
		p.rotate = false

		alternatives := make([]schemas.Key, 0, len(p.pool)-1)
		for _, key := range p.pool {
			if key.ID == p.current.ID || (deadKeyIDs != nil && deadKeyIDs[key.ID]) || (usedKeyIDs != nil && usedKeyIDs[key.ID]) {
				continue
			}
			alternatives = append(alternatives, key)
		}
		if len(alternatives) == 0 {
			if currentDead {
				return schemas.Key{}, errAllKeysDead
			}
			return p.current, nil
		}
		if p.filter != nil {
			filtered, err := p.filter(p.ctx, p.provider, p.model, append([]schemas.Key(nil), alternatives...))
			if err != nil {
				if currentDead {
					return schemas.Key{}, fmt.Errorf("%w: provider %s", errAllKeysFiltered, p.provider)
				}
				return p.current, nil
			}
			canonical, err := canonicalStickyFilterResult(filtered, alternatives)
			if err != nil || len(canonical) == 0 {
				if currentDead {
					return schemas.Key{}, fmt.Errorf("%w: provider %s", errAllKeysFiltered, p.provider)
				}
				return p.current, nil
			}
			alternatives = canonical
		}

		next, err := p.selector(p.ctx, alternatives, p.provider, p.model)
		if err != nil {
			if currentDead {
				return schemas.Key{}, errAllKeysDead
			}
			return p.current, nil
		}
		canonicalNext, valid := stickyKeyByID(next.ID, alternatives)
		if !valid {
			if currentDead {
				return schemas.Key{}, errAllKeysDead
			}
			return p.current, nil
		}
		if p.ctx.Err() != nil {
			return canonicalNext, nil
		}

		if !quotaMigration {
			// Keep native permanent-key walking intact. Its winner is committed to
			// the dedicated namespace only after that retry succeeds.
			p.current = canonicalNext
			p.persistAfterSuccess = canonicalNext.ID
			return canonicalNext, nil
		}

		won, err := p.cas.CompareAndSwapStringWithTTL(p.key, p.bound.ID, canonicalNext.ID, p.ttl)
		if err != nil {
			if currentDead {
				return schemas.Key{}, errAllKeysDead
			}
			return p.current, nil
		}
		if won {
			p.bound = canonicalNext
			p.current = canonicalNext
			return canonicalNext, nil
		}
		// A concurrent request may have persisted a key that this request's
		// filter rejected or that its retry lifecycle already marked dead/used.
		// Only accept a winner from the alternatives still eligible here.
		if winner, ok := stickyKeyByIDFromStore(p.store, p.key, alternatives); ok {
			p.bound, p.current = winner, winner
			return winner, nil
		}
		if currentDead {
			return schemas.Key{}, errAllKeysDead
		}
		return p.current, nil
	}
}

func canonicalStickyFilterResult(filtered, candidates []schemas.Key) ([]schemas.Key, error) {
	canonical := make([]schemas.Key, 0, len(filtered))
	seen := make(map[string]bool, len(filtered))
	for _, key := range filtered {
		original, ok := stickyKeyByID(key.ID, candidates)
		if !ok {
			return nil, fmt.Errorf("filter returned an ineligible key")
		}
		if !seen[key.ID] {
			canonical = append(canonical, original)
			seen[key.ID] = true
		}
	}
	return canonical, nil
}

func (p *stickyKeyPlan) observeRetry(err *schemas.BifrostError, eligible bool) {
	p.mu.Lock()
	p.rotate = eligible && isStickyQuotaRetry(err)
	p.mu.Unlock()
}

func (p *stickyKeyPlan) observeSuccess(keyID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.persistAfterSuccess == "" || p.persistAfterSuccess != keyID || !p.casReady {
		return
	}
	persist := p.persistAfterSuccess
	p.persistAfterSuccess = ""
	if p.ctx.Err() != nil {
		return
	}
	won, err := p.cas.CompareAndSwapStringWithTTL(p.key, p.bound.ID, persist, p.ttl)
	if err != nil {
		return
	}
	if won {
		p.bound = p.current
	}
}

// isStickyQuotaRetry excludes permanent credential failures, transport/server
// failures, and incidental quota text attached to those failures.
func isStickyQuotaRetry(err *schemas.BifrostError) bool {
	if err == nil || err.IsBifrostError {
		return false
	}
	if err.Error != nil {
		if err.Error.Message == schemas.ErrProviderDoRequest || err.Error.Message == schemas.ErrProviderNetworkError {
			return false
		}
		for _, classification := range []*string{err.Error.Type, err.Error.Code} {
			if classification == nil {
				continue
			}
			value := strings.TrimSpace(*classification)
			if strings.EqualFold(value, schemas.ErrProviderDoRequest) || strings.EqualFold(value, schemas.ErrProviderNetworkError) {
				return false
			}
			switch strings.ToLower(value) {
			case "authentication_error", "invalid_api_key", "unauthorized", "forbidden", "permission_error", "permission_denied", "insufficient_permissions", "access_denied", "billing_error", "billing_not_active", "network_error", "connection_error", "timeout_error":
				return false
			}
		}
	}
	if err.StatusCode != nil {
		switch *err.StatusCode {
		case 401, 402, 403:
			return false
		case 429:
			return true
		}
		if *err.StatusCode >= 500 && *err.StatusCode <= 599 {
			return false
		}
	}
	if err.Error == nil {
		return false
	}
	return IsRateLimitErrorMessage(err.Error.Message) ||
		(err.Error.Type != nil && IsRateLimitErrorMessage(*err.Error.Type)) ||
		(err.Error.Code != nil && IsRateLimitErrorMessage(*err.Error.Code))
}

var _ stickyRetryObserver = (*stickyKeyPlan)(nil)
