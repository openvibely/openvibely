# Provider catalogs

Discovery is scoped to a named provider connection. Model configuration IDs remain
stable for existing tasks, conversations, defaults and favorites. The composer
uses the connection ID, not the provider brand, to group its rail icons.

Authentication selects the endpoint:

- Anthropic: `/v1/models`, API key or OAuth; `AnthropicVersion` is a tested API contract.
- OpenAI OAuth: ChatGPT `/backend-api/codex/models`; `CodexClientVersion` is a tested
  client release and affects model visibility. Update deliberately with parser tests.
- OpenAI API key: public `/v1/models`; basic identity data only. Bundled metadata
  supplements known models. Unknown model capabilities remain unspecified.
- Gemini OAuth: Cloud Code `fetchAvailableModels`, using the personal/business
  endpoint associated with the token. Picker groups map reasoning efforts to IDs.
- Gemini API key: Generative Language `/v1beta/models`; only generation models.
- OpenVibely and local compatible servers: their configured `/models` endpoint.
- Ollama: `/api/tags`. Capability data unavailable here remains unspecified.

The owning server refreshes after scheduled OAuth token renewal, at most every six
hours, with a five-minute failure retry delay. Settings also offers explicit refresh.
Discovery never blocks opening a model picker. Failed, empty, or invalid responses
preserve the last successful snapshot; without one, built-in catalog metadata is
used as an unverified fallback. Existing installations retain their saved models
as an initial offline catalog. Provider responses never replace app transport or
prompt policy, and OpenAI `ultra` remains unsupported by the current workflow.

Tests use fake transports and temporary databases; no credentials are checked in.
