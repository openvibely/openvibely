package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

var ErrRouteModelUnavailable = errors.New("configured model is unavailable")

// A hidden configuration can still run. Only an explicit provider retirement
// in the last successful discovery is conclusive.
func RouteModelRetired(cfg *models.LLMConfig) bool {
	return cfg.DiscoveryMetadata().Retired()
}

// RouteModel checks explicit selections against the local catalog. Keep lookup
// errors distinct from a confirmed missing model so delivery can retry them.
func RouteModel(ctx context.Context, repo persistence.LLMConfigStore, id string) (*models.LLMConfig, error) {
	cfg, _, err := lookupRouteModel(ctx, repo, id)
	return cfg, err
}

// CheckRouteModelForDelivery uses the same catalog snapshot for validation and
// alert deduplication, even if discovery refreshes during delivery.
func (s *AlertService) CheckRouteModelForDelivery(ctx context.Context, repo persistence.LLMConfigStore, project string, account models.ChannelAccess, source, modelID string) error {
	_, retirement, err := lookupRouteModel(ctx, repo, modelID)
	if s != nil && errors.Is(err, ErrRouteModelUnavailable) {
		s.reportUnavailableRouteModel(ctx, project, account, source, modelID, retirement)
	}
	return err
}

func lookupRouteModel(ctx context.Context, repo persistence.LLMConfigStore, id string) (*models.LLMConfig, string, error) {
	switch id {
	case "", models.TaskModelDefault, models.TaskModelAuto:
		return nil, "", nil
	}
	if repo == nil {
		return nil, "", errors.New("model catalog unavailable")
	}
	cfg, err := repo.GetRuntimeSummary(ctx, id, "")
	if err != nil {
		return nil, "", err
	}
	if cfg == nil {
		return nil, "", ErrRouteModelUnavailable
	}
	if meta := cfg.DiscoveryMetadata(); meta.Retired() {
		return nil, meta.RetirementID, ErrRouteModelUnavailable
	}
	return cfg, "", nil
}

// The alert store scopes keys to the project. Use the saved source and model
// without the account revision, which changes when any sibling rule is edited.
func (s *AlertService) reportUnavailableRouteModel(ctx context.Context, project string, account models.ChannelAccess, source, modelID, retirement string) {
	parts := []string{account.Provider, account.ID, source, modelID}
	if retirement != "" {
		parts = append(parts, retirement)
	}
	key := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	label := account.Provider
	if label != "" {
		label = strings.ToUpper(label[:1]) + label[1:]
	}
	if account.Name != "" {
		label += " · " + account.Name
	}
	if source != "" {
		label += " · " + source
	}
	a := &models.Alert{
		ProjectID: project, Type: models.AlertCustom, Severity: models.SeverityError,
		Source: account.Provider, Title: "Channel task creation failed",
		Message:        fmt.Sprintf("%s — The configured model is unavailable. Choose another model or Default in Channels → Routing. Rejected messages will not be replayed automatically.", label),
		IdempotencyKey: fmt.Sprintf("channel-model:%x", key),
	}
	if err := s.createOperationalAlert(persistence.WithServerMaintenance(ctx), a, account.Provider, "/alerts"); err != nil {
		applog.Infof("[channels] could not save model alert project=%s: %v", project, err)
	}
}
