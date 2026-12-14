package webhook

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/DIMO-Network/cloudevent"
	"github.com/DIMO-Network/server-garage/pkg/richerrors"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/db/models"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/safetransport"
	"github.com/DIMO-Network/vehicle-triggers-api/internal/services/triggersrepo"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// ownershipTestApp wires every webhook route the way app.go does, backed by
// strict mocks: any repository, identity or token-exchange call that a test
// does not expect fails the test.
type ownershipTestApp struct {
	app               *fiber.App
	repo              *MockRepository
	cache             *MockWebhookCache
	identity          *MockIdentityClient
	tokenExchange     *MockTokenExchangeClient
	verificationProbe *atomic.Int32
	verificationURL   string
}

func newOwnershipTestApp(t *testing.T, caller common.Address) *ownershipTestApp {
	t.Helper()
	ctrl := gomock.NewController(t)
	repo := NewMockRepository(ctrl)
	cache := NewMockWebhookCache(ctrl)
	identity := NewMockIdentityClient(ctrl)
	tokenExchange := NewMockTokenExchangeClient(ctrl)

	policy, err := safetransport.NewPolicy([]string{"127.0.0.0/8"}, safetransport.WithResolver(testDNS))
	require.NoError(t, err)
	webhookController, err := NewWebhookController(repo, cache, 0, policy)
	require.NoError(t, err)
	subController := NewVehicleSubscriptionController(repo, identity, tokenExchange, cache)

	var probes atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		probes.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "test-token")
	}))
	t.Cleanup(server.Close)

	app := newApp()
	app.Use(tokenInjector(caller))
	app.Get("/v1/webhooks", webhookController.ListWebhooks)
	app.Get("/v1/webhooks/:webhookId", subController.ListVehiclesForWebhook)
	app.Put("/v1/webhooks/:webhookId", webhookController.UpdateWebhook)
	app.Delete("/v1/webhooks/:webhookId", webhookController.DeleteWebhook)
	app.Post("/v1/webhooks/:webhookId/rotate-secret", webhookController.RotateSigningSecret)
	app.Post("/v1/webhooks/:webhookId/subscribe/list", subController.SubscribeVehiclesFromList)
	app.Post("/v1/webhooks/:webhookId/subscribe/all", subController.SubscribeAllVehiclesToWebhook)
	app.Post("/v1/webhooks/:webhookId/subscribe/:assetDID", subController.AssignVehicleToWebhook)
	app.Delete("/v1/webhooks/:webhookId/unsubscribe/list", subController.UnsubscribeVehiclesFromList)
	app.Delete("/v1/webhooks/:webhookId/unsubscribe/all", subController.UnsubscribeAllVehiclesFromWebhook)
	app.Delete("/v1/webhooks/:webhookId/unsubscribe/:assetDID", subController.RemoveVehicleFromWebhook)
	app.Get("/v1/webhooks/vehicles/:assetDID", subController.ListSubscriptions)

	return &ownershipTestApp{
		app:               app,
		repo:              repo,
		cache:             cache,
		identity:          identity,
		tokenExchange:     tokenExchange,
		verificationProbe: &probes,
		verificationURL:   server.URL + "/attacker-chosen",
	}
}

// webhookIDEndpoint is an endpoint that acts on a webhook named in the path.
type webhookIDEndpoint struct {
	name   string
	method string
	path   func(webhookID string) string
	body   func(a *ownershipTestApp) any
}

func webhookIDEndpoints(assetDID cloudevent.ERC721DID) []webhookIDEndpoint {
	listBody := func(*ownershipTestApp) any {
		return VehicleListRequest{AssetDIDs: []cloudevent.ERC721DID{assetDID}}
	}
	return []webhookIDEndpoint{
		{
			name:   "GET webhook vehicles",
			method: http.MethodGet,
			path:   func(id string) string { return "/v1/webhooks/" + id },
		},
		{
			name:   "PUT webhook (non-URL change)",
			method: http.MethodPut,
			path:   func(id string) string { return "/v1/webhooks/" + id },
			body:   func(*ownershipTestApp) any { return UpdateWebhookRequest{Status: ref("disabled")} },
		},
		{
			name:   "PUT webhook (URL change with token)",
			method: http.MethodPut,
			path:   func(id string) string { return "/v1/webhooks/" + id },
			body: func(a *ownershipTestApp) any {
				return UpdateWebhookRequest{TargetURL: &a.verificationURL, VerificationToken: ref("test-token")}
			},
		},
		{
			name:   "DELETE webhook",
			method: http.MethodDelete,
			path:   func(id string) string { return "/v1/webhooks/" + id },
		},
		{
			name:   "POST subscribe vehicle",
			method: http.MethodPost,
			path:   func(id string) string { return "/v1/webhooks/" + id + "/subscribe/" + assetDID.String() },
		},
		{
			name:   "POST subscribe list",
			method: http.MethodPost,
			path:   func(id string) string { return "/v1/webhooks/" + id + "/subscribe/list" },
			body:   listBody,
		},
		{
			name:   "POST subscribe all",
			method: http.MethodPost,
			path:   func(id string) string { return "/v1/webhooks/" + id + "/subscribe/all" },
		},
		{
			name:   "DELETE unsubscribe vehicle",
			method: http.MethodDelete,
			path:   func(id string) string { return "/v1/webhooks/" + id + "/unsubscribe/" + assetDID.String() },
		},
		{
			name:   "DELETE unsubscribe list",
			method: http.MethodDelete,
			path:   func(id string) string { return "/v1/webhooks/" + id + "/unsubscribe/list" },
			body:   listBody,
		},
		{
			name:   "DELETE unsubscribe all",
			method: http.MethodDelete,
			path:   func(id string) string { return "/v1/webhooks/" + id + "/unsubscribe/all" },
		},
	}
}

func doOwnershipRequest(t *testing.T, a *ownershipTestApp, ep webhookIDEndpoint, webhookID string) (int, string) {
	t.Helper()
	var reqBody io.Reader
	if ep.body != nil {
		b, err := json.Marshal(ep.body(a))
		require.NoError(t, err)
		reqBody = bytes.NewReader(b)
	}
	req := httptest.NewRequest(ep.method, ep.path(webhookID), reqBody)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.app.Test(req, 15_000)
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck // fine for tests
	respBody, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(respBody)
}

// TestWebhookIDEndpoints_CrossLicense checks that every endpoint taking a
// webhook ID loads the webhook scoped to the caller's developer license
// before doing anything else, and answers 404 for a webhook it does not own:
// no subscription, permission, identity, delete, update or verification
// call may happen.
func TestWebhookIDEndpoints_CrossLicense(t *testing.T) {
	t.Parallel()

	caller := common.HexToAddress("0x00000000000000000000000000000000000ca11e")
	owner := common.HexToAddress("0x000000000000000000000000000000000000beef")
	assetDID := cloudevent.ERC721DID{
		ChainID:         137,
		ContractAddress: common.HexToAddress("0xbA5738a18d83D41847dfFbDC6101d37C69c9B0cF"),
		TokenID:         big.NewInt(12345),
	}

	// How the repository answers a scoped lookup for someone else's webhook.
	lookups := []struct {
		name   string
		result func(webhookID string) (*models.Trigger, error)
	}{
		{
			// What the real repository does: the license is part of the query.
			name: "scoped lookup finds nothing",
			result: func(string) (*models.Trigger, error) {
				return nil, richerrors.Error{ExternalMsg: "Webhook not found", Err: sql.ErrNoRows, Code: http.StatusNotFound}
			},
		},
		{
			// Defense in depth: even if a lookup returned another license's
			// webhook, the handler must still refuse it.
			name: "lookup returns another license's webhook",
			result: func(id string) (*models.Trigger, error) {
				return &models.Trigger{
					ID:                      id,
					DeveloperLicenseAddress: owner.Bytes(),
					Service:                 triggersrepo.ServiceSignal,
					MetricName:              "vss.speed",
					Condition:               "valueNumber > 55",
					TargetURI:               "https://example.com/owner-hook",
					Status:                  "enabled",
				}, nil
			},
		},
	}

	for _, lookup := range lookups {
		for _, ep := range webhookIDEndpoints(assetDID) {
			t.Run(lookup.name+"/"+ep.name, func(t *testing.T) {
				t.Parallel()
				a := newOwnershipTestApp(t, caller)
				webhookID := uuid.New().String()

				a.repo.EXPECT().
					GetTriggerByIDAndDeveloperLicense(gomock.Any(), webhookID, caller).
					DoAndReturn(func(_ any, id string, _ common.Address) (*models.Trigger, error) {
						return lookup.result(id)
					}).
					Times(1)
				// No other mock call is expected: gomock fails the test on any.

				status, body := doOwnershipRequest(t, a, ep, webhookID)
				assert.Equal(t, http.StatusNotFound, status, body)
				assert.Contains(t, body, "Webhook not found")
				assert.NotContains(t, body, owner.Hex())
				assert.NotContains(t, body, "owner-hook")
				assert.Zero(t, a.verificationProbe.Load(), "no verification request may be sent for a webhook the caller does not own")
			})
		}
	}
}

// TestRotateSigningSecret_CrossLicense checks that rotating the signing
// secret of a webhook owned by another license is refused with 404 and no
// secret is returned. The rotation itself is scoped in the repository.
func TestRotateSigningSecret_CrossLicense(t *testing.T) {
	t.Parallel()

	caller := common.HexToAddress("0x00000000000000000000000000000000000ca11e")
	a := newOwnershipTestApp(t, caller)
	webhookID := uuid.New().String()
	a.repo.EXPECT().
		RotateSigningSecret(gomock.Any(), webhookID, caller).
		Return("", richerrors.Error{ExternalMsg: "Webhook not found", Err: sql.ErrNoRows, Code: http.StatusNotFound}).
		Times(1)

	status, body := doOwnershipRequest(t, a, webhookIDEndpoint{
		method: http.MethodPost,
		path:   func(id string) string { return "/v1/webhooks/" + id + "/rotate-secret" },
	}, webhookID)
	assert.Equal(t, http.StatusNotFound, status, body)
	assert.NotContains(t, body, "signingSecret")
}

// TestWebhookIDEndpoints_InvalidID checks that a malformed webhook ID is
// rejected before any lookup.
func TestWebhookIDEndpoints_InvalidID(t *testing.T) {
	t.Parallel()

	caller := common.HexToAddress("0x00000000000000000000000000000000000ca11e")
	assetDID := cloudevent.ERC721DID{
		ChainID:         137,
		ContractAddress: common.HexToAddress("0xbA5738a18d83D41847dfFbDC6101d37C69c9B0cF"),
		TokenID:         big.NewInt(12345),
	}
	for _, ep := range webhookIDEndpoints(assetDID) {
		t.Run(ep.name, func(t *testing.T) {
			t.Parallel()
			a := newOwnershipTestApp(t, caller)
			status, body := doOwnershipRequest(t, a, ep, "not-a-uuid")
			assert.Equal(t, http.StatusBadRequest, status, body)
		})
	}
}

// TestListEndpoints_ScopedToCaller checks that the list endpoints, which take
// no webhook ID, query by the caller's developer license only.
func TestListEndpoints_ScopedToCaller(t *testing.T) {
	t.Parallel()

	caller := common.HexToAddress("0x00000000000000000000000000000000000ca11e")
	assetDID := cloudevent.ERC721DID{
		ChainID:         137,
		ContractAddress: common.HexToAddress("0xbA5738a18d83D41847dfFbDC6101d37C69c9B0cF"),
		TokenID:         big.NewInt(12345),
	}

	t.Run("GET webhooks", func(t *testing.T) {
		t.Parallel()
		a := newOwnershipTestApp(t, caller)
		a.repo.EXPECT().GetTriggersByDeveloperLicense(gomock.Any(), caller).Return([]*models.Trigger{}, nil).Times(1)
		status, body := doOwnershipRequest(t, a, webhookIDEndpoint{
			method: http.MethodGet,
			path:   func(string) string { return "/v1/webhooks" },
		}, "")
		assert.Equal(t, http.StatusOK, status, body)
	})

	t.Run("GET vehicle subscriptions", func(t *testing.T) {
		t.Parallel()
		a := newOwnershipTestApp(t, caller)
		a.repo.EXPECT().
			GetVehicleSubscriptionsByVehicleAndDeveloperLicense(gomock.Any(), assetDID, caller).
			Return([]*models.VehicleSubscription{}, nil).
			Times(1)
		status, body := doOwnershipRequest(t, a, webhookIDEndpoint{
			method: http.MethodGet,
			path:   func(string) string { return "/v1/webhooks/vehicles/" + assetDID.String() },
		}, "")
		assert.Equal(t, http.StatusOK, status, body)
	})
}
