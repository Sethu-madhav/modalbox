package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	hubMetaTimeout   = 10 * time.Second
	hubActionTimeout = 90 * time.Second
	// The hub stops pausing when the request is given up, so this has to outlast
	// the snapshot it takes.
	hubPauseTimeout = types.PauseTimeout + time.Minute
	maxHubBodyBytes = 4 << 20 // 4 MiB
)

// Compile-time check that HTTPHubClient implements types.HubClient.
var _ types.HubClient = (*HTTPHubClient)(nil)

// HubError reports a non-2xx HTTP error returned by the modalbox hub API.
type HubError struct {
	StatusCode int
	APIError   types.APIError
}

func (e *HubError) Error() string {
	msg := strings.TrimSpace(e.APIError.Error)
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	return fmt.Sprintf("hub API error (%d): %s", e.StatusCode, msg)
}

// HTTPHubClient communicates with an always-on modalbox serve hub over HTTP.
type HTTPHubClient struct {
	baseURL      string
	token        string
	metaClient   *http.Client
	actionClient *http.Client
	pauseClient  *http.Client
}

// NewHubClient creates an HTTPHubClient targeting baseURL with an optional Bearer token.
func NewHubClient(baseURL, token string) *HTTPHubClient {
	return &HTTPHubClient{
		baseURL:      strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		token:        strings.TrimSpace(token),
		metaClient:   &http.Client{Timeout: hubMetaTimeout},
		actionClient: &http.Client{Timeout: hubActionTimeout},
		pauseClient:  &http.Client{Timeout: hubPauseTimeout},
	}
}

// Health calls GET /api/v1/health to verify hub reachability and health.
func (c *HTTPHubClient) Health(ctx context.Context) error {
	body, err := c.do(ctx, c.metaClient, http.MethodGet, "/api/v1/health")
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var resp types.HealthResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("decode hub health response: %w", err)
	}
	if resp.Status != "" && !strings.EqualFold(resp.Status, "ok") {
		return fmt.Errorf("hub unhealthy: status=%q", resp.Status)
	}
	return nil
}

// ListBoxes calls GET /api/v1/boxes to fetch all boxes known to the hub.
func (c *HTTPHubClient) ListBoxes(ctx context.Context) ([]*types.Box, error) {
	body, err := c.do(ctx, c.metaClient, http.MethodGet, "/api/v1/boxes")
	if err != nil {
		return nil, err
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return []*types.Box{}, nil
	}

	if trimmed[0] == '{' {
		var wrapper struct {
			Boxes []*types.Box `json:"boxes"`
		}
		if err := json.Unmarshal(trimmed, &wrapper); err != nil {
			return nil, fmt.Errorf("decode hub box list: %w", err)
		}
		if wrapper.Boxes == nil {
			return []*types.Box{}, nil
		}
		return wrapper.Boxes, nil
	}

	var boxes []*types.Box
	if err := json.Unmarshal(trimmed, &boxes); err != nil {
		return nil, fmt.Errorf("decode hub box list: %w", err)
	}
	if boxes == nil {
		return []*types.Box{}, nil
	}
	return boxes, nil
}

// GetBox calls GET /api/v1/boxes/{name}.
func (c *HTTPHubClient) GetBox(ctx context.Context, name string) (*types.Box, error) {
	path := fmt.Sprintf("/api/v1/boxes/%s", url.PathEscape(name))
	body, err := c.do(ctx, c.metaClient, http.MethodGet, path)
	if err != nil {
		return nil, err
	}
	var box types.Box
	if err := json.Unmarshal(body, &box); err != nil {
		return nil, fmt.Errorf("decode hub box %q: %w", name, err)
	}
	return &box, nil
}

// WakeBox calls POST /api/v1/boxes/{name}/wake.
func (c *HTTPHubClient) WakeBox(ctx context.Context, name string) (*types.Box, error) {
	path := fmt.Sprintf("/api/v1/boxes/%s/wake", url.PathEscape(name))
	body, err := c.do(ctx, c.actionClient, http.MethodPost, path)
	if err != nil {
		return nil, err
	}
	var box types.Box
	if err := json.Unmarshal(body, &box); err != nil {
		return nil, fmt.Errorf("decode hub wake response for %q: %w", name, err)
	}
	return &box, nil
}

// PauseBox calls POST /api/v1/boxes/{name}/pause.
func (c *HTTPHubClient) PauseBox(ctx context.Context, name string) (*types.Box, error) {
	path := fmt.Sprintf("/api/v1/boxes/%s/pause", url.PathEscape(name))
	body, err := c.do(ctx, c.pauseClient, http.MethodPost, path)
	if err != nil {
		return nil, err
	}
	var box types.Box
	if err := json.Unmarshal(body, &box); err != nil {
		return nil, fmt.Errorf("decode hub pause response for %q: %w", name, err)
	}
	return &box, nil
}

func (c *HTTPHubClient) do(ctx context.Context, client *http.Client, method, path string) ([]byte, error) {
	if c.baseURL == "" {
		return nil, fmt.Errorf("%w: hub base URL is empty", types.ErrInvalidConfig)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("build hub request %s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hub request %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHubBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read hub response %s %s: %w", method, path, err)
	}

	if resp.StatusCode == http.StatusNotFound {
		apiErr := parseHubAPIError(body, resp.StatusCode)
		if apiErr.Error != "" {
			return nil, fmt.Errorf("%w: %s", types.ErrBoxNotFound, apiErr.Error)
		}
		return nil, types.ErrBoxNotFound
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HubError{
			StatusCode: resp.StatusCode,
			APIError:   parseHubAPIError(body, resp.StatusCode),
		}
	}

	return body, nil
}

func parseHubAPIError(body []byte, statusCode int) types.APIError {
	var apiErr types.APIError
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &apiErr); err == nil && strings.TrimSpace(apiErr.Error) != "" {
			return apiErr
		}
		apiErr.Error = strings.TrimSpace(string(body))
		return apiErr
	}
	apiErr.Error = http.StatusText(statusCode)
	return apiErr
}
