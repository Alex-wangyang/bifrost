import { describe, expect, it } from "vitest";
import { customProviderConfigSchema, formCustomProviderConfigSchema, openaiConfigFormSchema } from "./schemas";
describe("replay compatibility config persistence", () => {
	it("survives both API and form parsing", () => {
		const input = { base_provider_type: "openai", omit_replay_reasoning_ids_for_models: ["muse-spark-1.3-contributor"] };
		expect(customProviderConfigSchema.parse(formCustomProviderConfigSchema.parse(input))).toEqual(input);
	});
	it("rejects unbounded, ambiguous, and duplicate model selectors", () => {
		for (const models of [["*"], [" x"], ["x\n"], ["x", "x"], ["x".repeat(257)], ["界".repeat(86)], Array(65).fill("x")]) {
			for (const schema of [customProviderConfigSchema, formCustomProviderConfigSchema]) {
				expect(schema.safeParse({ base_provider_type: "openai", omit_replay_reasoning_ids_for_models: models }).success).toBe(false);
			}
		}
	});
	it("preserves the native OpenCode Go opt-in through form parsing", () => {
		const input = { disable_store: false, omit_replay_reasoning_ids_for_models: ["muse-spark-1.3-contributor"] };
		expect(openaiConfigFormSchema.parse(input)).toEqual(input);
		for (const models of [["*"], [" x"], ["x\n"], ["x", "x"], ["界".repeat(86)], Array(65).fill("x")]) {
			expect(openaiConfigFormSchema.safeParse({ ...input, omit_replay_reasoning_ids_for_models: models }).success).toBe(false);
		}
	});
});