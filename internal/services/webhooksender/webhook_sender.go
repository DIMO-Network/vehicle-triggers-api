package webhooksender

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/DIMO-Network/cloudevent"
	"github.com/DIMO-Network/server-garage/pkg/richerrors"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/controllers/webhook"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/db/models"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/safetransport"
)

const (
	// WebhookFailureCode is the code returned when a webhook caused an error
	WebhookFailureCode = -1

	// Default timeout for webhook requests
	defaultWebhookTimeout = 30 * time.Second
	// Maximum response body size to read for error logging
	maxResponseBodySize = 1024
	// maxDrainBytes bounds how much of a response body is read and thrown away
	// so the connection can be reused. A receiver that sends more than this
	// costs a new connection; that is cheaper than reading it all.
	maxDrainBytes = 64 << 10
)

// WebhookSender handles all webhook delivery operations
type WebhookSender struct {
	client *http.Client
}

// NewClient returns the HTTP client for webhook delivery: the default webhook
// timeout over policy's SSRF-guarded transport.
func NewClient(policy *safetransport.Policy) *http.Client {
	return policy.Client(defaultWebhookTimeout)
}

// NewWebhookSender creates a new WebhookSender. A nil client gets an
// SSRF-guarded client that blocks every internal address range. A non-nil
// client is used as is; production callers should build it with NewClient.
func NewWebhookSender(client *http.Client) *WebhookSender {
	if client == nil {
		client = NewClient(safetransport.Strict())
	}
	return &WebhookSender{
		client: client,
	}
}

// SendWebhook sends a webhook notification to the specified trigger
// Returns error for failures, nil for success
func (w *WebhookSender) SendWebhook(ctx context.Context, t *models.Trigger, payload *cloudevent.CloudEvent[webhook.WebhookPayload]) error {
	// Marshal payload
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal webhook payload: %w", err)
	}

	// Create request
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.TargetURI, bytes.NewBuffer(body))
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return richerrors.Error{
				Code: WebhookFailureCode,
				Err:  fmt.Errorf("invalid URL: %w", err),
			}
		}
		return fmt.Errorf("failed to create webhook request: %w", err)

	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "DIMO-Webhook/1.0")
	// TODO: Add webhook signature for security

	// Send request
	resp, err := w.client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			// Our context was canceled (e.g. consumer shutdown mid-send), so the
			// endpoint is not at fault; don't count this toward the trigger's
			// failure threshold. Client timeouts leave ctx.Err() nil and still count.
			return fmt.Errorf("webhook request canceled: %w", err)
		}
		return richerrors.Error{
			Code: WebhookFailureCode,
			Err:  fmt.Errorf("failed to POST to webhook: %w", err),
		}
	}
	defer drainAndClose(resp.Body)

	// Only 2xx is a delivery. Redirects are not followed, so a 3xx (like
	// 1xx or 4xx/5xx) means the payload did not arrive.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Read response body for error details (limited size for security)
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
		return richerrors.Error{
			Code: WebhookFailureCode,
			Err:  fmt.Errorf("webhook returned status code %d: %s", resp.StatusCode, string(respBody)),
		}
	}

	return nil
}

// drainAndClose reads what is left of body, up to maxDrainBytes, then closes
// it. The transport returns a connection to the idle pool only when its body
// was read to EOF; closing it unread discards the connection, so the next
// delivery to that receiver dials and handshakes again.
func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxDrainBytes))
	_ = body.Close()
}
