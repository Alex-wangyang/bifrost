package schemas

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReplayCompatibilityConfigValidation(t *testing.T) {
	for _, models := range [][]string{nil, {}, {"muse-spark-1.3-contributor"}} {
		config := &CustomProviderConfig{BaseProviderType: OpenAI, OmitReplayReasoningIDsForModels: models}
		if err := config.ValidateReplayCompatibility(); err != nil {
			t.Fatalf("valid allowlist rejected: %v", err)
		}
	}
	for _, models := range [][]string{{""}, {"*"}, {"muse?"}, {" x"}, {"x\n"}, {"x", "x"}, {strings.Repeat("x", 257)}, make([]string, 65)} {
		config := &CustomProviderConfig{BaseProviderType: OpenAI, OmitReplayReasoningIDsForModels: models}
		if config.ValidateReplayCompatibility() == nil {
			t.Fatalf("invalid allowlist accepted: %#v", models)
		}
	}
	config := &CustomProviderConfig{BaseProviderType: Anthropic, OmitReplayReasoningIDsForModels: []string{"muse"}}
	if config.ValidateReplayCompatibility() == nil {
		t.Fatal("non-OpenAI custom provider accepted the allowlist")
	}
}

func TestNativeOpencodeReplayCompatibilityValidation(t *testing.T) {
	var decoded ProviderConfig
	body := `{"openai_config":{"disable_store":true,"omit_replay_reasoning_ids_for_models":["muse-spark-1.3-contributor"]}}`
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"omit_replay_reasoning_ids_for_models":["muse-spark-1.3-contributor"]`) {
		t.Fatalf("provider config did not round-trip the native allowlist: %s", encoded)
	}
}
