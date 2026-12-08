package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"gpu-scheduler/internal/assistant"
	"gpu-scheduler/internal/auth"
	"gpu-scheduler/internal/domain"
)

func (s *Server) usernameOf(ctx context.Context, cache map[string]string, userID string) string {
	if userID == "" {
		return ""
	}
	if name, ok := cache[userID]; ok {
		return name
	}
	user, err := s.store.GetUser(ctx, userID)
	if err != nil {
		cache[userID] = ""
		return ""
	}
	cache[userID] = user.Username
	return user.Username
}

// visibleGPUOccupants 只返回当前用户有权看到的占用者。看不见的任务不写出名称。
func (s *Server) visibleGPUOccupants(ctx context.Context, identity auth.Identity) map[string][]map[string]any {
	result := map[string][]map[string]any{}
	allocations, err := s.store.ListActiveAllocations(ctx)
	if err != nil {
		return result
	}
	jobs := map[string]domain.Job{}
	names := map[string]string{}
	for _, allocation := range allocations {
		if allocation.ResourceType != "gpu" {
			continue
		}
		job, ok := jobs[allocation.JobID]
		if !ok {
			found, getErr := s.store.GetJob(ctx, allocation.JobID)
			if getErr != nil {
				continue
			}
			job = found
			jobs[allocation.JobID] = job
		}
		if !canAccessJob(identity, job) {
			continue
		}
		result[allocation.ResourceID] = append(result[allocation.ResourceID], map[string]any{
			"kind": "job", "jobId": job.ID, "name": job.Name,
			"owner": s.usernameOf(ctx, names, job.OwnerID),
		})
	}
	if !identity.Has(domain.PermHostView) {
		return result
	}
	containers, err := s.hostContainers(ctx)
	if err == nil {
		for _, item := range containers {
			if item.ManagedJobID != "" {
				continue
			}
			for _, uuid := range item.TrainingGPUUUIDs {
				result[uuid] = append(result[uuid], map[string]any{
					"kind": "container", "containerId": item.ContainerID, "name": item.Name,
					"owner": item.OwnerName, "state": item.State,
				})
			}
		}
	}
	processes, err := s.agent.HostProcesses(ctx)
	if err == nil {
		for _, process := range processes {
			command := process.Command
			if utf8.RuneCountInString(command) > 80 {
				command = string([]rune(command)[:80])
			}
			for _, gpu := range process.GPUs {
				result[gpu.UUID] = append(result[gpu.UUID], map[string]any{
					"kind": "process", "pid": process.PID, "user": process.User, "command": command,
				})
			}
		}
	}
	return result
}

func (s *Server) assistantContainers(r *http.Request, identity auth.Identity) string {
	if !identity.Has(domain.PermHostView) {
		return "当前角色不能查看容器"
	}
	items, err := s.hostContainers(r.Context())
	if err != nil {
		return err.Error()
	}
	briefs := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if len(briefs) >= 40 {
			break
		}
		managedID, jobName, owner := item.ManagedJobID, item.JobName, item.OwnerName
		if managedID != "" {
			job, getErr := s.store.GetJob(r.Context(), managedID)
			if getErr != nil || !canAccessJob(identity, job) {
				managedID, jobName, owner = "", "", ""
			}
		}
		briefs = append(briefs, map[string]any{
			"containerId": item.ContainerID, "name": item.Name, "image": item.Image, "state": item.State,
			"owner": owner, "training": item.Training, "gpuUuids": item.TrainingGPUUUIDs,
			"cpuIds": item.CPUIds, "managed": item.ManagedJobID != "", "managedJobId": managedID, "jobName": jobName,
		})
	}
	encoded, err := json.Marshal(map[string]any{"containers": briefs})
	if err != nil {
		return err.Error()
	}
	return string(encoded)
}

func (s *Server) assistantManageContainer(r *http.Request, call assistant.ToolCall, identity auth.Identity) string {
	if !identity.Has(domain.PermHostControl) {
		return "当前角色不能控制外部容器"
	}
	var body struct {
		ContainerID string `json:"containerId"`
		Action      string `json:"action"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &body); err != nil {
		return "参数不是 JSON：" + err.Error()
	}
	id := strings.TrimSpace(body.ContainerID)
	if id == "" {
		return "containerId 不能为空"
	}
	claims, err := s.agent.Claims(r.Context())
	if err != nil {
		return err.Error()
	}
	found := false
	for _, claim := range claims {
		if claim.ContainerID != id {
			continue
		}
		found = true
		if claim.ManagedJobID != "" {
			return "这是调度任务的容器，请对任务使用 manage_job"
		}
	}
	if !found {
		return "找不到这个容器"
	}
	switch body.Action {
	case "pause":
		err = s.agent.PauseContainer(r.Context(), id)
	case "unpause":
		err = s.agent.UnpauseContainer(r.Context(), id)
	case "stop":
		err = s.agent.StopContainer(r.Context(), id, 10)
	default:
		return "action 只能是 pause、unpause 或 stop"
	}
	if err != nil {
		return err.Error()
	}
	_ = s.store.InsertAudit(r.Context(), identity.UserID, "host-container."+body.Action, "container", id, "assistant")
	return "已对外部容器执行 " + body.Action
}

func (s *Server) assistantJobLogs(r *http.Request, call assistant.ToolCall, identity auth.Identity) string {
	var body struct {
		JobID string `json:"jobId"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &body); err != nil {
		return "参数不是 JSON：" + err.Error()
	}
	job, err := s.store.GetJob(r.Context(), strings.TrimSpace(body.JobID))
	if err != nil {
		return "找不到这个任务"
	}
	if !canAccessJob(identity, job) {
		return "当前角色不能查看这个任务"
	}
	attempt, err := s.store.LatestAttempt(r.Context(), job.ID)
	if err != nil {
		return "这个任务还没有日志"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	var reader io.ReadCloser
	switch {
	case attempt.Kind == "host" && attempt.PID > 0:
		reader, err = s.agent.HostLogs(ctx, attempt.PID)
	default:
		var containerID string
		for _, id := range attempt.ContainerIDs {
			containerID = id
			break
		}
		if containerID == "" {
			return "这个任务还没有日志"
		}
		reader, err = s.agent.Logs(ctx, containerID, false)
	}
	if err != nil {
		return err.Error()
	}
	defer reader.Close()
	data, _ := io.ReadAll(io.LimitReader(reader, 48*1024))
	text := tailText(string(data), 80, 4000)
	if text == "" {
		return "日志是空的"
	}
	return text
}

func tailText(raw string, lines, maxRunes int) string {
	raw = strings.ReplaceAll(raw, "\r", "")
	parts := strings.Split(raw, "\n")
	for len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > lines {
		parts = parts[len(parts)-lines:]
	}
	text := strings.Join(parts, "\n")
	if count := utf8.RuneCountInString(text); count > maxRunes {
		text = string([]rune(text)[count-maxRunes:])
	}
	return strings.TrimSpace(text)
}
