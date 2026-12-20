package webhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/DIMO-Network/server-garage/pkg/richerrors"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/celcondition"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/safetransport"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/services/triggersrepo"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/signals"
	"github.com/gofiber/fiber/v2"
)

const (
	verificationTimeout = 10 * time.Second
	hostLookupTimeout   = 5 * time.Second
	// maxVerificationBodySize caps how much of the verification response is read.
	maxVerificationBodySize = 4096
)

// verifyWebhookURL verifies that the target URL is valid and returns the verification token.
// It sends a POST request to the target URL with a dummy payload and verifies that the response contains the expected verification token.
// The request goes through the SSRF-guarded client, so internal addresses are refused at dial time.
func (w *WebhookController) verifyWebhookURL(ctx context.Context, targetURL string, verificationToken string) error {
	ctx, cancel := context.WithTimeout(ctx, verificationTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewBuffer([]byte(`{"verification": "test"}`)))
	if err != nil {
		return richerrors.Error{
			ExternalMsg: "Failed to verify webhook URL",
			Err:         fmt.Errorf("failed to create verification request: %w", err),
			Code:        fiber.StatusInternalServerError,
		}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.verifyClient.Do(req)
	if err != nil {
		if errors.Is(err, safetransport.ErrBlockedAddress) {
			return richerrors.Error{
				ExternalMsg: errMsgTargetNotAllowed,
				Err:         fmt.Errorf("verification request refused: %w", err),
				Code:        fiber.StatusBadRequest,
			}
		}
		return richerrors.Error{
			ExternalMsg: "Failed to call target URL",
			Err:         fmt.Errorf("failed to call target URL: %w", err),
			Code:        fiber.StatusBadRequest,
		}
	}
	defer func() {
		// Read to EOF so the connection goes back to the pool.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxVerificationBodySize))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return richerrors.Error{
			ExternalMsg: fmt.Sprintf("Target URL did not return status 200 (got %d)", resp.StatusCode),
			Code:        fiber.StatusBadRequest,
		}
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxVerificationBodySize))
	if err != nil {
		return richerrors.Error{
			ExternalMsg: "Failed to read response from target URL",
			Err:         fmt.Errorf("failed to read response from target URL: %w", err),
			Code:        fiber.StatusInternalServerError,
		}
	}

	// Never echo the response body back: the target is chosen by the caller,
	// so its body is the caller's window into whatever the URL reaches.
	responseToken := strings.TrimSpace(string(bodyBytes))
	if responseToken != verificationToken {
		return richerrors.Error{
			ExternalMsg: "verification token mismatch: the target URL's response body must be exactly the verificationToken",
			Err:         fmt.Errorf("verification token mismatch (response body %d bytes)", len(bodyBytes)),
			Code:        fiber.StatusBadRequest,
		}
	}

	return nil
}

const errMsgVerificationTokenRequired = "verificationToken is required when changing targetURL: the new URL must be verified the same way as during registration"

// errMsgTargetNotAllowed is the one message a caller gets for any host that fails
// the address check, whether it doesn't resolve or resolves to an address that
// isn't public. The specific reason (and any address) goes to the server log only.
const errMsgTargetNotAllowed = "Webhook URL is not allowed: the host must resolve to a public internet address"

// validateTargetURL checks that targetURL is an absolute https URL without
// credentials whose host resolves only to public addresses. The host check is
// for early, clear errors; the dial-time guard in safetransport is what
// actually enforces it (DNS answers can change after registration).
func (w *WebhookController) validateTargetURL(ctx context.Context, targetURL string) error {
	parsedURL, err := url.ParseRequestURI(targetURL)
	if err != nil {
		return richerrors.Error{
			ExternalMsg: "Invalid webhook URL",
			Err:         err,
			Code:        fiber.StatusBadRequest,
		}
	}
	if parsedURL.Scheme != "https" {
		return richerrors.Error{
			ExternalMsg: "Webhook URL must be HTTPS",
			Code:        fiber.StatusBadRequest,
		}
	}
	if parsedURL.User != nil {
		return richerrors.Error{
			ExternalMsg: "Webhook URL must not contain credentials (user:password@)",
			Code:        fiber.StatusBadRequest,
		}
	}
	host := parsedURL.Hostname()
	if host == "" {
		return richerrors.Error{
			ExternalMsg: "Webhook URL must include a host",
			Code:        fiber.StatusBadRequest,
		}
	}

	ctx, cancel := context.WithTimeout(ctx, hostLookupTimeout)
	defer cancel()
	if err := w.urlPolicy.CheckHost(ctx, host); err != nil {
		return richerrors.Error{
			ExternalMsg: errMsgTargetNotAllowed,
			Err:         fmt.Errorf("webhook host %q refused: %w", host, err),
			Code:        fiber.StatusBadRequest,
		}
	}

	return nil
}

func validateServiceAndMetricNameAndCondition(serviceName string, metricName string, condition string) error {
	switch {
	case triggersrepo.IsSignalService(serviceName):
		valueType := signals.GetSignalDefinitionOrDefault(signals.BareSignalName(metricName), signals.NumberType).ValueType
		return validateCondition(serviceName, condition, valueType)
	case triggersrepo.IsEventService(serviceName):
		return validateCondition(serviceName, condition, "")
	default:
		return richerrors.Error{
			ExternalMsg: fmt.Sprintf("Invalid service: %s", serviceName),
			Code:        fiber.StatusBadRequest,
		}
	}
}

// MaxConditionLength caps a condition's size in bytes. Real conditions are a few dozen characters.
const MaxConditionLength = 1024

func validateCondition(serviceName, condition, valueType string) error {
	if len(condition) > MaxConditionLength {
		return richerrors.Error{
			ExternalMsg: fmt.Sprintf("invalid CEL condition: longer than %d characters", MaxConditionLength),
			Code:        fiber.StatusBadRequest,
		}
	}
	_, err := celcondition.PrepareCondition(serviceName, condition, valueType)
	if err != nil {
		err := fmt.Errorf("invalid CEL condition: %w", err)
		return richerrors.Error{
			ExternalMsg: err.Error(),
			Err:         err,
			Code:        fiber.StatusBadRequest,
		}
	}
	return nil
}

func validateCoolDownPeriod(coolDownPeriod int) error {
	if coolDownPeriod < 0 {
		return richerrors.Error{
			ExternalMsg: "Cool down period must be greater than or equal to 0",
			Code:        fiber.StatusBadRequest,
		}
	}
	return nil
}

// validateStatus validates the status of the webhook.
// It must be either "enabled" or "disabled".
func validateStatus(status string) error {
	if status != "enabled" && status != "disabled" {
		return richerrors.Error{
			ExternalMsg: fmt.Sprintf("Invalid status, must be 'enabled' or 'disabled', got '%s'", status),
			Code:        fiber.StatusBadRequest,
		}
	}
	return nil
}
