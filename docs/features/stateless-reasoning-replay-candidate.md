# Stateless reasoning replay compatibility candidate

Status: offline candidate, disabled by default. Not a released feature.

Some custom OpenAI-compatible Responses backends reject reasoning item IDs even when a caller provides encrypted stateless reasoning. The reactive repair recognizes an explicit 400 saying a referenced reasoning item was not found or expired, then retries once on the same key after removing only reasoning-item IDs. This option lets an operator omit those IDs before the first upstream attempt while retaining encrypted_content, summary, and other item IDs.

Example inside one custom provider configuration (documentation only):

```json
{
  "base_provider_type": "openai",
  "omit_replay_reasoning_ids_for_models": ["muse-spark-1.3-contributor"]
}
```

The model list matches exact resolved upstream model names after alias selection. No wildcard matching; at most 64 unique names of 1–256 bytes. The option applies only to custom OpenAI-based providers, never built-in providers. Empty or omitted list disables normalization.

Eligibility requires explicit caller `store:false`, no previous_response_id, conversation, background=true, or unknown extra parameters; all reasoning items must have nonempty encrypted_content and an explicit reasoning type. Only ordinary messages, function calls/outputs, and encrypted reasoning are allowed. Stored references, server tool state, compaction, mixed reasoning shapes, raw passthrough, and large payload mode are excluded.

Each Responses provider attempt gets a private request and parameter copy before provider code can force Store=false. Eligible normalization also copies the input slice. This prevents retry/fallback policy from becoming caller consent and prevents reasoning ID removal from leaking into another provider attempt. The internal preservation marker is not JSON-addressable and is reset on Bifrost egress; direct callers of low-level Go provider/converter APIs remain trusted SDK code and can set Go fields themselves. Custom models need no catalog record to retain encrypted reasoning under the explicit operator rule, including already ID-free reasoning.

The option does not rotate keys, change timeout settings, or replay streams after output has started. It does not change the configured retry budget for ordinary upstream errors. It cannot repair upstream server failures or missing stream data. UI API-structure saves retain the configured list; there is no new UI activation control.

`BenchmarkReplayCompatPerAttemptCopy` measures the helper on Go 1.27.3, Darwin arm64 (Apple M4 Pro): disabled common path 95.07 ns/op, 432 B/op, 2 allocs/op; eligible allowlist path 217.2 ns/op, 880 B/op, 3 allocs/op. These are helper-only per-attempt costs, not an end-to-end latency delta.

## Offline validation

From the `core` module with the repository workspace enabled:

```sh
GOTOOLCHAIN=go1.27.3 GOMAXPROCS=2 go test -p 2 -race . ./schemas ./providers/openai -run 'Test(ReplayCompat|ResponsesRetryDropsOnlyNonReplayableReasoningItemID|IsReasoningItemIDRejection|StripResponsesReasoningItemIDsRewritesRawPassthrough|ReplayCompatibility)' -count=1
GOTOOLCHAIN=go1.27.3 GOMAXPROCS=2 go test -p 2 -run '^$' -bench '^BenchmarkReplayCompatPerAttemptCopy$' -benchmem -count=1 .
```

The source test command covers unary and streaming replay, default-off behavior, retry budget, per-attempt isolation, ID-only repair, raw passthrough rewriting, config validation, and OpenAI conversion. A separate run of the source-only loopback/Newman folder is still required for gateway transport acceptance.

Provider harness folder 328 adds native unary, native streaming, default-off, and OpenAI drop-in streaming cases. The drop-in case also pins empty truncation and missing message-content defaults; native Responses intentionally retains its native wire format. These opt-in cases use only loopback fixtures, not live providers. Start `tests/e2e/api/fixtures/replay-compat-server.py`, configure two isolated custom OpenAI providers targeting its loopback endpoint, enable the list on one only, and set `replayCompatFixture=enabled` plus `replayCompatEnabledModel` and `replayCompatDisabledModel` to those provider/model routes. Filter by `openai` and `replay-compat`. An unset fixture skips; skips are not acceptance.
