package controller

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"gpu-scheduler/internal/assistant"
	"gpu-scheduler/internal/auth"
	"gpu-scheduler/internal/config"
	"gpu-scheduler/internal/domain"
	"gpu-scheduler/internal/store"
)

const assistantTools = `[
  {"type":"function","function":{"name":"list_templates","description":"列出当前用户可见的任务模板及完整 spec。判断用户需求是否已有类似模板时必须先调用。","parameters":{"type":"object","properties":{},"additionalProperties":false}}},
  {"type":"function","function":{"name":"get_job_draft","description":"读取用户当前新建任务表单。没有打开表单时结果为空。","parameters":{"type":"object","properties":{},"additionalProperties":false}}},
  {"type":"function","function":{"name":"get_resource_map","description":"读取资源地图：物理整卡、MIG 实例、线程是否空闲、NUMA、镜像、资源池、Compose 来源、允许挂载根路径。手动选卡或选线程前必须调用。","parameters":{"type":"object","properties":{},"additionalProperties":false}}},
  {"type":"function","function":{"name":"fill_job","description":"把配置写入新建任务表单。用户确认前不会创建容器。GPU 四选一：自动整卡、手动整卡、自动 MIG、手动 MIG。CPU 二选一：完整物理核或指定线程。用户要存模板时填写 templateName。","parameters":{"type":"object","properties":{"name":{"type":"string"},"priority":{"type":"string","enum":["P0","P1","P2","P3"]},"stopGraceSeconds":{"type":"integer"},"resourcePoolId":{"type":"string"},"templateName":{"type":"string"},"workload":{"type":"object"},"resources":{"type":"object","properties":{"cpuMode":{"type":"string","enum":["auto-cores","manual-threads"]},"cpuCount":{"type":"integer"},"cpuIds":{"type":"array","items":{"type":"integer"}},"gpuMode":{"type":"string","enum":["auto","manual"]},"gpuKind":{"type":"string","enum":["whole","mig"]},"gpuCount":{"type":"integer"},"gpuUuids":{"type":"array","items":{"type":"string"}},"migProfile":{"type":"string"},"memoryGB":{"type":"number"},"numaPolicy":{"type":"string"}}}},"required":["name","workload","resources"]}}}
]`

type assistantTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type fillPayload struct {
	Name             string          `json:"name"`
	Priority         domain.Priority `json:"priority"`
	StopGraceSeconds int             `json:"stopGraceSeconds"`
	ResourcePoolID   string          `json:"resourcePoolId"`
	TemplateName     string          `json:"templateName"`
	Workload         fillWorkload    `json:"workload"`
	Resources        fillResources   `json:"resources"`
}

type fillWorkload struct {
	Kind             string                  `json:"kind"`
	Image            string                  `json:"image"`
	Command          []string                `json:"command"`
	Entrypoint       []string                `json:"entrypoint"`
	WorkingDirectory string                  `json:"workingDirectory"`
	Environment      map[string]string       `json:"environment"`
	Mounts           []domain.Mount          `json:"mounts"`
	User             string                  `json:"user"`
	ShmMB            float64                 `json:"shmMB"`
	ShmSizeBytes     uint64                  `json:"shmSizeBytes"`
	PublishedPorts   []domain.PortPublish    `json:"publishedPorts"`
	Network          string                  `json:"network"`
	ComposeSourceID  string                  `json:"composeSourceId"`
	Services         []domain.ComposeService `json:"services"`
}

type fillResources struct {
	CPUMode     domain.CPUMode `json:"cpuMode"`
	CPUCount    int            `json:"cpuCount"`
	CPUIds      []int          `json:"cpuIds"`
	GPUKind     domain.GPUKind `json:"gpuKind"`
	GPUMode     domain.GPUMode `json:"gpuMode"`
	GPUCount    int            `json:"gpuCount"`
	GPUUUIDs    []string       `json:"gpuUuids"`
	MigProfile  string         `json:"migProfile"`
	MemoryBytes uint64         `json:"memoryBytes"`
	MemoryGB    float64        `json:"memoryGB"`
	NUMAPolicy  string         `json:"numaPolicy"`
}

func (s *Server) assistantChat(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.AssistantSettings(r.Context())
	if err != nil {
		writeProblem(w, 500, "Assistant unavailable", err.Error())
		return
	}
	if !settings.Enabled() {
		writeProblem(w, 503, "Assistant unavailable", "请管理员在系统管理的「助手」里填写接口地址、密钥和模型")
		return
	}
	var body struct {
		Messages []assistantTurn `json:"messages"`
		Draft    *domain.JobSpec `json:"draft"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeProblem(w, 422, "Invalid request", err.Error())
		return
	}
	if len(body.Messages) == 0 || len(body.Messages) > 30 {
		writeProblem(w, 422, "Invalid request", "需要 1 到 30 条对话")
		return
	}
	messages := []assistant.Message{{Role: "system", Content: assistant.SystemPrompt}}
	for _, item := range body.Messages {
		if item.Role != "user" && item.Role != "assistant" {
			writeProblem(w, 422, "Invalid request", "对话角色无效")
			return
		}
		if strings.TrimSpace(item.Content) == "" || utf8.RuneCountInString(item.Content) > 8000 {
			writeProblem(w, 422, "Invalid request", "单条对话不能为空且不超过 8000 字")
			return
		}
		messages = append(messages, assistant.Message{Role: item.Role, Content: item.Content})
	}
	identity := identityFrom(r.Context())
	var filled *fillPayload
	var sawTemplates, sawMap bool
	for round := 0; round < 8; round++ {
		reply, err := assistant.Complete(r.Context(), config.Assistant{BaseURL: settings.BaseURL, APIKey: settings.APIKey, Model: settings.Model}, messages, json.RawMessage(assistantTools))
		if err != nil {
			writeProblem(w, 502, "Assistant failed", err.Error())
			return
		}
		messages = append(messages, reply)
		if len(reply.ToolCalls) == 0 {
			text := strings.TrimSpace(reply.Content)
			if text == "" {
				text = "已填入新建任务。"
			}
			writeAssistant(w, text, filled)
			return
		}
		for _, call := range reply.ToolCalls {
			result, accepted := s.runAssistantTool(r, call, body.Draft, identity, &sawTemplates, &sawMap)
			if accepted != nil {
				filled = accepted
			}
			messages = append(messages, assistant.Message{Role: "tool", ToolCallID: call.ID, Content: result})
		}
	}
	writeProblem(w, 502, "Assistant failed", "工具调用次数过多")
}

func writeAssistant(w http.ResponseWriter, message string, filled *fillPayload) {
	response := map[string]any{"message": message}
	if filled != nil {
		spec := filled.spec()
		normalizeJobSpec(&spec)
		response["fill"] = map[string]any{"spec": spec, "templateName": strings.TrimSpace(filled.TemplateName)}
	}
	writeJSON(w, 200, response)
}

func (s *Server) runAssistantTool(r *http.Request, call assistant.ToolCall, draft *domain.JobSpec, identity auth.Identity, sawTemplates, sawMap *bool) (string, *fillPayload) {
	switch call.Function.Name {
	case "list_templates":
		*sawTemplates = true
		payload, err := s.templateBriefs(r, identity)
		if err != nil {
			return err.Error(), nil
		}
		return string(payload), nil
	case "get_job_draft":
		if draft == nil {
			return `{"empty":true}`, nil
		}
		encoded, err := json.Marshal(draft)
		if err != nil {
			return err.Error(), nil
		}
		return string(encoded), nil
	case "get_resource_map":
		payload, err := s.resourceMap(r)
		if err != nil {
			return err.Error(), nil
		}
		*sawMap = true
		return string(payload), nil
	case "fill_job":
		if !*sawTemplates || !*sawMap {
			return "先调用 list_templates 判断有没有类似模板，再调用 get_resource_map，然后才能 fill_job。", nil
		}
		var payload fillPayload
		if err := json.Unmarshal([]byte(call.Function.Arguments), &payload); err != nil {
			return "参数不是 JSON：" + err.Error(), nil
		}
		if strings.TrimSpace(payload.Name) == "" {
			return "name 不能为空", nil
		}
		if note := payload.normalizeResources(); note != "" {
			return note, nil
		}
		note := "已写入新建任务表单，等用户确认后才会创建。"
		if payload.Priority == domain.PriorityEmergency && !identity.Has(domain.PermJobsPriorityP0) {
			payload.Priority = domain.PriorityHigh
			note += "当前角色不能使用 P0，已改为 P1。"
		}
		if strings.TrimSpace(payload.TemplateName) != "" {
			if !identity.Has(domain.PermTemplatesWrite) {
				payload.TemplateName = ""
				note += "当前角色不能保存模板。"
			} else {
				note += "同时准备保存模板。"
			}
		}
		return note, &payload
	default:
		return "未知工具 " + call.Function.Name, nil
	}
}

func (s *Server) resourceMap(r *http.Request) ([]byte, error) {
	topology, availability, err := s.currentAvailability(r.Context())
	if err != nil {
		return nil, err
	}
	images, err := s.agent.Images(r.Context())
	if err != nil {
		return nil, err
	}
	pools, err := s.store.ListResourcePools(r.Context())
	if err != nil {
		return nil, err
	}
	sources, err := s.store.ListComposeSources(r.Context(), true)
	if err != nil {
		return nil, err
	}
	freeGPU := map[string]struct{}{}
	for _, id := range availability.GPUUUIDs {
		freeGPU[id] = struct{}{}
	}
	freeCPU := map[int]struct{}{}
	for _, id := range availability.CPUIds {
		freeCPU[id] = struct{}{}
	}
	gpus := make([]map[string]any, 0, len(topology.GPUs))
	for _, gpu := range topology.GPUs {
		_, free := freeGPU[gpu.UUID]
		gpus = append(gpus, map[string]any{
			"index": gpu.Index, "uuid": gpu.UUID, "name": gpu.Name,
			"memoryGB": float64(gpu.MemoryBytes) / (1024 * 1024 * 1024),
			"numa":     gpu.NUMANode, "parentUuid": gpu.ParentUUID, "profile": gpu.Profile,
			"slot": gpuSlot(gpu.ParentUUID), "migEnabled": gpu.MigEnabled, "free": free, "healthy": gpu.Healthy,
		})
	}
	nodes := make([]map[string]any, 0, len(topology.NUMANodes))
	for _, node := range topology.NUMANodes {
		free := 0
		for _, id := range node.CPUIds {
			if _, ok := freeCPU[id]; ok {
				free++
			}
		}
		nodes = append(nodes, map[string]any{
			"id": node.ID, "memoryGB": float64(node.MemoryBytes) / (1024 * 1024 * 1024),
			"cpuCount": len(node.CPUIds), "freeCpuCount": free,
		})
	}
	threads := make([]map[string]any, 0, len(topology.CPUs))
	for _, cpu := range topology.CPUs {
		_, free := freeCPU[cpu.ID]
		threads = append(threads, map[string]any{
			"id": cpu.ID, "coreId": cpu.CoreID, "numa": cpu.NUMANode, "free": free, "allocatable": cpu.Allocatable,
		})
	}
	imageNames := make([]string, 0, len(images))
	for _, image := range images {
		if len(imageNames) >= 50 {
			break
		}
		imageNames = append(imageNames, image.Repository+":"+image.Tag)
	}
	poolBriefs := make([]map[string]any, 0, len(pools))
	for _, pool := range pools {
		poolBriefs = append(poolBriefs, map[string]any{
			"id": pool.ID, "name": pool.Name, "gpuCount": len(pool.GPUUUIDs), "cpuCount": len(pool.CPUIds),
		})
	}
	sourceBriefs := make([]map[string]any, 0, len(sources))
	for _, source := range sources {
		sourceBriefs = append(sourceBriefs, map[string]any{"id": source.ID, "name": source.Name, "entry": source.EntryFile})
	}
	roots := s.cfg.Agent.AllowedMountRoots
	if roots == nil {
		roots = []string{}
	}
	return json.Marshal(map[string]any{
		"hostname": topology.Hostname, "gpus": gpus, "numa": nodes, "threads": threads,
		"freeCpuCount": len(availability.CPUIds), "images": imageNames,
		"resourcePools": poolBriefs, "composeSources": sourceBriefs,
		"allowedMountRoots": roots,
	})
}

func (p fillPayload) spec() domain.JobSpec {
	workload := domain.WorkloadSpec{
		Kind: domain.WorkloadKind(p.Workload.Kind), Image: p.Workload.Image,
		Command: p.Workload.Command, Entrypoint: p.Workload.Entrypoint,
		WorkingDirectory: p.Workload.WorkingDirectory, Environment: p.Workload.Environment,
		Mounts: p.Workload.Mounts, User: p.Workload.User, PublishedPorts: p.Workload.PublishedPorts,
		Network: p.Workload.Network, ComposeSourceID: p.Workload.ComposeSourceID, Services: p.Workload.Services,
	}
	if p.Workload.ShmMB > 0 {
		workload.ShmSizeBytes = uint64(p.Workload.ShmMB * 1024 * 1024)
	} else {
		workload.ShmSizeBytes = p.Workload.ShmSizeBytes
	}
	resources := domain.ResourceRequest{
		CPUMode: p.Resources.CPUMode, CPUCount: p.Resources.CPUCount, CPUIds: p.Resources.CPUIds,
		GPUKind: p.Resources.GPUKind, GPUMode: p.Resources.GPUMode, GPUCount: p.Resources.GPUCount,
		GPUUUIDs: p.Resources.GPUUUIDs, MigProfile: p.Resources.MigProfile,
		MemoryBytes: p.Resources.MemoryBytes, NUMAPolicy: p.Resources.NUMAPolicy,
	}
	if p.Resources.GPUMode == domain.GPUAuto {
		resources.GPUUUIDs = nil
	}
	if p.Resources.CPUMode == domain.CPUAutoCores {
		resources.CPUIds = nil
	}
	if p.Resources.MemoryGB > 0 {
		resources.MemoryBytes = uint64(p.Resources.MemoryGB * 1024 * 1024 * 1024)
	}
	return domain.JobSpec{
		Name: p.Name, Priority: p.Priority, Workload: workload, Resources: resources,
		ResourcePoolID: p.ResourcePoolID, StopGraceSeconds: p.StopGraceSeconds,
	}
}

func gpuSlot(parent string) string {
	if parent == "" {
		return "physical"
	}
	return "mig"
}

func (p *fillPayload) normalizeResources() string {
	switch p.Resources.GPUKind {
	case "", domain.GPUKindWhole:
		p.Resources.GPUKind = domain.GPUKindWhole
	case domain.GPUKindMIG:
	default:
		return "gpuKind 只能是 whole 或 mig"
	}
	switch p.Resources.GPUMode {
	case "", domain.GPUAuto:
		p.Resources.GPUMode = domain.GPUAuto
		p.Resources.GPUUUIDs = nil
	case domain.GPUManual:
		if len(p.Resources.GPUUUIDs) == 0 {
			return "手动选择 GPU 时必须给出 gpuUuids"
		}
	default:
		return "gpuMode 只能是 auto 或 manual"
	}
	if p.Resources.GPUKind == domain.GPUKindMIG {
		if strings.TrimSpace(p.Resources.MigProfile) == "" {
			return "MIG 必须给出 migProfile"
		}
		p.Resources.GPUCount = 1
		if p.Resources.GPUMode == domain.GPUManual && len(p.Resources.GPUUUIDs) != 1 {
			return "手动 MIG 只能选择一个实例"
		}
	}
	switch p.Resources.CPUMode {
	case "", domain.CPUAutoCores:
		p.Resources.CPUMode = domain.CPUAutoCores
		p.Resources.CPUIds = nil
		if p.Resources.CPUCount < 1 {
			return "完整物理核数量至少为 1"
		}
	case domain.CPUManualThreads:
		if len(p.Resources.CPUIds) == 0 {
			return "选择线程时必须给出 cpuIds"
		}
		p.Resources.CPUCount = len(p.Resources.CPUIds)
	default:
		return "cpuMode 只能是 auto-cores 或 manual-threads"
	}
	if p.Resources.NUMAPolicy == "" {
		p.Resources.NUMAPolicy = "strict"
	}
	return ""
}

func (s *Server) templateBriefs(r *http.Request, identity auth.Identity) ([]byte, error) {
	items, err := s.store.ListTemplates(r.Context(), identity.UserID, identity.Has(domain.PermJobsViewAll))
	if err != nil {
		return nil, err
	}
	briefs := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if len(briefs) >= 20 {
			break
		}
		briefs = append(briefs, map[string]any{"id": item.ID, "name": item.Name, "spec": item.Spec})
	}
	return json.Marshal(map[string]any{"templates": briefs})
}

func (s *Server) getAssistantSettings(w http.ResponseWriter, r *http.Request) {
	item, err := s.store.AssistantSettings(r.Context())
	if err != nil {
		writeProblem(w, 500, "Assistant settings unavailable", err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"baseUrl": item.BaseURL, "apiKey": item.APIKey, "model": item.Model})
}

func (s *Server) saveAssistantSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BaseURL string `json:"baseUrl"`
		APIKey  string `json:"apiKey"`
		Model   string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeProblem(w, 422, "Invalid request", err.Error())
		return
	}
	item := store.AssistantSettings{BaseURL: strings.TrimSpace(body.BaseURL), APIKey: strings.TrimSpace(body.APIKey), Model: strings.TrimSpace(body.Model)}
	if err := s.store.SaveAssistantSettings(r.Context(), item); err != nil {
		writeProblem(w, 500, "Save failed", err.Error())
		return
	}
	_ = s.store.InsertAudit(r.Context(), identityFrom(r.Context()).UserID, "assistant.settings", "assistant", "1", item.Model)
	writeJSON(w, 200, map[string]string{"baseUrl": item.BaseURL, "apiKey": item.APIKey, "model": item.Model})
}
