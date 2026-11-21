package bifrost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

const replayFixtureProvider schemas.ModelProvider = "replay-fixture"
const replayFixtureModel = "muse-spark-1.3-contributor"

func replayFixtureRequest() *schemas.BifrostResponsesRequest {
	r := newEncryptedReasoningRequest("opaque-stateless-reasoning").ResponsesRequest
	r.Provider, r.Model = replayFixtureProvider, replayFixtureModel
	r.Params = &schemas.ResponsesParameters{Store: schemas.Ptr(false)}
	r.Input[0].ID = schemas.Ptr("msg_preserved")
	return r
}

// Decode the config wire shape rather than referring to the new field: this test
// compiles against the base revision, where the unknown option is ignored.
func replayFixtureConfig(t *testing.T, enabled bool) *schemas.CustomProviderConfig {
	t.Helper()
	var c schemas.CustomProviderConfig
	body := `{"base_provider_type":"openai"}`
	if enabled {
		body = `{"base_provider_type":"openai","omit_replay_reasoning_ids_for_models":["muse-spark-1.3-contributor"]}`
	}
	if err := json.Unmarshal([]byte(body), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

func installReplayFixtureCapabilities(t *testing.T) {
	t.Helper()
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == replayFixtureProvider && model == replayFixtureModel {
			return &schemas.ModelCapabilities{SupportsReasoning: schemas.Ptr(true), SupportsReasoningContentBlocks: schemas.Ptr(false)}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
}

func TestReplayCompatFirstAttempt(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%v/enabled=%v", stream, enabled), func(t *testing.T) {
				var mu sync.Mutex
				var bodies []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					mu.Lock()
					bodies = append(bodies, string(body))
					mu.Unlock()
					if gjson.GetBytes(body, "input.1.id").Exists() {
						writeJSON(w, 400, `{"error":{"type":"invalid_request_error","message":"Referenced reasoning item was not found or has expired."}}`)
						return
					}
					if !stream {
						writeJSON(w, 200, successBody)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":%s}\n\n", successBody)
					w.(http.Flusher).Flush()
				}))
				defer server.Close()
				account := NewMockAccount()
				configureUpstream(account, replayFixtureProvider, "fixture-key", server.URL, 0)
				account.configs[replayFixtureProvider].CustomProviderConfig = replayFixtureConfig(t, enabled)
				client := newStreamTestClient(t, account)
				req := replayFixtureRequest()
				before, _ := json.Marshal(req.Input)
				ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
				if stream {
					ch, err := client.ResponsesStreamRequest(ctx, req)
					if err != nil {
						t.Fatalf("stream failed: %v", err)
					}
					completed := false
					for c := range ch {
						if c.BifrostError != nil {
							t.Fatalf("SSE error: %v", c.BifrostError)
						}
						if c.BifrostResponsesStreamResponse != nil && c.BifrostResponsesStreamResponse.Type == schemas.ResponsesStreamResponseTypeCompleted {
							completed = true
						}
					}
					if !completed {
						t.Fatal("missing completed SSE event")
					}
				} else {
					resp, err := client.ResponsesRequest(ctx, req)
					if err != nil || resp == nil {
						t.Fatalf("response failed: %v", err)
					}
				}
				mu.Lock()
				got := append([]string(nil), bodies...)
				mu.Unlock()
				want := 2
				if enabled {
					want = 1
				}
				if len(got) != want {
					t.Fatalf("upstream requests=%d, want %d", len(got), want)
				}
				last := got[len(got)-1]
				for _, path := range []string{"input.1.summary.0.text", "input.0.id"} {
					if !gjson.Get(last, path).Exists() {
						t.Errorf("lost %s", path)
					}
				}
				if enabled {
					if gjson.Get(last, "input.1.encrypted_content").String() != "opaque-stateless-reasoning" {
						t.Fatal("ciphertext lost without a custom-provider catalog record")
					}
					after, _ := json.Marshal(req.Input)
					if string(before) != string(after) {
						t.Fatal("modified caller input")
					}
				}
			})
		}
	}
}

func TestNativeOpencodeReplayCompatibility(t *testing.T) {
	var config schemas.ProviderConfig
	if err := json.Unmarshal([]byte(`{"openai_config":{"disable_store":true,"omit_replay_reasoning_ids_for_models":["muse-spark-1.3-contributor"]}}`), &config); err != nil {
		t.Fatal(err)
	}

	original := replayFixtureRequest()
	original.Provider = schemas.OpencodeGo
	original.Input = append(original.Input,
		schemas.ResponsesMessage{
			ID:   schemas.Ptr("fc_item_preserved"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("call_preserved"),
				Name:   schemas.Ptr("lookup"),
			},
		},
		schemas.ResponsesMessage{
			ID:   schemas.Ptr("fco_item_preserved"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("call_preserved"),
			},
		},
	)
	before, _ := json.Marshal(original)
	prepared := prepareStatelessReasoningReplay(nil, &config, original)
	if prepared == original {
		t.Fatal("configured native opencode-go attempt was not copied")
	}
	if prepared.Input[1].ID != nil {
		t.Fatal("reasoning item ID was not removed")
	}
	if prepared.Input[1].EncryptedContent == nil || *prepared.Input[1].EncryptedContent != "opaque-stateless-reasoning" ||
		prepared.Input[1].ResponsesReasoning == nil || len(prepared.Input[1].Summary) != 1 ||
		prepared.Input[1].Summary[0].Text != "planning the run" {
		t.Fatal("reasoning ciphertext or summary was not preserved")
	}
	if prepared.Input[0].ID == nil || *prepared.Input[0].ID != "msg_preserved" ||
		prepared.Input[2].ID == nil || *prepared.Input[2].ID != "fc_item_preserved" ||
		prepared.Input[2].CallID == nil || *prepared.Input[2].CallID != "call_preserved" ||
		prepared.Input[3].ID == nil || *prepared.Input[3].ID != "fco_item_preserved" ||
		prepared.Input[3].CallID == nil || *prepared.Input[3].CallID != "call_preserved" {
		t.Fatal("message or tool item identifiers were changed")
	}
	after, _ := json.Marshal(original)
	if string(before) != string(after) || original.Input[1].ID == nil || original.PreserveStatelessReasoning {
		t.Fatal("native attempt mutated the caller request or carried replay state into a retry/fallback")
	}
	fallback := prepareStatelessReasoningReplay(nil, &schemas.ProviderConfig{}, original)
	if fallback != original || fallback.Input[1].ID == nil || fallback.PreserveStatelessReasoning {
		t.Fatal("fallback did not receive the original reasoning IDs")
	}
}

func TestNativeOpencodeReplayCompatibilityDefaultOff(t *testing.T) {
	var configured schemas.ProviderConfig
	if err := json.Unmarshal([]byte(`{"openai_config":{"omit_replay_reasoning_ids_for_models":["muse-spark-1.3-contributor"]}}`), &configured); err != nil {
		t.Fatal(err)
	}
	var disabled schemas.ProviderConfig
	if err := json.Unmarshal([]byte(`{"openai_config":{}}`), &disabled); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		config   *schemas.ProviderConfig
		provider schemas.ModelProvider
		model    string
	}{
		"missing config":     {nil, schemas.OpencodeGo, replayFixtureModel},
		"empty allowlist":    {&disabled, schemas.OpencodeGo, replayFixtureModel},
		"different model":    {&configured, schemas.OpencodeGo, replayFixtureModel + "-other"},
		"zen":                {&configured, schemas.OpencodeZen, replayFixtureModel},
		"standard openai":    {&configured, schemas.OpenAI, replayFixtureModel},
		"standard fireworks": {&configured, schemas.Fireworks, replayFixtureModel},
		"standard anthropic": {&configured, schemas.Anthropic, replayFixtureModel},
		"other provider":     {&configured, replayFixtureProvider, replayFixtureModel},
	} {
		t.Run(name, func(t *testing.T) {
			r := replayFixtureRequest()
			r.Provider, r.Model = tc.provider, tc.model
			if got := prepareStatelessReasoningReplay(nil, tc.config, r); got != r || got.Input[1].ID == nil {
				t.Fatal("default-off or non-native provider attempt changed")
			}
		})
	}

	for name, mutate := range map[string]func(*schemas.BifrostResponsesRequest, *schemas.BifrostContext){
		"stored response": func(r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Params.Store = schemas.Ptr(true)
		},
		"raw passthrough": func(r *schemas.BifrostResponsesRequest, ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			r.RawRequestBody = []byte(`{"opaque":true}`)
		},
		"large payload": func(_ *schemas.BifrostResponsesRequest, ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := replayFixtureRequest()
			r.Provider = schemas.OpencodeGo
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			mutate(r, ctx)
			if got := prepareStatelessReasoningReplay(ctx, &configured, r); got != r || got.Input[1].ID == nil {
				t.Fatal("native compatibility bypassed a stateless replay safety gate")
			}
		})
	}
}

func TestNativeOpencodeReplayCompatibilityRejectsCustomProviderAlias(t *testing.T) {
	var config schemas.ProviderConfig
	if err := json.Unmarshal([]byte(`{"openai_config":{"omit_replay_reasoning_ids_for_models":["muse-spark-1.3-contributor"]}}`), &config); err != nil {
		t.Fatal(err)
	}
	config.CustomProviderConfig = &schemas.CustomProviderConfig{
		BaseProviderType:  schemas.OpenAI,
		CustomProviderKey: string(schemas.OpencodeGo),
	}
	r := replayFixtureRequest()
	r.Provider = schemas.OpencodeGo
	if got := prepareStatelessReasoningReplay(nil, &config, r); got != r || got.Input[1].ID == nil {
		t.Fatal("native OpenCode replay option enabled through a custom-provider alias")
	}
}

func TestNativeOpencodeReplayRejectsCustomProviderAtSDKConfigSeam(t *testing.T) {
	config := &schemas.ProviderConfig{
		OpenAIConfig: &schemas.OpenAIConfig{
			OmitReplayReasoningIDsForModels: []string{replayFixtureModel},
		},
		CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI},
	}
	if _, err := (&Bifrost{}).createBaseProvider(schemas.OpencodeGo, config); err == nil {
		t.Fatal("native OpenCode replay allowlist must not select the custom-provider SDK path")
	}
}

// Characterize the incident separately from the compatibility improvement:
// 400 repair + 500 still respects the existing budget and same-key semantics.
func TestReplayCompatServerFailureBudget(t *testing.T) {
	installReplayFixtureCapabilities(t)
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			server := newRecordingServer(func(attempt int, w http.ResponseWriter) {
				if !enabled && attempt == 1 {
					writeJSON(w, 400, `{"error":{"type":"invalid_request_error","message":"Referenced reasoning item was not found or has expired."}}`)
					return
				}
				writeJSON(w, 500, `{"error":{"type":"server_error","message":"synthetic upstream internal server error"}}`)
			})
			defer server.Close()
			account := NewMockAccount()
			configureUpstream(account, replayFixtureProvider, "fixture-key", server.URL, 2)
			account.configs[replayFixtureProvider].CustomProviderConfig = replayFixtureConfig(t, enabled)
			client := newStreamTestClient(t, account)
			ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
			_, err := client.ResponsesRequest(ctx, replayFixtureRequest())
			if err == nil || err.StatusCode == nil || *err.StatusCode != 500 {
				t.Fatalf("want upstream 500, got %v", err)
			}
			want := 4
			if enabled {
				want = 3
			}
			if got := len(server.snapshot()); got != want {
				t.Fatalf("requests=%d, want %d", got, want)
			}
			trail, _ := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
			for _, a := range trail {
				if a.KeyID != "fixture-key" || a.TriggeredRotation {
					t.Fatal("unexpected key rotation")
				}
			}
			if enabled && strings.Contains(server.snapshot()[0], "rs_067d4968") {
				t.Fatal("first attempt still contains rejected ID")
			}
		})
	}
}

func TestReplayCompatBoundaries(t *testing.T) {
	installReplayFixtureCapabilities(t)
	cases := []struct {
		name   string
		change func(*schemas.ProviderConfig, *schemas.BifrostResponsesRequest, *schemas.BifrostContext)
	}{
		{"disabled", func(c *schemas.ProviderConfig, _ *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			c.CustomProviderConfig.OmitReplayReasoningIDsForModels = nil
		}},
		{"other model", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Model += "-other"
		}},
		{"wildcard", func(c *schemas.ProviderConfig, _ *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			c.CustomProviderConfig.OmitReplayReasoningIDsForModels = []string{"*"}
		}},
		{"other provider", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Provider = "other"
		}},
		{"built in provider", func(c *schemas.ProviderConfig, _ *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			c.CustomProviderConfig = nil
		}},
		{"standard provider with custom config", func(c *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Provider = schemas.OpenAI
			c.CustomProviderConfig.CustomProviderKey = string(schemas.OpenAI)
		}},
		{"other base", func(c *schemas.ProviderConfig, _ *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			c.CustomProviderConfig.BaseProviderType = schemas.Anthropic
		}},
		{"store omitted", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Params.Store = nil
		}},
		{"store true", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Params.Store = schemas.Ptr(true)
		}},
		{"params absent", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Params = nil
		}},
		{"previous response", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Params.PreviousResponseID = schemas.Ptr("resp_server")
		}},
		{"conversation", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Params.Conversation = &schemas.ResponsesResponseConversation{
				ResponsesResponseConversationStr: schemas.Ptr("conv_server"),
			}
		}},
		{"background", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Params.Background = schemas.Ptr(true)
		}},
		{"extra params", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Params.ExtraParams = map[string]interface{}{"store": true}
		}},
		{"raw passthrough", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			r.RawRequestBody = []byte(`{"opaque":true}`)
		}},
		{"large payload", func(_ *schemas.ProviderConfig, _ *schemas.BifrostResponsesRequest, ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
		}},
		{"missing ciphertext", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Input[1].EncryptedContent = nil
		}},
		{"empty ciphertext", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Input[1].EncryptedContent = schemas.Ptr("  ")
		}},
		{"mixed reasoning", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Input[1].Content = &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("signature")}
		}},
		{"missing type", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Input[1].Type = nil
		}},
		{"wrong type", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Input[1].Type = schemas.Ptr(schemas.ResponsesMessageTypeMessage)
		}},
		{"item reference", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Input = append(r.Input, schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeItemReference), ID: schemas.Ptr("rs_ref")})
		}},
		{"bare reference", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Input = append(r.Input, schemas.ResponsesMessage{ID: schemas.Ptr("rs_ref")})
		}},
		{"server tool", func(_ *schemas.ProviderConfig, r *schemas.BifrostResponsesRequest, _ *schemas.BifrostContext) {
			r.Input = append(r.Input, schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeMCPCall)})
		}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			config := &schemas.ProviderConfig{CustomProviderConfig: replayFixtureConfig(t, true)}
			config.CustomProviderConfig.CustomProviderKey = string(replayFixtureProvider)
			r := replayFixtureRequest()
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			tt.change(config, r, ctx)
			before, _ := json.Marshal(r)
			got := prepareStatelessReasoningReplay(ctx, config, r)
			after, _ := json.Marshal(got)
			if string(before) != string(after) {
				t.Fatalf("ineligible request changed: %s", after)
			}
		})
	}
	for _, caps := range []*schemas.ModelCapabilities{nil, {SupportsReasoning: schemas.Ptr(false)}, {SupportsReasoning: schemas.Ptr(true), SupportsReasoningContentBlocks: schemas.Ptr(true)}} {
		schemas.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities { return caps })
		config := &schemas.ProviderConfig{CustomProviderConfig: replayFixtureConfig(t, true)}
		config.CustomProviderConfig.CustomProviderKey = string(replayFixtureProvider)
		got := prepareStatelessReasoningReplay(nil, config, replayFixtureRequest())
		if got.Input[1].ID != nil || !got.PreserveStatelessReasoning {
			t.Fatal("explicit stateless compatibility incorrectly depends on catalog availability")
		}
	}
}

func TestReplayCompatDoesNotLearnStoreFromProvider(t *testing.T) {
	installReplayFixtureCapabilities(t)
	config := &schemas.ProviderConfig{CustomProviderConfig: replayFixtureConfig(t, true)}
	config.CustomProviderConfig.CustomProviderKey = string(replayFixtureProvider)
	for _, initialStore := range []*bool{nil, schemas.Ptr(true)} {
		r := replayFixtureRequest()
		r.Params.Store = initialStore
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyDisableStore, true)
		outgoing := openai.ToOpenAIResponsesRequest(ctx, r)
		if outgoing.Store == nil || *outgoing.Store {
			t.Fatal("DisableStore was not applied to the provider wire copy")
		}
		if (initialStore == nil && r.Params.Store != nil) ||
			(initialStore != nil && (r.Params.Store == nil || *r.Params.Store != *initialStore)) {
			t.Fatal("DisableStore mutated the caller's Store value")
		}
		fallback := prepareStatelessReasoningReplay(nil, config, r)
		if fallback != r || fallback.Input[1].ID == nil {
			t.Fatal("provider-forced Store=false changed fallback replay eligibility")
		}
	}
}

func TestReplayCompatDisabledAttemptPreservesRequestIdentity(t *testing.T) {
	original := replayFixtureRequest()
	enabled := &schemas.ProviderConfig{CustomProviderConfig: replayFixtureConfig(t, true)}
	enabled.CustomProviderConfig.CustomProviderKey = string(replayFixtureProvider)
	wrongModel := replayFixtureRequest()
	wrongModel.Model = "different-resolved-model"
	ineligible := replayFixtureRequest()
	ineligible.Params.Store = schemas.Ptr(true)

	for name, tc := range map[string]struct {
		config  *schemas.ProviderConfig
		request *schemas.BifrostResponsesRequest
	}{
		"no provider config":       {request: original},
		"disabled opt-in":          {config: &schemas.ProviderConfig{CustomProviderConfig: replayFixtureConfig(t, false)}, request: original},
		"different resolved model": {config: enabled, request: wrongModel},
		"stateful store":           {config: enabled, request: ineligible},
	} {
		t.Run(name, func(t *testing.T) {
			if got := prepareStatelessReasoningReplay(nil, tc.config, tc.request); got != tc.request {
				t.Fatal("disabled or ineligible unmarked request lost identity")
			}
		})
	}
}

func TestReplayCompatMidstreamIdleIsNotReplayed(t *testing.T) {
	installReplayFixtureCapabilities(t)
	var mu sync.Mutex
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		mu.Lock()
		hits++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"sequence_number\":1,\"item_id\":\"rs_partial\",\"output_index\":0,\"summary_index\":0,\"delta\":\"partial thinking\"}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer server.Close()
	account := NewMockAccount()
	configureUpstream(account, replayFixtureProvider, "fixture-key", server.URL, 2)
	account.configs[replayFixtureProvider].CustomProviderConfig = replayFixtureConfig(t, true)
	account.configs[replayFixtureProvider].NetworkConfig.StreamIdleTimeoutInSeconds = 1
	client := newStreamTestClient(t, account)
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	ch, err := client.ResponsesStreamRequest(ctx, replayFixtureRequest())
	if err != nil {
		t.Fatal(err)
	}
	partial, timedOut := false, false
	for c := range ch {
		if c.BifrostResponsesStreamResponse != nil && c.BifrostResponsesStreamResponse.Type == schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta {
			partial = true
		}
		if c.BifrostError != nil {
			timedOut = strings.Contains(c.BifrostError.GetErrorString(), "stream idle timeout")
		}
	}
	mu.Lock()
	gotHits := hits
	mu.Unlock()
	if !partial || !timedOut || gotHits != 1 {
		t.Fatalf("partial=%v timeout=%v upstream_requests=%d; want true,true,1", partial, timedOut, gotHits)
	}
}

func TestReplayCompatParsedWireAndAttemptIsolation(t *testing.T) {
	var wire openai.OpenAIResponsesRequest
	body := `{"model":"replay-fixture/muse-spark-1.3-contributor","store":false,"input":[{"type":"message","role":"user","content":"continue"},{"type":"reasoning","id":"rs_old","summary":[{"type":"summary_text","text":"prior"}],"encrypted_content":"cipher"}]}`
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		t.Fatal(err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := wire.ToBifrostResponsesRequest(ctx)
	config := &schemas.ProviderConfig{CustomProviderConfig: replayFixtureConfig(t, true)}
	config.CustomProviderConfig.CustomProviderKey = string(replayFixtureProvider)
	original, _ := json.Marshal(req)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			copyReq := prepareStatelessReasoningReplay(nil, config, req)
			outgoing := openai.ToOpenAIResponsesRequest(ctx, copyReq)
			encoded, _ := json.Marshal(outgoing)
			if gjson.GetBytes(encoded, "input.1.id").Exists() || gjson.GetBytes(encoded, "input.1.encrypted_content").String() != "cipher" {
				t.Error("parsed wire did not retain encrypted stateless replay")
			}
			copyReq.Input[1].ID = schemas.Ptr("private")
			copyReq.Params.Store = schemas.Ptr(true)
		}()
	}
	wg.Wait()
	after, _ := json.Marshal(req)
	if string(original) != string(after) || req.PreserveStatelessReasoning {
		t.Fatal("attempt changed original")
	}
	disabled := &schemas.ProviderConfig{CustomProviderConfig: replayFixtureConfig(t, false)}
	disabled.CustomProviderConfig.CustomProviderKey = string(replayFixtureProvider)
	fallback := prepareStatelessReasoningReplay(nil, disabled, req)
	if fallback.Input[1].ID == nil || fallback.PreserveStatelessReasoning {
		t.Fatal("opt-in leaked to unconfigured attempt")
	}
	req.Model = "different-resolved-model"
	if prepareStatelessReasoningReplay(nil, config, req).Input[1].ID == nil {
		t.Fatal("resolved model mismatch ignored")
	}
	req.Model = replayFixtureModel
	req.Input[1].ID = nil
	copyReq := prepareStatelessReasoningReplay(nil, config, req)
	encoded, _ := json.Marshal(openai.ToOpenAIResponsesRequest(ctx, copyReq))
	if gjson.GetBytes(encoded, "input.1.encrypted_content").String() != "cipher" {
		t.Fatal("already ID-free encrypted reasoning lost")
	}
}

func TestReplayCompatMarkerNotOnWire(t *testing.T) {
	req := replayFixtureRequest()
	req.PreserveStatelessReasoning = true
	body, _ := json.Marshal(req)
	if strings.Contains(string(body), "PreserveStateless") || strings.Contains(string(body), "preserve_stateless") {
		t.Fatal("internal marker serialized")
	}
	var forged schemas.BifrostResponsesRequest
	if err := json.Unmarshal([]byte(`{"PreserveStatelessReasoning":true,"preserve_stateless_reasoning":true}`), &forged); err != nil {
		t.Fatal(err)
	}
	if forged.PreserveStatelessReasoning {
		t.Fatal("client can set internal marker")
	}
}

func TestReplayCompatUnconfiguredAttemptDoesNotGrantFallbackConsent(t *testing.T) {
	configured := &schemas.ProviderConfig{CustomProviderConfig: replayFixtureConfig(t, true)}
	configured.CustomProviderConfig.CustomProviderKey = string(replayFixtureProvider)
	for _, firstConfig := range []*schemas.ProviderConfig{nil, {}, {CustomProviderConfig: replayFixtureConfig(t, false)}} {
		original := replayFixtureRequest()
		original.Params.Store = nil
		original.Params.ExtraParams = map[string]interface{}{"caller": "unchanged"}
		original.PreserveStatelessReasoning = true
		first := prepareStatelessReasoningReplay(nil, firstConfig, original)
		if first.PreserveStatelessReasoning {
			t.Fatal("unconfigured egress trusted caller marker")
		}
		first.Params.Store = schemas.Ptr(false)
		first.Params.ExtraParams["attempt"] = true
		next := prepareStatelessReasoningReplay(nil, configured, original)
		if original.Params.Store != nil || original.Params.ExtraParams["caller"] != "unchanged" || len(original.Params.ExtraParams) != 1 ||
			next.Input[1].ID == nil || next.PreserveStatelessReasoning {
			t.Fatal("provider policy became caller consent on fallback")
		}
	}
}

func BenchmarkReplayCompatPerAttemptCopy(b *testing.B) {
	request := replayFixtureRequest()
	configured := &schemas.ProviderConfig{CustomProviderConfig: &schemas.CustomProviderConfig{
		BaseProviderType:                schemas.OpenAI,
		CustomProviderKey:               string(replayFixtureProvider),
		OmitReplayReasoningIDsForModels: []string{replayFixtureModel},
	}}
	for _, tc := range []struct {
		name   string
		config *schemas.ProviderConfig
	}{
		{name: "disabled_common_path"},
		{name: "eligible_allowlist", config: configured},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = prepareStatelessReasoningReplay(nil, tc.config, request)
			}
		})
	}
}

func BenchmarkNativeOpencodeReplayPerAttemptCopy(b *testing.B) {
	request := replayFixtureRequest()
	request.Provider = schemas.OpencodeGo
	disabled := &schemas.ProviderConfig{OpenAIConfig: &schemas.OpenAIConfig{}}
	enabled := &schemas.ProviderConfig{OpenAIConfig: &schemas.OpenAIConfig{
		OmitReplayReasoningIDsForModels: []string{replayFixtureModel},
	}}
	for _, tc := range []struct {
		name   string
		config *schemas.ProviderConfig
	}{
		{name: "disabled_native", config: disabled},
		{name: "eligible_native", config: enabled},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = prepareStatelessReasoningReplay(nil, tc.config, request)
			}
		})
	}
}
