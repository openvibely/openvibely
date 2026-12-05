# Model response contracts

These fixtures contain allowlisted fields captured from successful authenticated model-list requests. Credentials, account identifiers, quotas, billing data, provider instructions, and runtime prompts are not included. The files preserve the original response shapes; they are not inference-access guarantees.

- `openai.json`, `openai2.json`: two distinct ChatGPT OAuth connections, `/backend-api/codex/models?client_version=0.174.0`. Their model IDs match but their service tiers differ. Only the first account's conservative catalog supplies the bootstrap snapshot.
- `anthropic.json`: OAuth `/v1/models`, `anthropic-version: 2023-06-01`, `anthropic-beta: oauth-2025-04-20`; complete single page.
- `gemini.json`: personal OAuth `fetchAvailableModels`, including picker grouping and thinking variants. Not a business OAuth or API-key response.
- `openvibely.json`: OAuth `/inference/v1/models`. Reasoning and temperature are top-level model fields, as in the original managed-inference schema.

No OpenAI, Anthropic, or Gemini API-key credentials were available for live capture. Existing synthetic authentication/pagination tests still cover those routes. Their bootstrap definitions remain the existing built-in catalog. Gemini business OAuth also retains the existing fallback; the personal OAuth snapshot is not used for it. Local servers and legacy hosted endpoints do not receive these provider snapshots.

Production snapshots in `../snapshots` use the existing `models.DiscoveredModel` JSON schema, also used by the connection cache. Only visible entries are bundled. Per-account successful results remain authoritative over bundled fallback data. Missing capabilities remain unknown so local model policy can supply them; explicit empty reasoning/service-tier arrays survive JSON persistence.

To deliberately update snapshots after reviewing sanitized fixtures and parser tests:

```sh
OV_UPDATE_PROVIDER_SNAPSHOTS=1 go test ./internal/service/providerdiscovery -run TestBundledSnapshotsMatchCapturedResponses -count=1
go test ./internal/service/providerdiscovery ./internal/models -count=1
```

The second invocation recompiles embedded data and checks that snapshots exactly match the reviewed response conversion. Normal test runs never write snapshots or contact providers.
