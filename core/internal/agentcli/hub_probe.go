package agentcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ErrHubUnreachable is returned when a Hub URL cannot be reached or does not
// respond as an online MaesGate Hub during initial binding.
var ErrHubUnreachable = errors.New("agentcli: hub unreachable")

const defaultHubProbeTimeout = 4 * time.Second

// NormalizeHubURL validates and canonicalizes a user-provided Hub URL
// (including auto-prefixing http:// for bare host:port inputs).
func NormalizeHubURL(rawURL string) (string, error) {
	return normalizeHubURL(rawURL)
}

// ProbeHub verifies that rawURL points to a currently online MaesGate Hub by
// calling GET /api/v1/health and requiring HTTP 200 with JSON {"ok": true}.
// It returns the canonicalized Hub URL on success.
func ProbeHub(ctx context.Context, client *http.Client, rawURL string) (string, error) {
	normalized, err := normalizeHubURL(rawURL)
	if err != nil {
		return "", err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, defaultHubProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, normalized+"/api/v1/health", nil)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidHub, err)
	}
	req.Header.Set("Accept", "application/json")

	httpClient := client
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHubProbeTimeout}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: 无法连接 Hub（%s）：%v；请确认地址与端口正确且 Hub 处于在线状态", ErrHubUnreachable, normalized, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("%w: 读取 Hub 健康检查响应失败（%s）：%v", ErrHubUnreachable, normalized, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: 目标地址（%s）不是有效的在线 MaesGate Hub（/api/v1/health 返回 HTTP %d）", ErrHubUnreachable, normalized, resp.StatusCode)
	}
	var payload struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || !payload.OK {
		return "", fmt.Errorf("%w: 目标地址（%s）返回的健康检查内容不符合 MaesGate Hub 协议（需要 JSON ok=true）", ErrHubUnreachable, normalized)
	}
	return normalized, nil
}
