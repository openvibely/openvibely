# Models User Guide

Use **Settings → Providers** (`/providers`) to connect accounts, discover models, and configure defaults.

## What This Page Is For

Models are the execution engines used by Chat and Tasks.

Why this matters:

- No configured models means task/chat execution is blocked.
- Model choice affects quality, speed, cost, and tool behavior.
- Default model determines what runs when a task/chat turn does not choose one explicitly.

## Recommended Setup

**Start with Codex `gpt-5.6-sol` at `medium` reasoning effort.** This remains OpenVibely's default model and the setup it is tuned against. Choose `gpt-6-astra` for the hardest end-to-end work, `gpt-6.1-sol` for near-Astra performance at lower cost, or `gpt-6-luna` for efficient high-volume work when those models are available to your OpenAI account.

For lower cost, use `gpt-5.6-terra`; for efficient high-volume work, use `gpt-5.6-luna`. Increase effort to `high`, `xhigh`, or `max` only when representative tasks show a useful quality gain. Use `none` or `low` for latency-sensitive work.

**Secondary: Claude Opus** for teams that prefer Anthropic. Opus at `medium` effort performs comparably for most coding tasks at a lower latency and cost than higher effort levels.

**Avoid `low` effort for task execution.** `low` is fast but the model skips reasoning steps that matter for correctness. It is fine for lightweight utility tasks but not recommended as a default.

## Connect A Provider

1. Open **Settings → Providers → Add provider**.
2. Choose the provider and authentication method. Enter an API key or connect your account through OAuth; local providers use their server URL.
3. Save the connection. Available models are discovered for that account.
4. Open **Edit** on its provider card, choose the **Models** tab, select a model, and adjust its supported settings or mark it as the default. Save your changes.

Use **Refresh models** on the provider card to reload its catalog. Give additional connections to the same provider distinct names so you can distinguish accounts in the model picker.

### Local model servers

Desktop and the standalone web server accept HTTP on `localhost`, `127.0.0.1`, and `[::1]` without extra configuration. Try `http://localhost:11434` for Ollama, `http://127.0.0.1:1234/v1` for LM Studio, or `http://[::1]:8000/v1` for vLLM listening on IPv6. Custom OpenAI-compatible providers can use the same loopback addresses.

Loopback refers to the machine or container running OpenVibely. For a model server on another computer, use its private address (for example, `http://192.168.1.50:1234/v1`) or a hostname that resolves to it. OpenVibely also accepts HTTP and HTTPS on shared addresses in `100.64.0.0/10`, including Tailscale addresses. Public model endpoints accept HTTP and HTTPS. Use HTTPS to keep credentials, prompts, and responses encrypted in transit. Enter the final URL directly because OpenVibely does not follow provider redirects.

## OpenVibely Account Access

The built-in OpenVibely provider offers guest access where available. Sign in to use your OpenVibely account and its model credit. Account usage meters show the available balance; insufficient credit stops work with an error instead of repeatedly retrying it. You can also connect your own provider accounts or local inference server.

## Reconnect An Account

Use the provider card or account usage popup to reconnect without leaving your current project. If a localhost callback cannot open on a remote installation, paste the full callback URL into the sign-in form and choose **Complete OAuth**. Sign-out retains the account identity and usage history; reconnect the same account to resume using it.

## Supported Models

### Anthropic

OpenVibely currently budgets Anthropic requests with a 200k context window. Claude Code's separate `[1m]` model selections are not exposed; provider support for 1M context does not enable that mode in OpenVibely.

Sonnet 5.5 is the direct Anthropic text fallback. If the selected model cannot process an image, OpenVibely first looks for a saved vision-capable model. If none qualifies and `ANTHROPIC_API_KEY` is set, it uses Sonnet 5.5 for the image. The Models tab hides Temperature for Claude 4.7 and later.

Anthropic retired Sonnet 4.5 on November 30, 2026. If you have a saved direct Anthropic configuration using Sonnet 4.5, open its provider settings, select Sonnet 5.5, and save.

| Model | Effort Options | Notes |
|---|---|---|
| Claude Opus 5.6 (`claude-opus-5-6`) | low / medium (default) / high / xhigh / max | 128k default and maximum output. Adaptive thinking is always on. |
| Claude Opus 5.5 (`claude-opus-5-5`) | low / medium / high / xhigh / max | 128k max output; adaptive thinking is always on. |
| Claude Opus 5 (`claude-opus-5`) | low / medium / high / xhigh / max | Previous Opus generation. 128k max output. |
| Claude Sonnet 5.5 (`claude-sonnet-5-5`) | low / medium / high / xhigh / max | Latest Sonnet generation, released September 28, 2026; Claude API model ID `claude-sonnet-5-5`. 128k max output; adaptive thinking is always on. |
| Claude Sonnet 5 (`claude-sonnet-5`) | low / medium / high / xhigh / max | Previous Sonnet generation. 128k max output. |
| Claude Mythos 5.2 (`claude-mythos-5-2`) | low / medium (default) / high / xhigh / max | 128k default and max output; adaptive thinking is always on. Supports fast mode, OAuth, and native compaction. Uses OpenVibely’s standard 200k context budget. |
| Claude Fable 5.2 (`claude-fable-5-2`) | low / medium (default) / high / xhigh / max | 128k default and max output; adaptive thinking is always on. Supports fast mode, OAuth, and native compaction. Uses OpenVibely’s standard 200k context budget. |
| Claude Fable 5.1 (`claude-fable-5-1`) | low / medium / high / xhigh / max | Previous Fable generation. 128k max output; adaptive thinking is always on. |
| Claude Mythos 5.1 (`claude-mythos-5-1`) | low / medium / high / xhigh / max | Limited-availability Project Glasswing model. 128k max output; adaptive thinking is always on. Forced `tool_choice` values `any` and `tool` are unsupported. Requires 30-day data retention unless Anthropic authorizes otherwise. |
| Claude Fable 5 (`claude-fable-5`) | low / medium / high / xhigh / max | 128k max output; adaptive thinking is always on. |
| Claude Mythos 5 (`claude-mythos-5`) | low / medium / high / xhigh / max | Limited-availability model. 128k max output; adaptive thinking is always on. |
| Claude Opus 4.8 (`claude-opus-4-8`) | low / medium / high / xhigh / max | 128k max output. |
| Claude Opus 4.7 (`claude-opus-4-7`) | low / medium / high / xhigh / max | 128k max output. |
| Claude Sonnet 4.6 (`claude-sonnet-4-6`) | low / medium / high / max | 64k max output. |
| Claude Haiku 4.5 (`claude-haiku-4-5-20251001`) | none | No reasoning effort support. Legacy. |
| Claude Haiku 5.5 (`claude-haiku-5-5`) | low / medium (default) / high / xhigh / max | Available with an Anthropic API key or OAuth. 128k max output; adaptive thinking is always on; `temperature`, `top_p`, and `top_k` are unsupported. OpenVibely keeps its standard 200k context budget and does not enable Anthropic's 1M context mode. |
| Claude Opus 4.6 (`claude-opus-4-6`) | low / medium / high / max | Legacy. |

### OpenAI (Codex)

| Model | Reasoning Efforts | Notes |
|---|---|---|
| gpt-6.3-astra | low / medium (default) / high / xhigh / max | 272k working context. Supports web search and native compaction. |
| gpt-6-astra | low / medium / high / xhigh / max | 1.05M context, 128k max output. Temperature is unsupported. Availability depends on OpenAI account rollout. |
| gpt-6.1-sol | low / medium / high / xhigh / max | Near-Astra performance for complex coding and agentic work at lower cost. OpenVibely uses the standard 272k effective context budget. Temperature is unsupported. Use Responses for tool calling; Chat Completions supports text generation without tools. Availability depends on OpenAI account and client rollout. |
| gpt-6-sol | none / low / medium / high / xhigh / max | Strong reasoning for coding and agentic workflows. 1.05M context, 128k max output. |
| gpt-6-luna | none / low / medium / high / xhigh / max | Efficient tier for focused, high-volume work. 1.05M context, 128k max output. |
| gpt-5.6-sol | none / low / medium / high / xhigh / max | Default flagship tier. 1.05M context, 128k max output. |
| gpt-5.6-terra | none / low / medium / high / xhigh / max | Balances intelligence and cost. 1.05M context, 128k max output. |
| gpt-5.6-luna | none / low / medium / high / xhigh / max | Efficient high-volume tier. 1.05M context, 128k max output. |
| gpt-5.5 | low / medium / high / xhigh | Codex 5.5 frontier model. |
| gpt-5.5-pro | low / medium / high / xhigh | Pro/Enterprise tier. |
| gpt-5.4 | low / medium / high / xhigh | API key only; retired from Codex usage. |
| gpt-5.4-mini | low / medium / high / xhigh | API key only; retired from Codex usage. |
| gpt-5.3-codex | low / medium / high / xhigh | Legacy. |

The retired `gpt-5.2-codex`, `gpt-5.1-codex`, `gpt-5.1-codex-max`, `gpt-5.1-codex-mini`, and `gpt-5-codex` models are no longer offered. OpenAI shut down their API access on July 23, 2026. See [OpenAI's deprecation notices](https://developers.openai.com/api/docs/deprecations).

The GPT-6 catalog advertises a separate 1.05M API context mode. OpenVibely does not enable that mode here; it mirrors Codex's standard 272k effective context budget for GPT-6 preflight checks and automatic compaction. OpenAI applies long-context pricing above 272k input tokens, so the published base token price should not be treated as flat pricing for larger histories.

### Output Token Caps

For OpenAI-compatible providers and Ollama, the provider editor's Models tab exposes `Max output tokens`. Set an output allowance that leaves room for input within the configured context window. For windows smaller than 32,768 tokens, the editor limits output to one quarter of the window.

OpenAI and Anthropic configurations do not expose this output setting; their adapters manage the output budget. This is separate from the `Context window` and `Compact at tokens` controls.

## Provider-Specific Options

### Anthropic

- Supports API key or OAuth-based flows.
- For supported models, `Claude Effort` (`low`, `medium`, `high`, `xhigh`, `max`; availability varies by model) is sent to API/OAuth calls as `output_config.effort`. The selected value is validated against the model before it is saved and again before a request is sent.
- Effort and thinking mode are separate controls. Claude 5 models use adaptive thinking; older models may use manual extended thinking budgets. Blank or unsupported effort values are omitted so the provider default applies.

### OpenAI

- Auth options include API key and OAuth.
- For supported Codex models, `Codex Reasoning Effort` is available. GPT-6 Astra and GPT-6.1 Sol support `low`, `medium`, `high`, `xhigh`, and `max` (not `none`); GPT-6 Sol/Luna and GPT-5.6 also support `none`. OpenVibely uses `medium` by default for these models.
- GPT-6 Astra and GPT-6.1 Sol do not support configurable temperature. OpenVibely hides the field and discards submitted or stale values for those configurations.
- First-party OpenAI configs use OpenVibely's OpenAI/Codex provider path, not the generic OpenAI-compatible Chat Completions adapter.
- GPT-6 Sol/Luna use Responses for tool-using reasoning workflows. Their Chat Completions fallback constrains function-tool calls to `reasoning_effort: none`; without tools it preserves the selected effort. Sampling parameters are omitted whenever their Chat Completions reasoning effort is above `none`.
- GPT-6.1 Sol uses Responses Lite over WebSocket for tool calling, including web search through `web.run`; its Chat Completions support is text-only.

#### Image Generation

In an OpenAI conversation with tools and file publication enabled, ask for an image (for example, “Generate an image of a goat”). The `image_gen.imagegen` tool generates a PNG with `gpt-image-2` and publishes it as a downloadable chat artifact. It uses your configured OpenAI API key or OAuth account through a separate image endpoint; your account must have access to image generation.

Ask for a transparent background or background removal to use the tool’s `transparent_background` option. Generated PNGs retain their transparency.

Ask for changes to a recent image to edit it, or supply local PNG, JPEG, or WebP reference files. The tool accepts up to five references, using either recent conversation images or local paths in one call. Image generation is unavailable in Plan mode or when file publication is disabled. This integration applies to the first-party OpenAI Responses workflow.

#### GPT-6 Workflow Controls

`gpt-6-astra`, `gpt-6-sol`, and `gpt-6-luna` use the same OpenAI API key or OAuth configuration as other first-party OpenAI models. They do not change the default model, provider, credential type, or endpoint family.

GPT-6 workflow behavior is gated to those three exact first-party model IDs:

- Mid-turn steering can be delivered as `response.steer` only while the active GPT-6 WebSocket response is steerable. If the WebSocket is unavailable, the response already completed, the stream falls back to HTTP, or OpenAI rejects the steer event before accepting it, OpenVibely falls back to its normal queued follow-up or cancellation semantics and does not claim mid-turn delivery. A successor `response.created` commits an accepted steer and records it as applied atomically. If the connection ends first, OpenVibely preserves the instruction as an unknown provider outcome without replaying it; after the execution stops, the composer surfaces it as uncertain so the user can discard it or explicitly resend it.
- Steering does not erase output that has already been emitted and does not interrupt an already-started local tool call. Existing approval, grant, and cancellation boundaries still apply.
- Reasoning-effort changes between supported GPT-6 Responses turns can be sent as a `configuration_update` input item so the request-level effort stays stable for cache reuse. Non-GPT-6 OpenAI models, OpenAI-compatible models, and unsupported transports do not receive `configuration_update` items. When a GPT-6 model is selected as a mixture aggregator, its aggregator request remains a normal Responses call and may use `configuration_update`; mixture reference models are unaffected.
- Responses Lite does not support standard Responses async function tools. GPT-6 runtime tools are therefore sent without `async: true` and execute through the normal synchronous tool loop. The durable async-tool records remain reserved for a future non-Lite transport that explicitly supports acknowledgement and resume-sampling events.
- Astra supports `low`, `medium`, `high`, `xhigh`, and `max` reasoning effort. `none` effort and temperature are unsupported for Astra; Sol and Luna retain their model-specific settings described above.
- OpenAI Fast mode and EU data-residency compatibility are provider/account constraints outside the standard text/task workflow. If those constraints make an Astra workflow unavailable, OpenVibely keeps the normal non-steered queued follow-up behavior.

### OpenAI-Compatible Chat Completions

- Provider choices in the UI include OpenRouter, NVIDIA NIM, Local vLLM, LM Studio, SGLang, LiteLLM, DeepInfra, Fireworks, Groq, Mistral, Cerebras, Together, Hugging Face Router, DeepSeek, Moonshot, DashScope, DashScope Intl, Alibaba Coding Plan, Z.AI / GLM, Z.AI Coding Plan, NovitaAI, Venice, Qianfan, Kilo Code, Arcee AI, StepFun, StepFun Step Plan, GMI Cloud, Chutes, Tencent TokenHub, Tencent TokenHub Intl, Xiaomi MiMo, Inferrs Local, ds4 Local, and Custom OpenAI-Compatible.
- Each non-Custom OpenAI-compatible preset sets its default base URL. Presets auto-load available models when selected, except Z.AI Coding Plan, which uses an editable model ID. If you enter an API key, discovery retries with the key in a request header.
- Local/self-hosted presets such as `Local vLLM`, `LM Studio`, `SGLang`, `LiteLLM`, `Inferrs Local`, and `ds4 Local` allow blank API keys. `Custom OpenAI-Compatible` is manual-entry oriented; enter the base URL and exact model ID expected by your server or gateway.
- API keys are sent in headers, not URL parameters. Local/self-hosted servers may allow the API key field to remain blank.
- OpenAI-compatible configs call `base_url + /chat/completions` and store the exact model ID after trimming whitespace.
- **Context and compaction** (Models tab): discovery supplies reported limits when available. Set **Context window** to match your server, **Max output tokens** to reserve output space, and **Compact at tokens** to choose when history is compacted. The editor fills suggested positive values; verify them when the endpoint does not report its limits.

- **Mistral Large 4**: on the Mistral preset, `mistral-large-4` and `mistral-large-4-0` offer exactly `low`, `medium`, and `high` reasoning effort. New configurations default to `high`. Supported configured values are sent as `reasoning_effort`; unset or unsupported values are omitted. Reasoning consumes the output-token budget, so allow enough **Max output tokens** for both thinking and the final answer. Structured thinking is retained separately from the visible answer. See [Mistral reasoning documentation](https://docs.mistral.ai/inference/conversations/reasoning).

### Step 5 (StepFun)

Choose the existing **StepFun** preset, enter your StepFun API key, and select or manually enter the exact model ID `step-5`. The preset uses `https://api.stepfun.ai/v1/` through the OpenAI-compatible integration. Reasoning effort offers `low`, `medium` (default), `high`, `xhigh`, and `max`; the selected value is sent as `reasoning_effort`.

New configurations default to a 1,000,000-token context window and 64,000 maximum output tokens. Smaller user-configured context and output caps remain effective. These defaults and effort controls apply only to `step-5` on the StepFun preset, not Step 5 Preview, other model IDs, or StepFun Step Plan. Manual model IDs and custom request-body fields remain available. Video input is outside this integration's scope.

See the [Step 5 model guide](https://platform.stepfun.ai/docs/en/guides/models/step-5) and [Chat Completions API reference](https://platform.stepfun.ai/docs/en/api-reference/chat/chat-completion-create).

### Qwen4-Max (DashScope)

Choose **Qwen / DashScope** or **Qwen / DashScope Intl**, enter your Model Studio API key, and select `qwen4-max`. These presets use Chat Completions. This entry does not configure Token Plan or `qwen4-max-preview`.

The preset base URLs are `https://dashscope.aliyuncs.com/compatible-mode/v1` and `https://dashscope-intl.aliyuncs.com/compatible-mode/v1`. You can instead enter your workspace endpoint, such as `https://{WorkspaceId}.cn-beijing.maas.aliyuncs.com/compatible-mode/v1` or `https://{WorkspaceId}.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1`. Match the key, region, workspace, and model entitlement; availability and pricing depend on your account. See Alibaba’s [Chat Completions configuration](https://help.aliyun.com/zh/model-studio/qwen-api-via-openai-chat-completions).

Select `low`, `high` (default), or `xhigh` reasoning effort. Requests send `reasoning_effort` and omit conflicting `thinking_budget`. Output uses `max_completion_tokens`, capped at 262,144 combined reasoning and answer tokens. Input and reserved output share a 1,000,000-token context. Preflight estimates the complete request and reserves output plus a safety margin. The automatic output reservation is 16,384 tokens; smaller configured limits remain effective. Extra body fields cannot override the output cap. Large budgets can increase usage costs.

Text, streamed responses, and function tools are supported, with `reasoning_content` preserved unchanged in history. OpenVibely does not encode Qwen video content blocks, so this integration does not support video attachments. See the [Qwen4-Max specification](https://help.aliyun.com/en/model-studio/qwen4-max) and [November 16, 2026 announcement](https://www.alibabacloud.com/en/press-room/alibaba-unveils-qwen4-max).

### Z.AI Coding Plan (GLM-5.4)

Select **Z.AI Coding Plan**, enter an eligible Coding Plan API key, and save the prefilled exact model ID `glm-5.4`. The preset supplies `https://api.z.ai/api/coding/paas/v4` and uses Chat Completions. The model ID remains editable without model discovery. The separate **Z.AI / GLM** preset retains `https://api.z.ai/api/paas/v4/` and its existing standard API behavior.

An active eligible GLM Coding Plan is required. Obtain a Personal Coding Plan API key or Team Plan key for your subscription; an endpoint change does not change a Standard key's billing type. See Z.AI's [key management guide](https://docs.z.ai/devpack/notice/api-key-management) and [supported tool eligibility](https://docs.z.ai/devpack/tool/others). Protocol compatibility does not establish subscription eligibility for every tool; verify your permitted use with Z.AI.

Z.AI's [Coding Plan model guide](https://docs.z.ai/devpack/latest-model) explicitly enables images for `glm-5.4` on this endpoint. The [Chat Completions schema](https://docs.z.ai/api-reference/llm/chat-completion) specifies `image_url` content parts with a URL or Base64 image. OpenVibely reuses its existing Base64 image attachment path, streaming, and function-tool loop. Mocked adapter tests cover a PNG request, streamed text, and a `read_file` call with its result sent back; they do not verify live account access.

The [GLM-5.4 model page](https://docs.z.ai/guides/llm/glm-5.4) now publishes a 1M context length and 128K maximum output, plus streaming and function calling. This preset adds no model-specific context/output defaults, pricing, or reasoning-effort choices. Review the Models tab against your account's limits. The vision exception applies only to exact `glm-5.4` at the Coding Plan URL (with an optional trailing slash); GLM-5.3 and other compatible configurations retain their existing capability classification.

### GigaChat 4 through vLLM or SGLang

Use **Local vLLM** or **SGLang** with Chat Completions. Set the base URL to your server's `/v1` endpoint (for example, `http://localhost:8000/v1` for vLLM or `http://localhost:30000/v1` for SGLang), then select or enter the exact served ID:

- `ai-sage/GigaChat4-37B-A4B`
- `ai-sage/GigaChat4-708B-A41B`

In Generation settings, **GigaChat 4 mode** offers **Instant** and **Reasoning**, sending `chat_template_kwargs.reasoning` as `false` and `true`, respectively. The editor defaults to Reasoning; existing configurations without a mode retain the server/extra-body setting. No `reasoning_effort` is sent for these IDs. Other extra-body fields, including other template arguments, are preserved.

Both IDs default to **1,048,576 input-context tokens** when the server supplies no limit. Smaller user or reported server limits take precedence. Set a smaller context window to match your deployment. This does not infer an output maximum; configured/reported output limits and the normal output reservation still apply.

Install a runtime build with GigaChat 4 support using the official model-card instructions. Enable its reasoning and function-tool parsers: the vLLM examples use `--reasoning-parser gigachat4 --tool-call-parser gigachat4 --enable-auto-tool-choice`; SGLang examples use automatic parsers. Streamed `reasoning`/`reasoning_content` is kept separate from final answer text. Tool calls use the existing function-tool flow.

Custom served names do not receive automatic mode choices or context defaults. Set the context manually and use **Extra body JSON**, for example `{"chat_template_kwargs":{"reasoning":false}}` for Instant or `true` for Reasoning. This integration targets self-hosted OpenAI-compatible servers; it does not configure Sber's separately authenticated hosted API.

Deployment and licensing differ:

- **37B-A4B:** the [official 37B card](https://huggingface.co/ai-sage/GigaChat4-37B-A4B) specifies a noncommercial individual license. Its FP8 example uses one H100 80GB; weights need about 40GB, plus runtime/cache memory.
- **708B-A41B:** the [official 708B card](https://huggingface.co/ai-sage/GigaChat4-708B-A41B) specifies MIT. Deployment requires substantial multi-GPU hardware; follow its serving instructions and memory requirements.

The [release announcement](https://giga.chat/blog/en/posts/gigachat-4) and [technical report](https://giga.chat/blog/en/posts/gigachat-4-tech-report) are dated November 26, 2026 and describe the hybrid modes and million-token context.

### Ollama

- Set `Base URL` (default `http://localhost:11434`).
- Use a listed model or enter `Custom Model Name`.

### Mixture of Models

- A Mixture of Models is a virtual model config composed from existing non-mixture model configs.
- Choose one `Aggregator Model` and one or more `Reference Models` in the model dialog. The same model can be both the aggregator and one reference if you want it to provide advisory output before its final answer.
- On each turn, reference models run first as private advisory calls with tools disabled. Their outputs are not shown as separate chat/task messages.
- The aggregator then runs as the acting model with normal OpenVibely behavior, including tools, streaming, attachments, task updates, and channel replies.
- The dialog shows the cost warning `This mixture calls N reference models plus 1 aggregator model per turn.`
- You cannot delete a model config while a mixture uses it as an aggregator or reference; remove it from the mixture first.

## Default Model Behavior

- First configured model becomes default automatically when no default exists.
- You can set another model as default from the card menu.
- Deleting a default model prompts reassignment when needed.
- Deleting the last remaining model is allowed.

Why default matters:

- It is the fallback model for most task/chat actions.
- Keeping a sensible default prevents accidental “no model selected” friction.

## OAuth Connection Status

Provider cards show the connected account and whether reconnection is required. Use **Reconnect** when authentication expires or the provider requires renewed consent.

### Hosted/VPS OAuth Setup

For remote deployments (for example `https://dubee.org`), set `APP_BASE_URL` in your environment.

- Example: `APP_BASE_URL=https://dubee.org`
- Do not set this to `localhost` on hosted servers.
- If `APP_BASE_URL` is not set, OAuth defaults to localhost callback mode (intended for local development).

Hosted callback paths in normal hosted mode:
- Anthropic: `/callback`
- OpenAI: `/auth/callback`

If provider OAuth apps only accept localhost redirect URIs, use manual localhost mode on VPS:
- Set `OAUTH_REDIRECT_MODE=localhost_manual`
- Start OAuth from `/providers`
- After provider redirects to failed localhost URL, copy that full URL
- Paste it into the callback URL field on `/providers` and click `Complete OAuth`

This mode keeps localhost redirect URIs provider-compatible while still completing token exchange on the VPS.

## Worker Pool Settings Per Model

In the provider editor’s **Models** tab:

- `Max Workers` (`0` means use the global worker pool; positive values set a per-model cap with no product-level maximum)
- `Inactivity timeout (seconds)` (resets on model and tool activity; 0 uses the 30-minute default)

Per-model utilization is visible in `/workers`.

Why use model worker limits:

- Protect expensive/slower models from overuse.
- Prevent one model from consuming all worker capacity.

## Auto-Start Option

`Start created tasks automatically` makes tasks created with that model move directly toward execution.

Use this when you want “create task -> run immediately” behavior by default for that model.

## Important UX Guardrail

If no models are configured, Chat and Task execution actions are blocked and show a toast linking to `/providers`.

## Fast Mode

For supported OpenAI and Claude models, the model controls offer **Fast mode**. It requests faster service with higher cost or plan usage. Model, reasoning-effort, and Fast mode selections persist for the relevant Chat or task context.
