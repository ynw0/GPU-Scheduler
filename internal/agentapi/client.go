package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gpu-scheduler/internal/domain"
	"gpu-scheduler/internal/executor"
)

type Client struct {
	httpClient *http.Client
	longClient *http.Client
}

func NewClient(socketPath string) *Client {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		httpClient: &http.Client{Transport: transport, Timeout: 5 * time.Second},
		longClient: &http.Client{Transport: transport, Timeout: 10 * time.Minute},
	}
}

func (c *Client) Images(ctx context.Context) ([]domain.ImageInfo, error) {
	var result []domain.ImageInfo
	if err := c.getJSON(ctx, "/internal/v1/images", &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (c *Client) Claims(ctx context.Context) ([]domain.ContainerClaim, error) {
	var result []domain.ContainerClaim
	if err := c.getJSONClient(ctx, c.longClient, "/internal/v1/container-claims", &result); err != nil {
		return nil, err
	}
	if result == nil {
		result = []domain.ContainerClaim{}
	}
	return result, nil
}

func (c *Client) HostMetrics(ctx context.Context) (domain.HostMetricSnapshot, error) {
	var result domain.HostMetricSnapshot
	if err := c.getJSON(ctx, "/internal/v1/metrics/host", &result); err != nil {
		return result, err
	}
	return result, nil
}

func (c *Client) ContainerMetrics(ctx context.Context, containerID string) (domain.ContainerMetricSnapshot, error) {
	var result domain.ContainerMetricSnapshot
	path := "/internal/v1/metrics/container?containerId=" + url.QueryEscape(containerID)
	if err := c.getJSON(ctx, path, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (c *Client) StopContainer(ctx context.Context, containerID string, timeoutSeconds int) error {
	return c.postJSON(ctx, c.longClient, "/internal/v1/containers/stop", map[string]any{
		"containerId": containerID, "timeoutSeconds": timeoutSeconds,
	}, nil)
}

func (c *Client) PauseContainer(ctx context.Context, containerID string) error {
	return c.postJSON(ctx, c.longClient, "/internal/v1/containers/pause", map[string]any{
		"containerId": containerID,
	}, nil)
}

func (c *Client) UnpauseContainer(ctx context.Context, containerID string) error {
	return c.postJSON(ctx, c.longClient, "/internal/v1/containers/unpause", map[string]any{
		"containerId": containerID,
	}, nil)
}

func (c *Client) HostGPUProcesses(ctx context.Context) ([]string, error) {
	var result []string
	if err := c.getJSON(ctx, "/internal/v1/gpu-host-processes", &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (c *Client) HostProcesses(ctx context.Context) ([]domain.HostProcess, error) {
	var result []domain.HostProcess
	if err := c.getJSON(ctx, "/internal/v1/host-processes", &result); err != nil {
		return nil, err
	}
	if result == nil {
		return []domain.HostProcess{}, nil
	}
	return result, nil
}

func (c *Client) StopHostProcess(ctx context.Context, pid int) error {
	return c.postJSON(ctx, c.longClient, "/internal/v1/host-processes/stop", map[string]any{"pid": pid}, nil)
}

func (c *Client) StartHost(ctx context.Context, request executor.HostStartRequest) (executor.RuntimeRef, error) {
	var result executor.RuntimeRef
	if err := c.postJSON(ctx, c.longClient, "/internal/v1/host-jobs/start", request, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (c *Client) StopHostJob(ctx context.Context, pid, timeoutSeconds int) error {
	return c.postJSON(ctx, c.longClient, "/internal/v1/host-jobs/stop", map[string]any{"pid": pid, "timeoutSeconds": timeoutSeconds}, nil)
}

func (c *Client) PauseHostJob(ctx context.Context, pid int) error {
	return c.postJSON(ctx, c.httpClient, "/internal/v1/host-jobs/pause", map[string]any{"pid": pid}, nil)
}

func (c *Client) ResumeHostJob(ctx context.Context, pid int) error {
	return c.postJSON(ctx, c.httpClient, "/internal/v1/host-jobs/resume", map[string]any{"pid": pid}, nil)
}

func (c *Client) HostJobStatus(ctx context.Context, pid int) (hostjobStatus, error) {
	var result hostjobStatus
	if err := c.getJSON(ctx, "/internal/v1/host-jobs/status?pid="+strconv.Itoa(pid), &result); err != nil {
		return result, err
	}
	return result, nil
}

func (c *Client) HostLogs(ctx context.Context, pid int) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent/internal/v1/host-jobs/logs?pid="+strconv.Itoa(pid), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.longClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, fmt.Errorf("agent returned %s", resp.Status)
	}
	return resp.Body, nil
}

type hostjobStatus struct {
	Alive    bool `json:"alive"`
	Exited   bool `json:"exited"`
	ExitCode int  `json:"exitCode"`
}

func (c *Client) CreateImage(ctx context.Context, request executor.ImageCreateRequest) (executor.RuntimeRef, error) {
	var result executor.RuntimeRef
	if err := c.postJSON(ctx, c.longClient, "/internal/v1/workloads/image", request, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (c *Client) CreateCompose(ctx context.Context, request executor.ComposeCreateRequest) (executor.RuntimeRef, executor.EffectiveCompose, error) {
	var response struct {
		Runtime   executor.RuntimeRef       `json:"runtime"`
		Effective executor.EffectiveCompose `json:"effective"`
	}
	if err := c.postJSON(ctx, c.longClient, "/internal/v1/workloads/compose", map[string]any{"request": request}, &response); err != nil {
		return executor.RuntimeRef{}, executor.EffectiveCompose{}, err
	}
	return response.Runtime, response.Effective, nil
}

func (c *Client) Stop(ctx context.Context, runtime executor.RuntimeRef, timeoutSeconds int) error {
	return c.postJSON(ctx, c.longClient, "/internal/v1/workloads/stop", map[string]any{
		"runtime": runtime, "timeoutSeconds": timeoutSeconds,
	}, nil)
}

func (c *Client) RemoveAttempt(ctx context.Context, attemptID string) error {
	return c.postJSON(ctx, c.longClient, "/internal/v1/workloads/remove", map[string]any{"attemptId": attemptID}, nil)
}

func (c *Client) EnsureHeartbeat(ctx context.Context, attemptID string) error {
	return c.postJSON(ctx, c.httpClient, "/internal/v1/heartbeats/ensure", map[string]any{"attemptId": attemptID}, nil)
}

func (c *Client) CloseHeartbeat(ctx context.Context, attemptID string) error {
	return c.postJSON(ctx, c.httpClient, "/internal/v1/heartbeats/close", map[string]any{"attemptId": attemptID}, nil)
}

func (c *Client) ListHeartbeats(ctx context.Context) ([]domain.TrainingHeartbeatReport, error) {
	var result []domain.TrainingHeartbeatReport
	if err := c.getJSON(ctx, "/internal/v1/heartbeats", &result); err != nil {
		return nil, err
	}
	if result == nil {
		result = []domain.TrainingHeartbeatReport{}
	}
	return result, nil
}

func (c *Client) Logs(ctx context.Context, containerID string, follow bool) (io.ReadCloser, error) {
	path := "/internal/v1/workloads/logs?containerId=" + containerID
	if follow {
		path += "&follow=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent"+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.longClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, fmt.Errorf("agent returned %s", resp.Status)
	}
	return resp.Body, nil
}

func (c *Client) getJSON(ctx context.Context, path string, target any) error {
	return c.getJSONClient(ctx, c.httpClient, path, target)
}

func (c *Client) getJSONClient(ctx context.Context, httpClient *http.Client, path string, target any) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent"+path, nil)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("agent returned %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(target)
}

func (c *Client) postJSON(ctx context.Context, client *http.Client, path string, value, target any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://agent"+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		text, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("agent returned %s: %s", resp.Status, strings.TrimSpace(string(text)))
	}
	if target == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(target)
}

func (c *Client) Health(ctx context.Context) ([]string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent/internal/v1/health", nil)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("agent health returned %s", resp.Status)
	}
	var result struct {
		Platform struct {
			Warnings []string `json:"warnings"`
		} `json:"platform"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return result.Platform.Warnings, nil
}

func (c *Client) Topology(ctx context.Context) (domain.Topology, error) {
	var topology domain.Topology
	if err := c.getJSON(ctx, "/internal/v1/topology", &topology); err != nil {
		return domain.Topology{}, err
	}
	return topology, nil
}

func (c *Client) ApplyMIG(ctx context.Context, gpuUUID string, memoryBytes uint64, profiles []string) (bool, error) {
	if profiles == nil {
		profiles = []string{}
	}
	var result struct {
		Status string `json:"status"`
	}
	if err := c.postJSON(ctx, c.longClient, "/internal/v1/mig/apply", map[string]any{
		"gpuUuid": gpuUUID, "memoryBytes": memoryBytes, "profiles": profiles,
	}, &result); err != nil {
		return false, err
	}
	return result.Status == "reboot-required", nil
}

func (c *Client) Reboot(ctx context.Context) error {
	return c.postJSON(ctx, c.httpClient, "/internal/v1/host/reboot", map[string]any{}, nil)
}
