package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestHTTPHubClientEndpointsAuthAndErrors(t *testing.T) {
	ctx := context.Background()
	const wantToken = "secret-hub-token"

	boxAPI := &types.Box{
		Name:          "api",
		SandboxID:     "sx-api",
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		EncryptedPort: 3773,
		TunnelURL:     "https://sx-api.modal.host",
		Status:        types.StatusRunning,
		CreatedAt:     time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC),
		LastActiveAt:  time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC),
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(types.APIError{Error: "unauthorized"})
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/health":
			_ = json.NewEncoder(w).Encode(types.HealthResponse{Status: "ok", Version: "1.0.0"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/boxes":
			_ = json.NewEncoder(w).Encode([]*types.Box{boxAPI})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/boxes/api":
			_ = json.NewEncoder(w).Encode(boxAPI)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/boxes/missing":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(types.APIError{Error: "box missing not found"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/boxes/api/wake":
			woken := *boxAPI
			woken.Status = types.StatusRunning
			_ = json.NewEncoder(w).Encode(&woken)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/boxes/api/pause":
			paused := *boxAPI
			paused.Status = types.StatusPaused
			_ = json.NewEncoder(w).Encode(&paused)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/boxes/broken/wake":
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(types.APIError{Error: "upstream modal timeout"})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(types.APIError{Error: "route not found"})
		}
	}))
	defer srv.Close()

	// Verify timeouts configured properly.
	client := NewHubClient(srv.URL+"/", wantToken)
	if client.metaClient.Timeout != 10*time.Second {
		t.Fatalf("metaClient.Timeout = %v, want 10s", client.metaClient.Timeout)
	}
	if client.actionClient.Timeout != 90*time.Second {
		t.Fatalf("actionClient.Timeout = %v, want 90s", client.actionClient.Timeout)
	}

	// Health
	if err := client.Health(ctx); err != nil {
		t.Fatalf("Health error = %v", err)
	}

	// ListBoxes
	boxes, err := client.ListBoxes(ctx)
	if err != nil {
		t.Fatalf("ListBoxes error = %v", err)
	}
	if len(boxes) != 1 || boxes[0].Name != "api" || boxes[0].SandboxID != "sx-api" {
		t.Fatalf("ListBoxes = %+v", boxes)
	}

	// GetBox
	got, err := client.GetBox(ctx, "api")
	if err != nil {
		t.Fatalf("GetBox(api) error = %v", err)
	}
	if got.Name != "api" || got.TunnelURL != boxAPI.TunnelURL {
		t.Fatalf("GetBox(api) = %+v", got)
	}

	// GetBox 404 -> types.ErrBoxNotFound
	if _, err := client.GetBox(ctx, "missing"); !errors.Is(err, types.ErrBoxNotFound) {
		t.Fatalf("GetBox(missing) error = %v, want %v", err, types.ErrBoxNotFound)
	}

	// WakeBox
	woken, err := client.WakeBox(ctx, "api")
	if err != nil || woken.Status != types.StatusRunning {
		t.Fatalf("WakeBox(api) = (%+v, %v)", woken, err)
	}

	// PauseBox
	paused, err := client.PauseBox(ctx, "api")
	if err != nil || paused.Status != types.StatusPaused {
		t.Fatalf("PauseBox(api) = (%+v, %v)", paused, err)
	}

	// Non-2xx -> parsed HubError containing types.APIError
	_, err = client.WakeBox(ctx, "broken")
	var hubErr *HubError
	if !errors.As(err, &hubErr) || hubErr.StatusCode != http.StatusBadGateway || hubErr.APIError.Error != "upstream modal timeout" {
		t.Fatalf("WakeBox(broken) error = %v, want HubError(502, upstream modal timeout)", err)
	}

	// Missing/wrong token -> 401 HubError
	unauthClient := NewHubClient(srv.URL, "")
	err = unauthClient.Health(ctx)
	if !errors.As(err, &hubErr) || hubErr.StatusCode != http.StatusUnauthorized || hubErr.APIError.Error != "unauthorized" {
		t.Fatalf("unauth Health error = %v, want HubError(401, unauthorized)", err)
	}
}
