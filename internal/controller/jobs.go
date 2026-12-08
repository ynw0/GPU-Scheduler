package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"gpu-scheduler/internal/auth"
	"gpu-scheduler/internal/domain"
	"gpu-scheduler/internal/executor"
	"gpu-scheduler/internal/scheduler"
)

func (s *Server) planJob(w http.ResponseWriter, r *http.Request) {
	identity := identityFrom(r.Context())
	if !canCreateJobs(identity) {
		writeProblem(w, 403, "Forbidden", "")
		return
	}
	var spec domain.JobSpec
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		writeProblem(w, 422, "Invalid job spec", err.Error())
		return
	}
	normalizeJobSpec(&spec)
	if err := validateJobSpec(spec, identity); err != nil {
		writeProblem(w, 422, "Invalid job spec", err.Error())
		return
	}
	topology, availability, err := s.availabilityForSpec(r.Context(), spec)
	if err != nil {
		writeProblem(w, 503, "Availability unavailable", err.Error())
		return
	}
	plan := s.reservations.Preview(topology, availability, spec)
	if metrics, err := s.agent.HostMetrics(r.Context()); err == nil {
		taken := scheduler.OccupiedSelectedThreads(scheduler.CPURequestOf(spec), availability, metrics.CPUPercentByID)
		scheduler.ReplaceOccupiedThreadConflict(&plan, taken)
	}
	writeJSON(w, 200, plan)
}

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	identity := identityFrom(r.Context())
	if !canCreateJobs(identity) {
		writeProblem(w, 403, "Forbidden", "")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) < 8 {
		writeProblem(w, 422, "Idempotency-Key required", "至少 8 个字符")
		return
	}
	var spec domain.JobSpec
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		writeProblem(w, 422, "Invalid job spec", err.Error())
		return
	}
	normalizeJobSpec(&spec)
	if err := validateJobSpec(spec, identity); err != nil {
		writeProblem(w, 422, "Invalid job spec", err.Error())
		return
	}
	topology, availability, err := s.availabilityForSpec(r.Context(), spec)
	if err != nil {
		writeProblem(w, 503, "Availability unavailable", err.Error())
		return
	}
	result, err := s.reservations.Create(r.Context(), scheduler.CreateInput{
		OwnerID: identity.UserID, TeamID: identity.TeamID, IdempotencyKey: key,
		Spec: spec, Topology: topology, Availability: availability,
	})
	if err != nil {
		writeJSON(w, 409, map[string]any{"type": "about:blank", "title": "Resource conflict", "status": 409, "conflicts": result.Plan.Conflicts, "detail": err.Error()})
		return
	}
	_ = s.store.InsertAudit(r.Context(), identity.UserID, "job.create", "job", result.Job.ID, result.Job.Name)
	if result.Created && result.Job.State == domain.JobReserved {
		go s.execute(context.Background(), result)
	}
	s.events.Publish("job", result.Job)
	writeJSON(w, 202, result.Job)
}

func (s *Server) execute(ctx context.Context, reservation scheduler.ReservationResult) {
	job := reservation.Job
	attemptID, err := s.store.BeginAttempt(ctx, job.ID)
	if err != nil {
		s.failExecution(ctx, job.ID, "", err)
		return
	}
	if err := s.store.TransitionJob(ctx, job.ID, domain.JobCreating); err != nil {
		s.failExecution(ctx, job.ID, attemptID, err)
		return
	}
	if err := s.store.TransitionJob(ctx, job.ID, domain.JobStarting); err != nil {
		s.failExecution(ctx, job.ID, attemptID, err)
		return
	}
	owner, ownerErr := s.store.GetUser(ctx, job.OwnerID)
	if ownerErr != nil {
		s.failExecution(ctx, job.ID, attemptID, ownerErr)
		return
	}
	containerName, nameErr := workloadRuntimeName(owner.Username, job.Name)
	if nameErr != nil {
		s.failExecution(ctx, job.ID, attemptID, nameErr)
		return
	}
	var runtime executor.RuntimeRef
	switch job.Spec.Workload.Kind {
	case domain.WorkloadImage:
		plan := reservation.ServicePlans["main"]
		runtime, err = s.agent.CreateImage(ctx, executor.ImageCreateRequest{
			JobID: job.ID, AttemptID: attemptID, Name: containerName, Workload: job.Spec.Workload.AsImage(),
			Plan: toServicePlan("main", plan, job.Spec.Resources, true), StopTimeout: job.Spec.StopGraceSeconds,
		})
	case domain.WorkloadHost:
		plan := reservation.ServicePlans["main"]
		runtime, err = s.agent.StartHost(ctx, executor.HostStartRequest{
			AttemptID: attemptID, Command: job.Spec.Workload.Command, WorkingDirectory: job.Spec.Workload.WorkingDirectory,
			Environment: job.Spec.Workload.Environment, User: job.Spec.Workload.User,
			Plan: toServicePlan("main", plan, job.Spec.Resources, true),
		})
	default:
		source, sourceErr := s.store.GetComposeSource(ctx, job.Spec.Workload.ComposeSourceID)
		if sourceErr != nil {
			s.failExecution(ctx, job.ID, attemptID, sourceErr)
			return
		}
		plans := make(map[string]executor.ServicePlan)
		for _, service := range job.Spec.Workload.Services {
			plans[service.Name] = toServicePlan(service.Name, reservation.ServicePlans[service.Name], service.Resources, strings.EqualFold(service.Class, "training"))
		}
		runtime, _, err = s.agent.CreateCompose(ctx, executor.ComposeCreateRequest{
			JobID: job.ID, AttemptID: attemptID, ProjectName: containerName, Source: source, Plans: plans,
		})
	}
	if err != nil {
		s.failExecution(ctx, job.ID, attemptID, err)
		return
	}
	if err := s.store.StartAttempt(ctx, attemptID, runtime); err != nil {
		s.stopStartedHost(ctx, runtime)
		s.failExecution(ctx, job.ID, attemptID, err)
		return
	}
	if err := s.store.ActivateAllocations(ctx, job.ID); err != nil {
		s.stopStartedHost(ctx, runtime)
		s.failExecution(ctx, job.ID, attemptID, err)
		return
	}
	if err := s.store.TransitionJob(ctx, job.ID, domain.JobRunning); err != nil {
		s.stopStartedHost(ctx, runtime)
		s.failExecution(ctx, job.ID, attemptID, err)
		return
	}
	_ = s.store.SetJobLastError(ctx, job.ID, "")
	_, _ = s.notifier.Publish(ctx, job.OwnerID, "info", "任务已启动", job.Name+" 已进入运行状态。")
	s.events.Publish("job", job.ID)
}

func (s *Server) stopStartedHost(ctx context.Context, runtime executor.RuntimeRef) {
	if runtime.Kind == "host" && runtime.PID > 0 {
		_ = s.agent.StopHostJob(ctx, runtime.PID, 1)
	}
}

func (s *Server) failExecution(ctx context.Context, jobID, attemptID string, err error) {
	s.log.Error("job execution failed", "job_id", jobID, "error", err)
	_ = s.store.SetJobLastError(ctx, jobID, err.Error())
	job, findErr := s.store.GetJob(ctx, jobID)
	if findErr == nil && job.State != domain.JobFailed {
		_ = s.store.TransitionJob(ctx, jobID, domain.JobFailed)
	}
	_ = s.store.ReleaseAllocations(ctx, jobID)
	if attemptID != "" {
		_ = s.store.FinishAttempt(ctx, attemptID, "FAILED", executor.RuntimeRef{})
		_ = s.agent.RemoveAttempt(ctx, attemptID)
	}
	notifyJob, _ := s.store.GetJob(ctx, jobID)
	_, _ = s.notifier.Publish(ctx, notifyJob.OwnerID, "error", "任务启动失败", notifyJob.Name+": "+err.Error())
	s.events.Publish("job", jobID)
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	identity := identityFrom(r.Context())
	jobs, err := s.store.ListJobsVisible(r.Context(), identity.UserID, identity.TeamID, identity.Has(domain.PermJobsViewAll), identity.Has(domain.PermJobsViewTeam))
	if err != nil {
		writeProblem(w, 500, "List jobs failed", err.Error())
		return
	}
	if jobs == nil {
		jobs = []domain.Job{}
	}
	writeJSON(w, 200, jobs)
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil {
		writeProblem(w, 404, "Job not found", "")
		return
	}
	if !canAccessJob(identityFrom(r.Context()), job) {
		writeProblem(w, 403, "Forbidden", "")
		return
	}
	detail := domain.JobDetail{Job: job}
	detail.Allocations, _ = s.store.AllocationsForJob(r.Context(), job.ID)
	if heartbeat, err := s.store.GetHeartbeat(r.Context(), job.ID); err == nil {
		detail.Heartbeat = &heartbeat
	}
	if attempt, err := s.store.LatestAttempt(r.Context(), job.ID); err == nil {
		detail.Attempt = &attempt
		if claims, err := s.agent.Claims(r.Context()); err == nil {
			detail.Runtime = runtimeForJob(job.ID, claims)
		}
	}
	writeJSON(w, 200, detail)
}

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil {
		writeProblem(w, 404, "Job not found", "")
		return
	}
	if !canManageJob(identityFrom(r.Context()), job) {
		writeProblem(w, 403, "Forbidden", "")
		return
	}
	var value struct {
		Phase       string
		Epoch, Step *int
		Progress    *float64
	}
	if err := json.NewDecoder(r.Body).Decode(&value); err != nil {
		writeProblem(w, 422, "Invalid heartbeat", err.Error())
		return
	}
	if !slices.Contains([]string{"TRAINING", "CHECKPOINTING", "EVALUATING"}, value.Phase) {
		writeProblem(w, 422, "Invalid heartbeat phase", value.Phase)
		return
	}
	attempt, err := s.store.LatestAttempt(r.Context(), job.ID)
	if err != nil {
		writeProblem(w, 409, "No running attempt", "")
		return
	}
	service := heartbeatServiceName(job)
	if service == "" {
		writeProblem(w, 422, "Job has no training service", "")
		return
	}
	if err := s.store.RecordHeartbeat(r.Context(), domain.TrainingHeartbeatReport{
		AttemptID: attempt.ID, ServiceName: service, Phase: value.Phase,
		Epoch: value.Epoch, Step: value.Step, Progress: value.Progress,
		ReceivedAt: time.Now().UTC(),
	}); err != nil {
		writeProblem(w, 500, "Heartbeat failed", err.Error())
		return
	}
	w.WriteHeader(204)
}

func (s *Server) availabilityForSpec(ctx context.Context, spec domain.JobSpec) (domain.Topology, domain.Availability, error) {
	topology, availability, err := s.currentAvailability(ctx)
	if err != nil {
		return domain.Topology{}, domain.Availability{}, err
	}
	if spec.ResourcePoolID == "" {
		return topology, availability, nil
	}
	pool, err := s.store.GetResourcePool(ctx, spec.ResourcePoolID)
	if err != nil {
		return domain.Topology{}, domain.Availability{}, err
	}
	return topology, scheduler.IntersectPool(availability, pool, topology.GPUs), nil
}

func (s *Server) liveTopology(ctx context.Context) (domain.Topology, error) {
	topology, err := s.agent.Topology(ctx)
	if err != nil {
		return domain.Topology{}, err
	}
	for i := range topology.CPUs {
		if slices.Contains(s.cfg.Controller.ReservedCPUIds, topology.CPUs[i].ID) {
			topology.CPUs[i].Allocatable = false
		}
	}
	return topology, nil
}

func (s *Server) currentAvailability(ctx context.Context) (domain.Topology, domain.Availability, error) {
	return s.availabilityExcluding(ctx, nil)
}

// availabilityExcluding 计算可分配资源。skipJobIDs 里的任务视为已经释放。
func (s *Server) availabilityExcluding(ctx context.Context, skipJobIDs map[string]struct{}) (domain.Topology, domain.Availability, error) {
	topology, err := s.liveTopology(ctx)
	if err != nil {
		return domain.Topology{}, domain.Availability{}, err
	}
	allocations, err := s.store.ListActiveAllocations(ctx)
	if err != nil {
		return domain.Topology{}, domain.Availability{}, err
	}
	if len(skipJobIDs) > 0 {
		kept := make([]domain.Allocation, 0, len(allocations))
		for _, item := range allocations {
			if _, omit := skipJobIDs[item.JobID]; omit {
				continue
			}
			kept = append(kept, item)
		}
		allocations = kept
	}
	claims, err := s.agent.Claims(ctx)
	if err != nil {
		return domain.Topology{}, domain.Availability{}, err
	}
	blockedCPU := append([]int{}, s.cfg.Controller.ReservedCPUIds...)
	var blockedGPU []string
	for _, claim := range claims {
		if claim.ManagedJobID != "" {
			continue
		}
		if !slices.Contains([]string{"running", "created", "restarting", "paused"}, strings.ToLower(claim.State)) {
			continue
		}
		if len(claim.TrainingGPUUUIDs) == 0 {
			continue
		}
		if !claim.CPUUnbounded {
			blockedCPU = append(blockedCPU, claim.CPUIds...)
		}
		blockedGPU = append(blockedGPU, claim.TrainingGPUUUIDs...)
	}
	if processes, err := s.agent.HostProcesses(ctx); err == nil {
		for _, process := range processes {
			for _, gpu := range process.GPUs {
				blockedGPU = append(blockedGPU, gpu.UUID)
			}
			if !process.CPUUnbounded {
				blockedCPU = append(blockedCPU, process.CPUIds...)
			}
		}
	}
	return topology, scheduler.BuildAvailability(topology, allocations, blockedCPU, blockedGPU), nil
}

func validateJobSpec(spec domain.JobSpec, identity auth.Identity) error {
	if strings.TrimSpace(spec.Name) == "" {
		return errors.New("任务名称不能为空")
	}
	if spec.Priority == domain.PriorityEmergency && !identity.Has(domain.PermJobsPriorityP0) {
		return errors.New("当前角色不能使用 P0")
	}
	if spec.Purpose != domain.PurposeTraining && spec.Purpose != domain.PurposeInference {
		return errors.New("用途只能是训练或推理")
	}
	if spec.Workload.Kind == domain.WorkloadCompose {
		if spec.Workload.ComposeSourceID == "" {
			return errors.New("Compose 来源不能为空")
		}
		if len(spec.Workload.Services) == 0 {
			return errors.New("Compose 至少需要一个已分类服务")
		}
		for _, service := range spec.Workload.Services {
			if err := scheduler.ValidateResourceRequest(service.Resources); err != nil {
				return err
			}
		}
		return nil
	}
	if spec.Workload.Kind == domain.WorkloadHost {
		if len(spec.Workload.Command) == 0 {
			return errors.New("主机进程必须填写命令")
		}
		if spec.Workload.WorkingDirectory == "" {
			return errors.New("主机进程必须填写工作目录")
		}
		if strings.TrimSpace(spec.Workload.User) == "" {
			return errors.New("主机进程必须填写主机用户")
		}
		return scheduler.ValidateResourceRequest(spec.Resources)
	}
	if spec.Workload.Kind != domain.WorkloadImage {
		return errors.New("不支持的任务类型")
	}
	if spec.Workload.Image == "" {
		return errors.New("Image 不能为空")
	}
	for _, item := range spec.Workload.Mounts {
		if strings.TrimSpace(item.Source) == "" || strings.TrimSpace(item.Target) == "" {
			return errors.New("挂载需要宿主机路径和容器路径")
		}
	}
	for _, item := range spec.Workload.PublishedPorts {
		if item.HostPort == 0 || item.ContainerPort == 0 {
			return errors.New("端口映射的宿主机端口和容器端口必须大于 0")
		}
		if item.Protocol != "" && !slices.Contains([]string{"tcp", "udp", "sctp"}, strings.ToLower(item.Protocol)) {
			return errors.New("端口协议只支持 tcp、udp 或 sctp")
		}
	}
	for key := range spec.Workload.Environment {
		if strings.TrimSpace(key) == "" {
			return errors.New("环境变量名不能为空")
		}
	}
	if err := domain.ValidateDockerNetwork(spec.Workload.Network); err != nil {
		return err
	}
	return scheduler.ValidateResourceRequest(spec.Resources)
}

func normalizeJobSpec(spec *domain.JobSpec) {
	if spec.Priority == "" {
		spec.Priority = domain.PriorityNormal
	}
	if spec.Purpose == "" {
		spec.Purpose = domain.PurposeTraining
	}
	if spec.StopGraceSeconds == 0 {
		spec.StopGraceSeconds = 30
	}
	if spec.Workload.Kind == "" {
		spec.Workload.Kind = domain.WorkloadImage
	}
	normalizeResources(&spec.Resources)
	for i := range spec.Workload.Services {
		normalizeResources(&spec.Workload.Services[i].Resources)
	}
}

func normalizeResources(request *domain.ResourceRequest) {
	if request.GPUKind == "" {
		request.GPUKind = domain.GPUKindWhole
	}
	if request.GPUKind == domain.GPUKindMIG {
		request.GPUCount = 1
	}
}

// workloadRuntimeName 用用户名和任务名生成容器名。Compose 项目名只接受小写字母、数字和连字符。
func workloadRuntimeName(username, jobName string) (string, error) {
	user := dockerToken(username)
	task := dockerToken(jobName)
	if user == "" || task == "" {
		return "", errors.New("容器名需要用户名和任务名都包含字母或数字")
	}
	name := user + "-" + task
	if len(name) <= 120 {
		return name, nil
	}
	room := 120 - len(user) - 1
	if room < 1 {
		return "", errors.New("用户名过长，无法生成容器名")
	}
	task = strings.TrimRight(task[:room], "-")
	if task == "" {
		return "", errors.New("任务名过短，无法生成容器名")
	}
	return user + "-" + task, nil
}

func dockerToken(value string) string {
	var builder strings.Builder
	dash := false
	for _, char := range strings.ToLower(strings.TrimSpace(value)) {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') {
			builder.WriteRune(char)
			dash = false
			continue
		}
		if !dash && builder.Len() > 0 {
			builder.WriteByte('-')
			dash = true
		}
	}
	return strings.Trim(builder.String(), "-")
}

func toServicePlan(name string, plan domain.JobPlan, request domain.ResourceRequest, training bool) executor.ServicePlan {
	return executor.ServicePlan{Name: name, CPUIds: plan.CPUIds, GPUUUIDs: plan.GPUUUIDs, NUMANodes: plan.NUMANodes, MemoryBytes: request.MemoryBytes, Training: training}
}

func canAccessJob(identity auth.Identity, job domain.Job) bool {
	if identity.Has(domain.PermJobsViewAll) {
		return true
	}
	if identity.Has(domain.PermJobsViewTeam) && identity.TeamID != "" && identity.TeamID == job.TeamID {
		return true
	}
	return identity.UserID == job.OwnerID
}

func canManageJob(identity auth.Identity, job domain.Job) bool {
	return identity.Has(domain.PermJobsManage) && canAccessJob(identity, job)
}

func canCreateJobs(identity auth.Identity) bool {
	return identity.Has(domain.PermJobsCreate)
}
