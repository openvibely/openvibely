package service

import (
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestOpenAIDirectClientEnabled(t *testing.T) {
	if !openAIDirectClientEnabled(models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey}) {
		t.Fatal("expected api_key to enable direct client")
	}
	if !openAIDirectClientEnabled(models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth}) {
		t.Fatal("expected oauth to enable direct client")
	}
	if openAIDirectClientEnabled(models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: "unsupported"}) {
		t.Fatal("expected unsupported auth to disable direct client")
	}
}
