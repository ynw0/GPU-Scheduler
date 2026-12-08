package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gpu-scheduler/internal/domain"
	"gpu-scheduler/internal/queue"
	"gpu-scheduler/internal/reconcile"
	"gpu-scheduler/internal/scheduler"
	"gpu-scheduler/internal/store"
)

func (s *Server) Start(ctx context.Context) {
	go s.queueLoop(ctx)
	go s.reconcileLoop(ctx)
	go s.metricsLoop(ctx)
	go s.restoreMIGLayouts(ctx)
}

func (s *Server) queueLoop(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.dispatchQueue(ctx)
		}
	}
}

func (s *Server) dispatchQueue(ctx context.Context) {
	jobs, err := s.store.ListJobsByState(ctx, domain.JobQueued)
	if err != nil || len(jobs) == 0 {
		return
	}
	topology, availability, err := s.currentAvailability(ctx)
	if err != nil {
		return
	}
	byID := make(map[string]domain.Job, len(jobs))
	waiting := make([]queue.Waiting, 0, len(jobs))
	for _, job := range jobs {
		byID[job.ID] = job
		avail, poolErr := s.availabilityForPool(ctx, job.Spec, topology, availability)
		if poolErr != nil {
			waiting = append(waiting, queue.Waiting{ID: job.ID, Priority: job.Priority, CreatedAt: job.CreatedAt.UnixNano()})
			continue
		}
		waiting = append(waiting, queue.Waiting{
			ID: job.ID, Priority: job.Priority, CreatedAt: job.CreatedAt.UnixNano(),
			Claims: gpuClaims(topology, avail, job.Spec),
		})
	}
	chosenID, reserved, ok := queue.Pick(waiting, func(id string, held []string) bool {
		job := byID[id]
		avail, poolErr := s.availabilityForPool(ctx, job.Spec, topology, availability)
		if poolErr != nil {
			return false
		}
		return s.reservations.Preview(topology, withoutGPUs(avail, held), job.Spec).Schedulable
	})
	if !ok {
		if s.releaseInference(ctx, jobs) {
			return
		}
		s.preemptForQueuedJobs(ctx, jobs)
		return
	}
	next := byID[chosenID]
	promoteAvail, poolErr := s.availabilityForPool(ctx, next.Spec, topology, availability)
	if poolErr != nil {
		return
	}
	promoteAvail = withoutGPUs(promoteAvail, reserved)
	result, err := s.reservations.Promote(ctx, next, topology, promoteAvail)
	if err != nil {
		return
	}
	go s.execute(context.Background(), result)
	s.events.Publish("job", result.Job)
}

// releaseInference 在更高优先级任务排队且拿不到资源时，停掉挡住它的推理任务并释放显卡。训练不会被停。
func (s *Server) releaseInference(ctx context.Context, queued []domain.Job) bool {
	if len(queued) == 0 {
		return false
	}
	topPriority := queued[0].Priority
	for _, waiting := range queued {
		if waiting.Priority != topPriority {
			break
		}
		if s.releaseInferenceFor(ctx, waiting) {
			return true
		}
	}
	return false
}

func (s *Server) releaseInferenceFor(ctx context.Context, waiting domain.Job) bool {
	live, err := s.store.ListJobsByState(ctx, domain.JobRunning, domain.JobPaused, domain.JobDrifted, domain.JobDegraded)
	if err != nil {
		return false
	}
	var victims []domain.Job
	skip := map[string]struct{}{}
	for _, job := range live {
		if !job.Spec.Releasable() || !(job.Priority > waiting.Priority) {
			continue
		}
		victims = append(victims, job)
		skip[job.ID] = struct{}{}
	}
	if len(victims) == 0 {
		return false
	}
	topology, widened, err := s.availabilityExcluding(ctx, skip)
	if err != nil {
		return false
	}
	widened, err = s.availabilityForPool(ctx, waiting.Spec, topology, widened)
	if err != nil {
		return false
	}
	plan := s.reservations.Preview(topology, widened, waiting.Spec)
	if !plan.Schedulable {
		return false
	}
	allocations, err := s.store.ListActiveAllocations(ctx)
	if err != nil {
		return false
	}
	chosen := victims[:0]
	chosenSkip := map[string]struct{}{}
	for _, victim := range victims {
		if jobBlocksPlan(allocations, victim.ID, plan) {
			chosen = append(chosen, victim)
			chosenSkip[victim.ID] = struct{}{}
		}
	}
	if len(chosen) == 0 {
		return false
	}
	narrowedTopo, narrowed, err := s.availabilityExcluding(ctx, chosenSkip)
	if err != nil {
		return false
	}
	narrowed, err = s.availabilityForPool(ctx, waiting.Spec, narrowedTopo, narrowed)
	if err != nil {
		return false
	}
	if !s.reservations.Preview(narrowedTopo, narrowed, waiting.Spec).Schedulable {
		chosen = victims
	}
	reason := "已为更高优先级任务让出显卡"
	stopped := false
	for _, victim := range chosen {
		if err := s.stopJob(ctx, victim, domain.JobCanceled, reason); err != nil {
			s.log.Error("release inference", "job_id", victim.ID, "error", err)
			continue
		}
		_ = s.store.InsertAudit(ctx, "", "job.release-inference", "job", victim.ID, waiting.ID)
		s.events.Publish("job", victim.ID)
		stopped = true
	}
	return stopped
}

func (s *Server) availabilityForPool(ctx context.Context, spec domain.JobSpec, topology domain.Topology, availability domain.Availability) (domain.Availability, error) {
	if spec.ResourcePoolID == "" {
		return availability, nil
	}
	pool, err := s.store.GetResourcePool(ctx, spec.ResourcePoolID)
	if err != nil {
		return domain.Availability{}, err
	}
	return scheduler.IntersectPool(availability, pool, topology.GPUs), nil
}

func jobBlocksPlan(allocations []domain.Allocation, jobID string, plan domain.JobPlan) bool {
	gpus := map[string]struct{}{}
	for _, id := range plan.GPUUUIDs {
		gpus[id] = struct{}{}
	}
	cpus := map[string]struct{}{}
	for _, id := range plan.CPUIds {
		cpus[strconv.Itoa(id)] = struct{}{}
	}
	nodes := map[string]struct{}{}
	for _, id := range plan.NUMANodes {
		nodes[strconv.Itoa(id)] = struct{}{}
	}
	for _, allocation := range allocations {
		if allocation.JobID != jobID {
			continue
		}
		switch allocation.ResourceType {
		case "gpu":
			if _, ok := gpus[allocation.ResourceID]; ok {
				return true
			}
		case "cpu":
			if _, ok := cpus[allocation.ResourceID]; ok {
				return true
			}
		case "memory_node":
			if _, ok := nodes[allocation.ResourceID]; ok {
				return true
			}
		}
	}
	return false
}

func gpuClaims(topology domain.Topology, availability domain.Availability, spec domain.JobSpec) []queue.GPUClaim {
	requests := []domain.ResourceRequest{spec.Resources}
	if spec.Workload.Kind == domain.WorkloadCompose {
		requests = make([]domain.ResourceRequest, 0, len(spec.Workload.Services))
		for _, service := range spec.Workload.Services {
			requests = append(requests, service.Resources)
		}
	}
	claims := make([]queue.GPUClaim, 0, len(requests))
	for _, request := range requests {
		if request.GPUCount <= 0 {
			continue
		}
		claims = append(claims, queue.GPUClaim{
			Needs:    request.GPUCount,
			Eligible: scheduler.EligibleFreeGPUs(topology.GPUs, availability.GPUUUIDs, request),
		})
	}
	return claims
}

func withoutGPUs(availability domain.Availability, reserved []string) domain.Availability {
	if len(reserved) == 0 {
		return availability
	}
	held := make(map[string]struct{}, len(reserved))
	for _, id := range reserved {
		held[id] = struct{}{}
	}
	filtered := make([]string, 0, len(availability.GPUUUIDs))
	for _, id := range availability.GPUUUIDs {
		if _, ok := held[id]; ok {
			continue
		}
		filtered = append(filtered, id)
	}
	availability.GPUUUIDs = filtered
	return availability
}

func (s *Server) reconcileLoop(ctx context.Context) {
	interval := s.cfg.ReconcileInterval()
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reconcileOnce(ctx)
		}
	}
}

func (s *Server) reconcileOnce(ctx context.Context) {
	claims, err := s.agent.Claims(ctx)
	if err != nil {
		return
	}
	allocations, err := s.store.ListActiveAllocations(ctx)
	if err != nil {
		return
	}
	topology, err := s.agent.Topology(ctx)
	if err != nil {
		return
	}
	allCPU := make([]string, 0, len(topology.CPUs))
	for _, cpu := range topology.CPUs {
		allCPU = append(allCPU, itoa(cpu.ID))
	}
	allGPU := make([]string, 0, len(topology.GPUs))
	for _, gpu := range topology.GPUs {
		allGPU = append(allGPU, gpu.UUID)
	}
	drifts, _, _ := reconcile.Compare(claims, allocations, allCPU, allGPU)
	byJob := make(map[string][]domain.ContainerClaim)
	for _, claim := range claims {
		if claim.ManagedJobID != "" {
			byJob[claim.ManagedJobID] = append(byJob[claim.ManagedJobID], claim)
		}
	}
	active, err := s.store.ListJobsByState(ctx, domain.JobRunning, domain.JobPaused, domain.JobStarting, domain.JobCreating, domain.JobStopping, domain.JobDrifted, domain.JobDegraded)
	if err != nil {
		return
	}
	drifted := map[string]struct{}{}
	for _, drift := range drifts {
		if drift.JobID != "" {
			drifted[drift.JobID] = struct{}{}
		}
	}
	s.syncHostContainers(ctx, claims)
	s.preemptExternal(ctx, claims)
	s.reconcileHeartbeats(ctx, claims, active)
	for _, job := range active {
		if job.Spec.Workload.Kind == domain.WorkloadHost {
			s.reconcileHostJob(ctx, job)
			continue
		}
		claimsForJob := byJob[job.ID]
		switch job.State {
		case domain.JobRunning:
			if len(claimsForJob) == 0 {
				s.finishJob(ctx, job, domain.JobOrphaned, "找不到对应容器")
				continue
			}
			if allExited(claimsForJob) {
				to := domain.JobSucceeded
				if anyFailed(claimsForJob) {
					to = domain.JobFailed
				}
				s.finishJob(ctx, job, to, "容器已退出")
				continue
			}
			if _, isDrift := drifted[job.ID]; isDrift {
				_ = s.store.TransitionJob(ctx, job.ID, domain.JobDrifted)
				s.events.Publish("job", job)
			}
		case domain.JobPaused:
			if len(claimsForJob) == 0 {
				s.finishJob(ctx, job, domain.JobOrphaned, "暂停后找不到对应容器")
			} else if allExited(claimsForJob) {
				s.finishJob(ctx, job, domain.JobFailed, "暂停任务容器已退出")
			}
		case domain.JobStopping:
			if len(claimsForJob) == 0 || allExited(claimsForJob) {
				s.finishJob(ctx, job, domain.JobCanceled, "已停止")
			}
		case domain.JobDrifted, domain.JobDegraded:
			if len(claimsForJob) == 0 {
				s.finishJob(ctx, job, domain.JobOrphaned, "对账后容器消失")
			} else if allExited(claimsForJob) {
				s.finishJob(ctx, job, domain.JobFailed, "漂移任务容器已退出")
			}
		}
	}
	go s.restoreMIGLayouts(ctx)
}

func (s *Server) reconcileHostJob(ctx context.Context, job domain.Job) {
	attempt, err := s.store.LatestAttempt(ctx, job.ID)
	if err != nil || attempt.PID <= 0 {
		if job.State == domain.JobRunning || job.State == domain.JobPaused {
			s.finishJob(ctx, job, domain.JobFailed, "找不到主机进程")
		}
		return
	}
	status, err := s.agent.HostJobStatus(ctx, attempt.PID)
	if err != nil || status.Alive || !status.Exited {
		return
	}
	if status.ExitCode == 0 {
		s.finishJob(ctx, job, domain.JobSucceeded, "")
		return
	}
	s.finishJob(ctx, job, domain.JobFailed, fmt.Sprintf("主机进程已退出，退出码 %d", status.ExitCode))
}

func (s *Server) finishJob(ctx context.Context, job domain.Job, to domain.JobState, reason string) {
	if err := s.store.TransitionJob(ctx, job.ID, to); err != nil {
		return
	}
	if to == domain.JobSucceeded {
		_ = s.store.SetJobLastError(ctx, job.ID, "")
	} else {
		_ = s.store.SetJobLastError(ctx, job.ID, reason)
	}
	_ = s.store.ReleaseAllocations(ctx, job.ID)
	if attempt, err := s.store.LatestAttempt(ctx, job.ID); err == nil {
		_ = s.store.FinishAttempt(ctx, attempt.ID, string(to), store.RuntimeFromAttempt(attempt))
		_ = s.agent.CloseHeartbeat(ctx, attempt.ID)
	}
	_, _ = s.notifier.Publish(ctx, job.OwnerID, severityFor(to), "任务 "+string(to), job.Name+": "+reason)
	s.events.Publish("job", job.ID)
}

func (s *Server) metricsLoop(ctx context.Context) {
	interval := s.cfg.SampleInterval()
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var ticks int
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			snapshot, err := s.agent.HostMetrics(ctx)
			if err != nil {
				continue
			}
			s.events.Publish("metrics", snapshot)
			ticks++
			if ticks%5 == 0 {
				_ = s.store.InsertMetricSnapshot(ctx, "host", "local", snapshot)
				s.recordJobMetrics(ctx, snapshot)
			}
			if ticks%30 == 0 {
				s.rollupMetrics(ctx)
				_ = s.store.PruneMetrics(ctx, s.cfg.Retention.RawMetricDays, s.cfg.Retention.RollupMetricDays)
			}
		}
	}
}

func (s *Server) recordJobMetrics(ctx context.Context, snapshot domain.HostMetricSnapshot) {
	jobs, err := s.store.ListJobsByState(ctx, domain.JobRunning)
	if err != nil {
		return
	}
	for _, job := range jobs {
		attempt, err := s.store.LatestAttempt(ctx, job.ID)
		if err != nil || len(attempt.ContainerIDs) == 0 {
			continue
		}
		allocs, err := s.store.AllocationsForJob(ctx, job.ID)
		if err != nil {
			continue
		}
		metric := domain.JobMetricSnapshot{SampledAt: snapshot.SampledAt, CPUPercentByID: map[int]float64{}}
		complete := true
		for _, containerID := range attempt.ContainerIDs {
			containerMetric, err := s.agent.ContainerMetrics(ctx, containerID)
			if err != nil {
				complete = false
				break
			}
			metric.Containers = append(metric.Containers, containerMetric)
			metric.MemoryUsedBytes += containerMetric.MemoryUsedBytes
			if !domain.MemoryLimitUnset(containerMetric.MemoryLimitBytes) {
				metric.MemoryLimitBytes += containerMetric.MemoryLimitBytes
			}
			metric.MemoryFailCount += containerMetric.MemoryFailCount
			metric.OOMUnder = metric.OOMUnder || containerMetric.OOMUnder
			metric.BlockIOReadBytes += containerMetric.BlockIOReadBytes
			metric.BlockIOWriteBytes += containerMetric.BlockIOWriteBytes
			for id, percent := range containerMetric.CPUPercentByID {
				metric.CPUPercentByID[id] += percent
			}
		}
		if !complete {
			continue
		}
		if domain.MemoryLimitUnset(metric.MemoryLimitBytes) {
			metric.MemoryLimitBytes = snapshot.MemoryTotalBytes
		}
		metric.GPUs = filterJobGPUs(snapshot.GPUs, allocs)
		_ = s.store.InsertMetricSnapshot(ctx, "job", job.ID, metric)
	}
}

func filterJobGPUs(gpus []domain.GPUMetric, allocs []domain.Allocation) []domain.GPUMetric {
	gpuOK := map[string]struct{}{}
	for _, alloc := range allocs {
		if alloc.ResourceType == "gpu" {
			gpuOK[alloc.ResourceID] = struct{}{}
		}
	}
	filtered := make([]domain.GPUMetric, 0)
	for _, gpu := range gpus {
		if _, ok := gpuOK[gpu.UUID]; ok {
			filtered = append(filtered, gpu)
		}
	}
	return filtered
}

func (s *Server) rollupMetrics(ctx context.Context) {
	since := time.Now().UTC().Add(-time.Minute)
	snapshots, err := s.store.RecentHostSnapshots(ctx, since)
	if err != nil || len(snapshots) == 0 {
		return
	}
	bucket := since.Truncate(time.Minute).Format(time.RFC3339)
	_ = s.store.InsertMetricRollup(ctx, "host", "local", bucket, snapshots[len(snapshots)-1])
}

func allExited(claims []domain.ContainerClaim) bool {
	if len(claims) == 0 {
		return false
	}
	for _, claim := range claims {
		state := strings.ToLower(claim.State)
		if state == "running" || state == "created" || state == "restarting" || state == "paused" {
			return false
		}
	}
	return true
}

func anyFailed(claims []domain.ContainerClaim) bool {
	for _, claim := range claims {
		if claim.ExitCode != 0 {
			return true
		}
	}
	return false
}

func severityFor(state domain.JobState) string {
	switch state {
	case domain.JobSucceeded:
		return "info"
	case domain.JobCanceled:
		return "warning"
	default:
		return "error"
	}
}

func itoa(value int) string { return strconv.Itoa(value) }

func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeProblem(w, 500, "Streaming unavailable", "")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	ch := s.events.Subscribe()
	defer s.events.Unsubscribe(ch)
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case now := <-ticker.C:
			_, _ = w.Write([]byte("event: keepalive\ndata: {\"at\":\"" + now.UTC().Format(time.RFC3339) + "\"}\n\n"))
			flusher.Flush()
		case event := <-ch:
			payload, _ := json.Marshal(event)
			_, _ = w.Write([]byte("event: " + event.Type + "\ndata: " + string(payload) + "\n\n"))
			flusher.Flush()
		}
	}
}

func (s *Server) streamLogs(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil {
		writeProblem(w, 404, "Job not found", "")
		return
	}
	if !canAccessJob(identityFrom(r.Context()), job) {
		writeProblem(w, 403, "Forbidden", "")
		return
	}
	attempt, err := s.store.LatestAttempt(r.Context(), job.ID)
	if err != nil {
		writeProblem(w, 409, "No runtime logs", "")
		return
	}
	if attempt.Kind == "host" && attempt.PID > 0 {
		reader, err := s.agent.HostLogs(r.Context(), attempt.PID)
		if err != nil {
			writeProblem(w, 503, "Logs unavailable", err.Error())
			return
		}
		defer reader.Close()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		flusher, _ := w.(http.Flusher)
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := strings.ReplaceAll(scanner.Text(), "\r", "")
			if _, err := w.Write([]byte("data: " + line + "\n\n")); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		return
	}
	if len(attempt.ContainerIDs) == 0 {
		writeProblem(w, 409, "No runtime logs", "")
		return
	}
	var containerID string
	for _, id := range attempt.ContainerIDs {
		containerID = id
		break
	}
	reader, err := s.agent.Logs(r.Context(), containerID, true)
	if err != nil {
		writeProblem(w, 503, "Logs unavailable", err.Error())
		return
	}
	defer reader.Close()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, _ := w.(http.Flusher)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.ReplaceAll(scanner.Text(), "\r", "")
		if _, err := w.Write([]byte("data: " + line + "\n\n")); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) && r.Context().Err() == nil {
		s.log.Error("log stream", "error", err)
	}
}

func (s *Server) jobMetrics(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil {
		writeProblem(w, 404, "Job not found", "")
		return
	}
	if !canAccessJob(identityFrom(r.Context()), job) {
		writeProblem(w, 403, "Forbidden", "")
		return
	}
	items, err := s.store.ListJobMetrics(r.Context(), job.ID, 120)
	if err != nil {
		writeProblem(w, 500, "Metrics unavailable", err.Error())
		return
	}
	if items == nil {
		items = []json.RawMessage{}
	}
	writeJSON(w, 200, items)
}
