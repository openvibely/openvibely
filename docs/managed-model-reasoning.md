# Managed model thinking settings

OpenVibely's managed preset reads `reasoning` metadata from Hosted's
`GET /inference/v1/models`. Model names do not determine its thinking controls.

```json
{
  "id": "example-model",
  "reasoning": {
    "supported": true,
    "can_disable": true,
    "supported_efforts": ["high", "max"],
    "effort_requires_thinking": true
  }
}
```

Optional `default_enabled` initializes thinking mode. If absent, thinking defaults
to On. The thinking control only offers On/Off; existing explicit choices are preserved. `default_effort` is the
OpenVibely product default supplied by Hosted: medium for Ergo and Neon, high for
GLM and DeepSeek (which do not support medium). The effort dropdown has no Provider
default option. Existing explicit saved selections take precedence; unset efforts
receive the OV default when the model settings are loaded. The effort selector is hidden for an empty list. Thinking is displayed
as always on when `can_disable` is false. The effort selector is disabled (and
omitted from form submission) when thinking is off and effort requires thinking.

The managed form stores `reasoning.enabled` in the existing `ExtraBodyJSON` column
and the selected effort in `ReasoningEffort`. There is no schema migration. At
request time the adapter combines them into a portable `reasoning` object. Hosted
validates the combination and forwards it upstream. This path bypasses local
model-specific request overrides, including the automatic Kimi thinking rule.
Other providers keep their existing behavior.

Both OAuth discovery (desktop/local web) and workspace credential discovery
(hosted web) retain the same metadata. The backend is authoritative: browser
metadata is for presentation, not permission to use unsupported settings.

Deploy the matching Hosted capability/validation update before this OV update.
No new Compose variables are required. Hosted owns the model definitions and
source references in its `docs/managed-inference.md`.

Validation includes metadata parsing for both discovery paths, configuration
persistence, managed request construction, and modal state transitions using
arbitrary model IDs. Live upstream checks on 2026-12-02 accepted all 17 supported
setting combinations; each of the five models completed a streaming tool call.
These calls check API compatibility, not the model's internal reasoning depth.

Missing reasoning metadata or `supported` other than true means unsupported.
Missing/empty effort choices mean no effort support. Saving clears unsupported
settings. Discovery must complete before saving; pending or failed discovery does
not erase saved choices. OAuth sign-in can still start before discovery.

## Temperature

Hosted supplies support metadata, not temperature values or defaults:

```json
{
  "temperature": {
    "supported": true,
    "requires_thinking_disabled": true
  }
}
```

Missing metadata or `supported: false` hides the control and omits temperature.
When `requires_thinking_disabled` is true, temperature is available only with
thinking Off. OV keeps the existing `LLMConfig.Temperature` value and default 0.
Discovery and thinking changes never choose, reset, or overwrite that value.

The form saves only an internal `_ov_temperature_supported` flag in the existing
extras column, alongside reasoning settings. This flag is removed before sending
requests; it is not a provider parameter. The temperature value stays in its
original column. Older configurations without the flag still send their saved
value, and Hosted removes it where unsupported. After discovery, saving records
explicit support or non-support. Pending discovery preserves settings and blocks
saving; OAuth setup remains available.

No database migration or Compose changes are needed. Other presets keep their
existing behavior.

## Composer effort choices

When a managed model is added or saved, OV stores the fetched reasoning and
temperature capabilities in `agent_configs.model_capabilities_json` (migration
243). The snapshot includes `model_id` so it cannot be reused for another model.
Capabilities describe available choices; selected effort and temperature remain
in their existing fields. Pending discovery does not replace the snapshot.

The composer and backend override validation both use `ConversationEfforts`.
For managed models it reads the saved snapshot instead of local model-name rules.
Missing reasoning metadata or an empty effort list provides no composer effort
choices. If effort requires thinking, the saved thinking selection controls
availability. A previous conversation override is ignored while thinking is Off,
and request construction omits effort in that state. No thinking toggle is added
to the composer.

The picker query loads bounded capability metadata and only the saved thinking
boolean, not credentials or arbitrary request extras. Opening the composer does
not call Hosted. Existing managed models acquire the snapshot when their model
list is refreshed and the configuration is saved. Other providers retain their
existing effort discovery rules. This change requires no Hosted deployment.
