package clash

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxControllerResponse int64 = 8 * 1024 * 1024

// ControllerClient communicates with mihomo's private Unix domain socket API.
type ControllerClient struct {
	SocketPath string
	Timeout    time.Duration
	transport  *http.Transport
}

// NewControllerClient creates a ControllerClient targeting socketPath.
func NewControllerClient(socketPath string) *ControllerClient {
	return &ControllerClient{
		SocketPath: socketPath,
		Timeout:    5 * time.Second,
		transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socketPath)
			},
		},
	}
}

func controllerErrorMessage(text string, status int) string {
	var payload struct {
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(text), &payload) == nil && payload.Message != "" {
		return payload.Message
	}
	if status == http.StatusUnauthorized {
		return "Controller 校验失败"
	}
	if status == http.StatusNotFound {
		return "Controller 未找到该接口或对象"
	}
	trimmed := strings.TrimSpace(text)
	if len(trimmed) > 300 {
		trimmed = trimmed[:300]
	}
	if trimmed != "" {
		return trimmed
	}
	return fmt.Sprintf("Controller 返回 HTTP %d", status)
}

// Request executes an HTTP call against the mihomo Unix socket and decodes JSON into dst when non-nil.
func (c *ControllerClient) Request(ctx context.Context, method, reqPath string, body any, timeout time.Duration, dst any) error {
	if c.SocketPath == "" {
		return errors.New("缺少 Controller Socket 路径")
	}
	if method == "" {
		method = http.MethodGet
	}
	if timeout <= 0 {
		timeout = c.Timeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, "http://unix"+reqPath, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Transport: c.transport}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return errors.New("Controller 请求超时")
		}
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxControllerResponse+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxControllerResponse {
		return errors.New("Controller 响应过大")
	}
	if resp.StatusCode >= 400 {
		return fail(controllerErrorMessage(string(raw), resp.StatusCode), resp.StatusCode)
	}
	if dst == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func (c *ControllerClient) Version(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Request(ctx, http.MethodGet, "/version", nil, 2*time.Second, &out)
	return out, err
}

func (c *ControllerClient) Configs(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Request(ctx, http.MethodGet, "/configs", nil, 0, &out)
	return out, err
}

func (c *ControllerClient) PatchConfigs(ctx context.Context, body map[string]any) error {
	return c.Request(ctx, http.MethodPatch, "/configs", body, 0, nil)
}

func (c *ControllerClient) ReloadConfig(ctx context.Context, path string) error {
	return c.Request(ctx, http.MethodPut, "/configs?force=true", map[string]any{
		"path":    path,
		"payload": "",
	}, 20*time.Second, nil)
}

func (c *ControllerClient) Rules(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Request(ctx, http.MethodGet, "/rules", nil, 10*time.Second, &out)
	return out, err
}

func (c *ControllerClient) RuleProviders(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Request(ctx, http.MethodGet, "/providers/rules", nil, 3*time.Second, &out)
	return out, err
}

func (c *ControllerClient) Proxies(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Request(ctx, http.MethodGet, "/proxies", nil, 0, &out)
	return out, err
}

func (c *ControllerClient) ProxyProviders(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Request(ctx, http.MethodGet, "/providers/proxies", nil, 3*time.Second, &out)
	return out, err
}

func (c *ControllerClient) UpdateProxyProvider(ctx context.Context, name string) error {
	if name == "" {
		return fail("代理提供商名称无效", http.StatusBadRequest)
	}
	return c.Request(ctx, http.MethodPut, "/providers/proxies/"+url.PathEscape(name), nil, 60*time.Second, nil)
}

func (c *ControllerClient) Connections(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Request(ctx, http.MethodGet, "/connections", nil, 0, &out)
	return out, err
}

func (c *ControllerClient) Memory(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Request(ctx, http.MethodGet, "/memory", nil, 0, &out)
	return out, err
}

func (c *ControllerClient) SelectProxy(ctx context.Context, group, selection string) error {
	if group == "" || selection == "" {
		return fail("代理组名称或节点无效", http.StatusBadRequest)
	}
	return c.Request(ctx, http.MethodPut, "/proxies/"+url.PathEscape(group), map[string]string{"name": selection}, 0, nil)
}

func (c *ControllerClient) Delay(ctx context.Context, name, testURL string, timeoutMs int) (map[string]any, error) {
	if name == "" {
		return nil, fail("节点名称无效", http.StatusBadRequest)
	}
	if testURL == "" {
		testURL = defaultTestURL
	}
	if timeoutMs <= 0 {
		timeoutMs = 5000
	}
	p := fmt.Sprintf("/proxies/%s/delay?timeout=%d&url=%s", url.PathEscape(name), timeoutMs, url.QueryEscape(testURL))
	var out map[string]any
	err := c.Request(ctx, http.MethodGet, p, nil, time.Duration(timeoutMs+3000)*time.Millisecond, &out)
	return out, err
}

func (c *ControllerClient) GroupDelay(ctx context.Context, group, testURL string, timeoutMs int) (map[string]any, error) {
	if group == "" {
		return nil, fail("代理组名称无效", http.StatusBadRequest)
	}
	if testURL == "" {
		testURL = defaultTestURL
	}
	if timeoutMs <= 0 {
		timeoutMs = 5000
	}
	p := fmt.Sprintf("/group/%s/delay?timeout=%d&url=%s", url.PathEscape(group), timeoutMs, url.QueryEscape(testURL))
	var out map[string]any
	err := c.Request(ctx, http.MethodGet, p, nil, time.Duration(timeoutMs+8000)*time.Millisecond, &out)
	return out, err
}

func (c *ControllerClient) CloseConnection(ctx context.Context, id string) error {
	if id == "" {
		return fail("连接 ID 无效", http.StatusBadRequest)
	}
	return c.Request(ctx, http.MethodDelete, "/connections/"+url.PathEscape(id), nil, 0, nil)
}

func (c *ControllerClient) CloseAllConnections(ctx context.Context) error {
	return c.Request(ctx, http.MethodDelete, "/connections", nil, 0, nil)
}

// StreamLines opens a newline-delimited JSON streaming endpoint (/traffic or /logs) until ctx is canceled or EOF.
func (c *ControllerClient) StreamLines(ctx context.Context, reqPath string, onLine func(map[string]any)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix"+reqPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Transport: c.transport}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("Controller 流接口返回 HTTP %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var frame map[string]any
		if json.Unmarshal([]byte(line), &frame) == nil && onLine != nil {
			onLine(frame)
		}
	}
	return scanner.Err()
}
