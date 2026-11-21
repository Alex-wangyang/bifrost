package bifrost

import (
	"maps"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// prepareStatelessReasoningReplay is an operator opt-in at the provider egress
// boundary, after alias resolution. Eligible attempts get a private request so
// retries, different keys and fallbacks re-evaluate their own configuration
// against the original reasoning IDs.
func prepareStatelessReasoningReplay(ctx *schemas.BifrostContext, config *schemas.ProviderConfig, request *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
	if request == nil {
		return nil
	}
	// Only a request carrying our private marker needs a copy when replay is not
	// eligible. Ordinary disabled and ineligible attempts preserve the existing
	// copy-on-write contract and return the caller's request unchanged.
	clearMarker := func() *schemas.BifrostResponsesRequest {
		if !request.PreserveStatelessReasoning {
			return request
		}
		return privateResponsesReplayAttemptCopy(request, false)
	}
	if config == nil {
		return clearMarker()
	}
	var configuredModels []string
	if request.Provider == schemas.OpencodeGo {
		if config.CustomProviderConfig != nil {
			return clearMarker()
		}
		if config.OpenAIConfig != nil {
			configuredModels = config.OpenAIConfig.OmitReplayReasoningIDsForModels
		}
	} else {
		if config.CustomProviderConfig == nil || IsStandardProvider(request.Provider) {
			return clearMarker()
		}
		c := config.CustomProviderConfig
		if c.BaseProviderType != schemas.OpenAI || c.CustomProviderKey == "" || c.CustomProviderKey != string(request.Provider) {
			return clearMarker()
		}
		configuredModels = c.OmitReplayReasoningIDsForModels
	}
	if len(configuredModels) == 0 {
		return clearMarker()
	}

	enabled := false
	for _, model := range configuredModels {
		if model != "" && !strings.ContainsAny(model, "*?") && model == request.Model {
			enabled = true
			break
		}
	}
	if !enabled {
		return clearMarker()
	}
	if ctx != nil {
		if raw, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); raw {
			return clearMarker()
		}
		if large, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool); large {
			return clearMarker()
		}
	}
	p := request.Params
	if p == nil || p.Store == nil || *p.Store || p.PreviousResponseID != nil || p.Conversation != nil ||
		(p.Background != nil && *p.Background) || len(p.ExtraParams) != 0 {
		return clearMarker()
	}
	hasReasoning := false
	for _, item := range request.Input {
		if item.Type == nil {
			if item.ResponsesReasoning != nil || item.Role == nil || item.Content == nil {
				return clearMarker()
			}
			continue
		}
		switch *item.Type {
		case schemas.ResponsesMessageTypeReasoning:
			if item.ResponsesReasoning == nil || item.Content != nil || item.EncryptedContent == nil || strings.TrimSpace(*item.EncryptedContent) == "" {
				return clearMarker()
			}
			hasReasoning = true
		case schemas.ResponsesMessageTypeMessage, schemas.ResponsesMessageTypeFunctionCall, schemas.ResponsesMessageTypeFunctionCallOutput:
			if item.ResponsesReasoning != nil {
				return clearMarker()
			}
		default:
			// Includes item_reference, compaction and server-side tool state.
			return clearMarker()
		}
	}
	if !hasReasoning {
		return clearMarker()
	}

	// Only the explicitly eligible attempt pays for private request, Params,
	// ExtraParams and Input copies. This keeps retry/fallback policy isolated.
	copyRequest := privateResponsesReplayAttemptCopy(request, true)
	copyRequest.Input = append([]schemas.ResponsesMessage(nil), request.Input...)
	// A local custom-provider name need not have a catalog record. The explicit
	// compatibility rule, not guessed model-name detection, requires retention
	// of both ciphertext and summary in this one private egress copy.
	for i := range copyRequest.Input {
		if copyRequest.Input[i].Type != nil && *copyRequest.Input[i].Type == schemas.ResponsesMessageTypeReasoning {
			copyRequest.Input[i].ID = nil
		}
	}
	if ctx != nil {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, "Applied configured stateless reasoning ID compatibility for this provider attempt")
	}
	return copyRequest
}

func privateResponsesReplayAttemptCopy(request *schemas.BifrostResponsesRequest, preserveStatelessReasoning bool) *schemas.BifrostResponsesRequest {
	copyRequest := *request
	if request.Params != nil {
		copyParams := *request.Params
		copyParams.ExtraParams = maps.Clone(request.Params.ExtraParams)
		copyRequest.Params = &copyParams
	}
	copyRequest.PreserveStatelessReasoning = preserveStatelessReasoning
	return &copyRequest
}
