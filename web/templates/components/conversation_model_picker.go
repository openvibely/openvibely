package components

import (
	_ "embed"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
)

//go:embed conversation_model_picker.css
var conversationModelPickerCSS string

//go:embed picker_loading.css
var pickerLoadingCSS string

// ProviderIconKey identifies the shared brand mark for a provider connection.
func ProviderIconKey(provider models.LLMProvider, preset string) string {
	return pickerProvider(models.LLMConfig{Provider: provider, PresetSlug: preset})
}

func pickerProvider(c models.LLMConfig) string {
	switch c.Provider {
	case models.ProviderAnthropic:
		return "Anthropic"
	case models.ProviderOpenAI:
		return "OpenAI"
	case models.ProviderGemini:
		return "Google Gemini"
	case models.ProviderOllama:
		return "Ollama"
	case models.ProviderMixture:
		return "Mixture"
	case models.ProviderOpenAICompatible:
		labels := map[string]string{
			"openvibely":          "OpenVibely",
			"openrouter":          "OpenRouter",
			"nvidia_nim":          "NVIDIA NIM",
			"vllm":                "Local vLLM",
			"lm_studio":           "LM Studio",
			"sglang":              "SGLang",
			"litellm":             "LiteLLM",
			"deepinfra":           "DeepInfra",
			"fireworks":           "Fireworks",
			"groq":                "Groq",
			"mistral":             "Mistral",
			"cerebras":            "Cerebras",
			"together":            "Together",
			"huggingface_router":  "Hugging Face Router",
			"deepseek":            "DeepSeek",
			"moonshot":            "Moonshot",
			"dashscope":           "Qwen / DashScope",
			"dashscope_intl":      "Qwen / DashScope Intl",
			"alibaba_coding_plan": "Alibaba Coding Plan",
			"zai_glm":             "Z.AI / GLM",
			"zai_coding_plan":     "Z.AI Coding Plan",
			"novita":              "NovitaAI",
			"venice":              "Venice",
			"qianfan":             "Qianfan",
			"kilo_code":           "Kilo Code",
			"arcee":               "Arcee AI",
			"stepfun":             "StepFun",
			"stepfun_step_plan":   "StepFun Step Plan",
			"gmi_cloud":           "GMI Cloud",
			"chutes":              "Chutes",
			"tokenhub":            "Tencent TokenHub",
			"tokenhub_intl":       "Tencent TokenHub Intl",
			"xiaomi_mimo":         "Xiaomi MiMo",
			"inferrs":             "Inferrs Local",
			"ds4":                 "ds4 Local",
			"custom":              "Custom OpenAI-Compatible",
		}
		if label := labels[c.PresetSlug]; label != "" {
			return label
		}
		if c.PresetSlug != "" {
			return c.PresetSlug
		}
		return "OpenAI-compatible"
	}
	return string(c.Provider)
}

func pickerEfforts(c models.LLMConfig) string {
	return strings.Join(models.ConversationEfforts(c), ",")
}
func pickerDefaultEffort(c models.LLMConfig) string {
	if c.DiscoveryMetadata() != nil {
		return c.EffectiveEffort()
	}
	if models.ValidConversationEffort(c, c.ReasoningEffort) {
		return c.ReasoningEffort
	}
	if spec, ok := models.LookupModel(c.Provider, c.Model); ok {
		return spec.DefaultReasoningEffort
	}
	return ""
}

func pickerModelName(c models.LLMConfig) string { return c.ModelDisplayName() }

// pickerModelLabel is the model-only heading used inside the composer menu.
func pickerModelLabel(c models.LLMConfig) string {
	if label := c.ModelLabel(); label != "" {
		return label
	}
	return c.Name
}

// PickerModel contains only public menu metadata. Never serialize an LLMConfig.
type PickerModel struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	DisplayName   string   `json:"displayName"`
	Model         string   `json:"model"`
	Provider      string   `json:"provider"`
	Connection    string   `json:"connection,omitempty"`
	Account       string   `json:"account,omitempty"`
	Hidden        bool     `json:"hidden,omitempty"`
	Levels        []string `json:"levels"`
	DefaultEffort string   `json:"defaultEffort,omitempty"`
	Fast          bool     `json:"fast,omitempty"`
	DefaultTier   string   `json:"defaultTier,omitempty"`
	GlobalDefault bool     `json:"globalDefault,omitempty"`
}

func PickerModels(agents []models.LLMConfig) []PickerModel {
	rows := make([]PickerModel, 0, len(agents))
	for _, a := range agents {
		rows = append(rows, PickerModel{
			ID: a.ID, Name: pickerModelName(a), DisplayName: pickerModelLabel(a), Model: a.Model,
			Provider: pickerProvider(a), Connection: a.ProviderConnectionID, Account: a.ProviderConnectionName,
			Hidden: a.ProviderConnectionID != "" && !a.DiscoveryVisible, GlobalDefault: a.IsDefault,
			Levels: models.ConversationEfforts(a), DefaultEffort: pickerDefaultEffort(a),
			Fast: a.SupportsFastMode(), DefaultTier: a.EffectiveServiceTier(),
		})
	}
	return rows
}
