-- ChatGPT / Codex subscription profiles (format codex-chatgpt): the key column
-- holds the sealed ChatGPT sign-in instead of an API key. The idempotent
-- schema supplies the same constraint; this migration records the feature
-- version for existing installs.
ALTER TABLE llm_profiles DROP CONSTRAINT IF EXISTS llm_profiles_format_check;
ALTER TABLE llm_profiles ADD CONSTRAINT llm_profiles_format_check
    CHECK (format IN ('openai','anthropic','openai-responses','ollama','bedrock-gateway','codex-chatgpt'));
