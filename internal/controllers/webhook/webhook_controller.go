package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/DIMO-Network/cloudevent"
	"github.com/DIMO-Network/server-garage/pkg/richerrors"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/auth"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/db/models"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/safetransport"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/services/triggersrepo"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/signals"
	"github.com/aarondl/null/v8"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gofiber/fiber/v2"
)

type Repository interface {
	CreateTrigger(ctx context.Context, req triggersrepo.CreateTriggerRequest) (*models.Trigger, error)
	GetTriggersByDeveloperLicense(ctx context.Context, developerLicense common.Address) ([]*models.Trigger, error)
	GetTriggerByIDAndDeveloperLicense(ctx context.Context, triggerID string, developerLicense common.Address) (*models.Trigger, error)
	UpdateTrigger(ctx context.Context, trigger *models.Trigger) error
	DeleteTrigger(ctx context.Context, triggerID string, developerLicense common.Address) error
	// SetTriggerUpdatedBySigner records the signer changing a trigger's target URL, condition
	// or vehicles; the zero address is a no-op.
	SetTriggerUpdatedBySigner(ctx context.Context, triggerID string, signer common.Address) error

	// subscriptions
	CreateVehicleSubscription(ctx context.Context, assetDID cloudevent.ERC721DID, triggerID string) (*models.VehicleSubscription, error)
	GetVehicleSubscriptionsByTriggerID(ctx context.Context, triggerID string) ([]*models.VehicleSubscription, error)
	GetVehicleSubscriptionsByVehicleAndDeveloperLicense(ctx context.Context, assetDID cloudevent.ERC721DID, developerLicense common.Address) ([]*models.VehicleSubscription, error)
	DeleteVehicleSubscription(ctx context.Context, triggerID string, assetDID cloudevent.ERC721DID) (int64, error)
	DeleteAllVehicleSubscriptionsForTrigger(ctx context.Context, triggerID string) (int64, error)
}

type WebhookCache interface {
	ScheduleRefresh(ctx context.Context)
}

// WebhookController is the controller for creating and managing webhooks.
type WebhookController struct {
	repo         Repository
	signalDefs   []signals.SignalDefinition
	cache        WebhookCache
	urlPolicy    *safetransport.Policy
	verifyClient *http.Client
}

// NewWebhookController creates a new WebhookController. urlPolicy decides
// which target URLs may be registered and guards the verification request.
func NewWebhookController(repo Repository, cache WebhookCache, urlPolicy *safetransport.Policy) (*WebhookController, error) {
	if urlPolicy == nil {
		return nil, errors.New("url policy is required")
	}
	return &WebhookController{
		repo:         repo,
		signalDefs:   signals.GetAllSignalDefinitions(),
		cache:        cache,
		urlPolicy:    urlPolicy,
		verifyClient: urlPolicy.Client(verificationTimeout),
	}, nil
}

// RegisterWebhook godoc
// @Summary      Register a new webhook
// @Description  Registers a new webhook with the specified configuration. The target URI is validated to ensure it is a valid URL, responds with 200 within a timeout, and returns a verification token.
// @Tags         Webhooks
// @Accept       json
// @Produce      json
// @Param        request  body      RegisterWebhookRequest     true  "Webhook configuration"
// @Success      201      {object}  RegisterWebhookResponse    "Webhook registered successfully"
// @Failure      400      "Invalid request payload or target URI"
// @Failure      500      "Internal server error"
// @Security     BearerAuth
// @Router       /v1/webhooks [post]
func (w *WebhookController) RegisterWebhook(c *fiber.Ctx) error {
	var payload RegisterWebhookRequest
	if err := c.BodyParser(&payload); err != nil {
		return richerrors.Error{
			ExternalMsg: "Invalid request payload",
			Err:         err,
			Code:        fiber.StatusBadRequest,
		}
	}

	if err := w.validateTargetURL(c.Context(), payload.TargetURL); err != nil {
		return err
	}

	if err := validateServiceAndMetricNameAndCondition(payload.Service, payload.MetricName, payload.Condition); err != nil {
		return err
	}

	if err := validateCoolDownPeriod(payload.CoolDownPeriod); err != nil {
		return err
	}

	if err := validateStatus(payload.Status); err != nil {
		return err
	}

	if err := w.verifyWebhookURL(c.Context(), payload.TargetURL, payload.VerificationToken); err != nil {
		return err
	}

	token, err := auth.GetDexJWT(c)
	if err != nil {
		return err
	}

	req := triggersrepo.CreateTriggerRequest{
		Service:                 payload.Service,
		MetricName:              payload.MetricName,
		Condition:               payload.Condition,
		TargetURI:               payload.TargetURL,
		Status:                  payload.Status,
		Description:             payload.Description,
		CooldownPeriod:          payload.CoolDownPeriod,
		DeveloperLicenseAddress: token.EthereumAddress,
		DisplayName:             payload.DisplayName,
		CreatedBySigner:         token.SignerAddress,
	}

	trigger, err := w.repo.CreateTrigger(c.Context(), req)
	if err != nil {
		return richerrors.Error{
			ExternalMsg: "Failed to add webhook",
			Err:         err,
			Code:        fiber.StatusInternalServerError,
		}
	}

	return c.Status(fiber.StatusCreated).JSON(RegisterWebhookResponse{ID: trigger.ID, Message: "Webhook registered successfully"})
}

// ListWebhooks godoc
// @Summary      List all webhooks
// @Description  Retrieves all registered webhooks for the developer.
// @Tags         Webhooks
// @Produce      json
// @Success      200  {array}  WebhookView  "List of webhooks"
// @Failure      401  "Unauthorized"
// @Failure      500  "Internal server error"
// @Security     BearerAuth
// @Router       /v1/webhooks [get]
func (w *WebhookController) ListWebhooks(c *fiber.Ctx) error {
	devLicense, err := getDevLicense(c)
	if err != nil {
		return err
	}

	triggers, err := w.repo.GetTriggersByDeveloperLicense(c.Context(), devLicense)
	if err != nil {
		return fmt.Errorf("failed to retrieve webhooks: %w", err)
	}

	out := make([]WebhookView, 0, len(triggers))
	for _, t := range triggers {
		desc := ""
		if t.Description.Valid {
			desc = t.Description.String
		}
		createdBy, updatedBy := "", ""
		if t.CreatedBySigner.Valid {
			createdBy = common.HexToAddress(t.CreatedBySigner.String).Hex()
		}
		if t.UpdatedBySigner.Valid {
			updatedBy = common.HexToAddress(t.UpdatedBySigner.String).Hex()
		}
		out = append(out, WebhookView{
			ID:              t.ID,
			Service:         t.Service,
			MetricName:      t.MetricName,
			Condition:       t.Condition,
			TargetURL:       t.TargetURI,
			CoolDownPeriod:  t.CooldownPeriod,
			Status:          t.Status,
			Description:     desc,
			CreatedAt:       t.CreatedAt,
			UpdatedAt:       t.UpdatedAt,
			FailureCount:    t.FailureCount,
			DisplayName:     t.DisplayName,
			CreatedBySigner: createdBy,
			UpdatedBySigner: updatedBy,
		})
	}
	return c.JSON(out)
}

// UpdateWebhook godoc
// @Summary      Update a webhook
// @Description  Updates the configuration of a webhook by its ID. Only the fields provided are changed. The failure count is reset to 0 when updating a webhook.
// @Description  Changing targetURL requires verificationToken: the new URL is verified exactly as during registration (a POST that must return 200 with the token as the body) before the change is saved. Sending the current targetURL unchanged needs no token.
// @Tags         Webhooks
// @Accept       json
// @Produce      json
// @Param        webhookId       path      string  true  "Webhook ID"
// @Param        request  body      UpdateWebhookRequest   true  "Webhook configuration"
// @Success      200      {object}  UpdateWebhookResponse  "Webhook updated successfully"
// @Failure      400      "Invalid request payload or target URL, missing verificationToken for a targetURL change, or failed verification"
// @Failure      404      "Webhook not found"
// @Failure      500      "Internal server error"
// @Security     BearerAuth
// @Router       /v1/webhooks/{webhookId} [put]
func (w *WebhookController) UpdateWebhook(c *fiber.Ctx) error {
	webhookID, err := getWebhookID(c)
	if err != nil {
		return err
	}
	devLicense, err := getDevLicense(c)
	if err != nil {
		return err
	}

	event, err := ownerCheck(c.Context(), w.repo, webhookID, devLicense)
	if err != nil {
		return err
	}

	var payload UpdateWebhookRequest
	if err := c.BodyParser(&payload); err != nil {
		return richerrors.Error{
			ExternalMsg: "Invalid request payload: " + err.Error(),
			Err:         err,
			Code:        fiber.StatusBadRequest,
		}
	}

	targetURLChanged := payload.TargetURL != nil && *payload.TargetURL != event.TargetURI
	changesDelivery := targetURLChanged
	if payload.TargetURL != nil {
		if err := w.validateTargetURL(c.Context(), *payload.TargetURL); err != nil {
			return err
		}
	}
	if targetURLChanged && (payload.VerificationToken == nil || *payload.VerificationToken == "") {
		return richerrors.Error{
			ExternalMsg: errMsgVerificationTokenRequired,
			Code:        fiber.StatusBadRequest,
		}
	}
	if payload.Status != nil {
		if err := validateStatus(*payload.Status); err != nil {
			return err
		}
		event.Status = *payload.Status
	}
	if payload.Condition != nil {
		if err := validateServiceAndMetricNameAndCondition(event.Service, event.MetricName, *payload.Condition); err != nil {
			return err
		}
		event.Condition = *payload.Condition
		changesDelivery = true
	}
	if payload.CoolDownPeriod != nil {
		if err := validateCoolDownPeriod(*payload.CoolDownPeriod); err != nil {
			return err
		}
		event.CooldownPeriod = *payload.CoolDownPeriod
	}
	if payload.Description != nil {
		event.Description = null.StringFrom(*payload.Description)
	}
	if payload.DisplayName != nil {
		event.DisplayName = *payload.DisplayName
	}
	if targetURLChanged {
		// Prove ownership of the new endpoint, as registration does, before
		// any delivery can go to it. Runs last so a request that fails other
		// validation never triggers an outbound call.
		if err := w.verifyWebhookURL(c.Context(), *payload.TargetURL, *payload.VerificationToken); err != nil {
			return err
		}
		event.TargetURI = *payload.TargetURL
	}
	// Always reset failure count to 0 when updating a webhook
	event.FailureCount = 0

	if changesDelivery {
		if err := markChanged(c, w.repo, event.ID); err != nil {
			return err
		}
	}

	if err := w.repo.UpdateTrigger(c.Context(), event); err != nil {
		return fmt.Errorf("failed to update webhook: %w", err)
	}

	w.cache.ScheduleRefresh(c.Context())

	return c.Status(fiber.StatusOK).JSON(UpdateWebhookResponse{ID: event.ID, Message: "Webhook updated successfully"})
}

// DeleteWebhook godoc
// @Summary      Delete a webhook
// @Description  Deletes a webhook by its ID.
// @Tags         Webhooks
// @Produce      json
// @Param        webhookId  path  string  true  "Webhook ID"
// @Success      200  {object}  GenericResponse  "Webhook deleted successfully"
// @Failure      404  "Webhook not found"
// @Failure      500  "Internal server error"
// @Security     BearerAuth
// @Router       /v1/webhooks/{webhookId} [delete]
func (w *WebhookController) DeleteWebhook(c *fiber.Ctx) error {
	webhookID, err := getWebhookID(c)
	if err != nil {
		return err
	}
	devLicense, err := getDevLicense(c)
	if err != nil {
		return err
	}

	_, err = ownerCheck(c.Context(), w.repo, webhookID, devLicense)
	if err != nil {
		return err
	}

	if err := w.repo.DeleteTrigger(c.Context(), webhookID, devLicense); err != nil {
		return fmt.Errorf("failed to delete webhook: %w", err)
	}
	w.cache.ScheduleRefresh(c.Context())

	return c.Status(fiber.StatusOK).JSON(GenericResponse{Message: "Webhook deleted successfully"})
}

// GetSignalNames godoc
// @Summary      Get signal names
// @Description  Fetches the list of signal names available for the data field.
// @Tags         Webhooks
// @Produce      json
// @Success      200  {array}  signals.SignalDefinition  "List of signal names"
// @Failure      500  "Internal server error"
// @Security     BearerAuth
// @Router       /v1/webhooks/signals [get]
func (w *WebhookController) GetSignalNames(c *fiber.Ctx) error {
	return c.JSON(w.signalDefs)
}
