import { catalogNeedsBaseUrl, MODEL_CATALOG } from "./model-catalog.ts";
import { createProfileSheetState, profileAffinityModes, profileSheetReducer } from "./profile-sheet.reducer.ts";
import assert from "node:assert/strict";
import test from "node:test";

// The "ChatGPT / Codex subscription" format (codex-chatgpt) talks to a fixed
// endpoint with a ChatGPT sign-in, so the form must neither ask for a base URL
// nor let a catalogue pick reroute it to another provider.

const form = {
  name: "",
  format: "codex-chatgpt",
  model: "",
  baseUrl: "",
  proxy: "",
  apiKey: "",
  rps: "0",
  rpm: "0",
  cw: "0",
  contextMode: "detect",
  thinkingType: "__unset__",
  effort: "__unset__",
  priority: "0",
  poolExclude: false,
  streaming: true,
  maxTokens: "0",
  maxTokensField: "__unset__",
  requestTimeout: "0",
  ...profileAffinityModes(),
  sessionHeaderKey: "",
  userAgent: "",
  customHeaders: "",
  clearCustomHeaders: false,
  retry: {},
};

test("a ChatGPT subscription profile needs no base URL", () => {
  assert.equal(catalogNeedsBaseUrl({ catalogFormat: undefined, format: "codex-chatgpt" }), false);
  // A catalogue model picked in that form does not change that either.
  assert.equal(catalogNeedsBaseUrl({ catalogFormat: "compatible", format: "codex-chatgpt" }), false);
});

test("picking a catalogue model keeps the subscription format", () => {
  const preset = MODEL_CATALOG.find((p) => p.format === "compatible");
  const state = [{ type: "catalogPicked", isNew: true, preset }].reduce(
    profileSheetReducer,
    createProfileSheetState(form, ""),
  );
  assert.equal(state.form.format, "codex-chatgpt");
  assert.equal(Boolean(state.form.compatPreset), false);
  assert.equal(state.form.model, preset.id);
});

test("a sign-in blob is held in the form's key field and sent as the profile key", () => {
  let state = createProfileSheetState(form, "");
  state = profileSheetReducer(state, { type: "formFieldChanged", patch: { apiKey: '{"auth_mode":"chatgpt"}' } });
  assert.equal(state.form.apiKey, '{"auth_mode":"chatgpt"}');
  state = profileSheetReducer(state, { type: "formFieldChanged", patch: { apiKey: "" } });
  assert.equal(state.form.apiKey, "");
});
