package controller

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"gpu-scheduler/internal/domain"
	"gpu-scheduler/internal/store"
)

func (s *Server) actOnJob(w http.ResponseWriter, r *http.Request) {
	identity := identityFrom(r.Context())
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil {
		writeProblem(w, 404, "Job not found", "")
		return
	}
	if !canManageJob(identity, job) {
		writeProblem(w, 403, "Forbidden", "")
		return
	}
	action := r.PathValue("action")
	var actErr error
	switch action {
	case "start":
		actErr = s.startJob(r.Context(), job)
	case "pause":
		actErr = s.pauseJob(r.Context(), job)
	case "freeze":
		actErr = s.freezeJob(r.Context(), job)
	case "resume":
		actErr = s.resumeJob(r.Context(), job)
	case "stop":
		actErr = s.destroyJob(r.Context(), job)
	case "cancel":
		actErr = s.cancelJob(r.Context(), job)
	case "retry":
		actErr = s.retryJob(r.Context(), job)
	default:
		writeProblem(w, 422, "Unknown action", action)
		return
	}
	if actErr != nil {
		writeProblem(w, 409, "Action conflict", actErr.Error())
		return
	}
	_ = s.store.InsertAudit(r.Context(), identity.UserID, "job."+action, "job", job.ID, action)
	s.events.Publish("job", job.ID)
	if action == "stop" {
		writeJSON(w, 202, map[string]any{"id": job.ID, "deleted": true})
		return
	}
	updated, _ := s.store.GetJob(r.Context(), job.ID)
	writeJSON(w, 202, updated)
}

func (s *Server) startJob(ctx context.Context, job domain.Job) error {
	if job.State != domain.JobQueued {
		return domain.ValidateTransition(job.State, domain.JobReserved)
	}
	topology, availability, err := s.availabilityForSpec(ctx, job.Spec)
	if err != nil {
		return err
	}
	result, err := s.reservations.Promote(ctx, job, topology, availability)
	if err != nil {
		return err
	}
	go s.execute(context.Background(), result)
	return nil
}

func (s *Server) cancelJob(ctx context.Context, job domain.Job) error {
	switch job.State {
	case domain.JobQueued, domain.JobReserved, domain.JobOrphaned, domain.JobFrozen:
		if err := s.store.TransitionJob(ctx, job.ID, domain.JobCanceled); err != nil {
			return err
		}
		_ = s.store.SetJobLastError(ctx, job.ID, "已取消")
		_ = s.store.ReleaseAllocations(ctx, job.ID)
		return nil
	case domain.JobCreating, domain.JobStarting:
		if attempt, err := s.store.LatestAttempt(ctx, job.ID); err == nil {
			_ = s.agent.RemoveAttempt(ctx, attempt.ID)
			_ = s.store.FinishAttempt(ctx, attempt.ID, "CANCELED", store.RuntimeFromAttempt(attempt))
		}
		if err := s.store.TransitionJob(ctx, job.ID, domain.JobCanceled); err != nil {
			return err
		}
		_ = s.store.SetJobLastError(ctx, job.ID, "已取消")
		_ = s.store.ReleaseAllocations(ctx, job.ID)
		return nil
	case domain.JobRunning, domain.JobPaused, domain.JobFreezing, domain.JobDrifted, domain.JobDegraded, domain.JobStopping:
		return s.stopJob(ctx, job, domain.JobCanceled)
	default:
		return domain.ValidateTransition(job.State, domain.JobCanceled)
	}
}

func (s *Server) stopJob(ctx context.Context, job domain.Job, terminal domain.JobState) error {
	if job.State != domain.JobStopping {
		if err := s.store.TransitionJob(ctx, job.ID, domain.JobStopping); err != nil {
			return err
		}
	}
	attempt, err := s.store.LatestAttempt(ctx, job.ID)
	if err == nil && len(attempt.ContainerIDs) > 0 {
		timeout := job.Spec.StopGraceSeconds
		if timeout <= 0 {
			timeout = 30
		}
		if stopErr := s.agent.Stop(ctx, store.RuntimeFromAttempt(attempt), timeout); stopErr != nil {
			s.log.Error("stop workload", "job_id", job.ID, "error", stopErr)
		}
		_ = s.agent.RemoveAttempt(ctx, attempt.ID)
		_ = s.store.FinishAttempt(ctx, attempt.ID, string(terminal), store.RuntimeFromAttempt(attempt))
	}
	if err := s.store.TransitionJob(ctx, job.ID, terminal); err != nil {
		return err
	}
	_ = s.store.SetJobLastError(ctx, job.ID, "已停止")
	_ = s.store.ReleaseAllocations(ctx, job.ID)
	_, _ = s.notifier.Publish(ctx, job.OwnerID, "warning", "任务已停止", job.Name)
	return nil
}

func (s *Server) retryJob(ctx context.Context, job domain.Job) error {
	if err := s.store.TransitionJob(ctx, job.ID, domain.JobQueued); err != nil {
		return err
	}
	_ = s.store.SetJobLastError(ctx, job.ID, "")
	_ = s.store.ResetBypass(ctx, job.ID)
	go s.dispatchQueue(context.Background())
	return nil
}

func (s *Server) pauseJob(ctx context.Context, job domain.Job) error {
	switch job.State {
	case domain.JobRunning, domain.JobDrifted, domain.JobDegraded:
	default:
		return domain.ValidateTransition(job.State, domain.JobPaused)
	}
	if err := s.forEachJobContainer(ctx, job.ID, s.agent.PauseContainer); err != nil {
		return err
	}
	return s.store.TransitionJob(ctx, job.ID, domain.JobPaused)
}

func (s *Server) resumeJob(ctx context.Context, job domain.Job) error {
	if job.State == domain.JobFrozen {
		if err := s.store.TransitionJob(ctx, job.ID, domain.JobQueued); err != nil {
			return err
		}
		_ = s.store.SetJobLastError(ctx, job.ID, "")
		_ = s.store.ResetBypass(ctx, job.ID)
		go s.dispatchQueue(context.Background())
		return nil
	}
	if job.State != domain.JobPaused {
		return domain.ValidateTransition(job.State, domain.JobRunning)
	}
	if err := s.forEachJobContainer(ctx, job.ID, s.agent.UnpauseContainer); err != nil {
		return err
	}
	return s.store.TransitionJob(ctx, job.ID, domain.JobRunning)
}

// freezeJob 停掉容器并释放 GPU、CPU 和内存占用。任务配置保留为已冻结，继续时重新排队开容器。
func (s *Server) freezeJob(ctx context.Context, job domain.Job) error {
	switch job.State {
	case domain.JobRunning, domain.JobDrifted, domain.JobDegraded, domain.JobPaused, domain.JobFreezing:
	default:
		return domain.ValidateTransition(job.State, domain.JobFreezing)
	}
	if job.State != domain.JobFreezing {
		if err := s.store.TransitionJob(ctx, job.ID, domain.JobFreezing); err != nil {
			return err
		}
	}
	attempt, err := s.store.LatestAttempt(ctx, job.ID)
	if err != nil && !store.IsNotFound(err) {
		return err
	}
	if err == nil && len(attempt.ContainerIDs) > 0 {
		if err := s.stopFrozenContainers(ctx, job, attempt); err != nil {
			_ = s.store.SetJobLastError(ctx, job.ID, err.Error())
			return err
		}
		if err := s.agent.RemoveAttempt(ctx, attempt.ID); err != nil {
			_ = s.store.SetJobLastError(ctx, job.ID, err.Error())
			return err
		}
		_ = s.store.FinishAttempt(ctx, attempt.ID, string(domain.JobFrozen), store.RuntimeFromAttempt(attempt))
		_ = s.agent.CloseHeartbeat(ctx, attempt.ID)
	}
	if err := s.store.ReleaseAllocations(ctx, job.ID); err != nil {
		return err
	}
	current, err := s.store.GetJob(ctx, job.ID)
	if err != nil {
		return err
	}
	if current.State == domain.JobFrozen {
		return nil
	}
	if err := s.store.TransitionJob(ctx, job.ID, domain.JobFrozen); err != nil {
		if current, getErr := s.store.GetJob(ctx, job.ID); getErr == nil && current.State == domain.JobFrozen {
			return nil
		}
		return err
	}
	_ = s.store.SetJobLastError(ctx, job.ID, "")
	_, _ = s.notifier.Publish(ctx, job.OwnerID, "info", "任务已冻结", job.Name)
	return nil
}

func (s *Server) stopFrozenContainers(ctx context.Context, job domain.Job, attempt domain.JobAttempt) error {
	claims, err := s.agent.Claims(ctx)
	if err != nil {
		return err
	}
	live := false
	for _, claim := range claims {
		if claim.ManagedJobID != job.ID {
			continue
		}
		switch strings.ToLower(claim.State) {
		case "running", "paused", "restarting", "created":
			live = true
			if strings.ToLower(claim.State) == "paused" {
				if err := s.agent.UnpauseContainer(ctx, claim.ContainerID); err != nil {
					return err
				}
			}
		}
	}
	if !live {
		return nil
	}
	timeout := job.Spec.StopGraceSeconds
	if timeout <= 0 {
		timeout = 30
	}
	return s.agent.Stop(ctx, store.RuntimeFromAttempt(attempt), timeout)
}

func (s *Server) destroyJob(ctx context.Context, job domain.Job) error {
	if attempt, err := s.store.LatestAttempt(ctx, job.ID); err == nil {
		if len(attempt.ContainerIDs) > 0 {
			timeout := job.Spec.StopGraceSeconds
			if timeout <= 0 {
				timeout = 30
			}
			if stopErr := s.agent.Stop(ctx, store.RuntimeFromAttempt(attempt), timeout); stopErr != nil {
				s.log.Error("stop workload", "job_id", job.ID, "error", stopErr)
			}
		}
		_ = s.agent.RemoveAttempt(ctx, attempt.ID)
		_ = s.agent.CloseHeartbeat(ctx, attempt.ID)
	}
	_ = s.store.ReleaseAllocations(ctx, job.ID)
	if err := s.store.DeleteJob(ctx, job.ID); err != nil {
		return err
	}
	_, _ = s.notifier.Publish(ctx, job.OwnerID, "warning", "任务已删除", job.Name)
	return nil
}

func (s *Server) forEachJobContainer(ctx context.Context, jobID string, fn func(context.Context, string) error) error {
	attempt, err := s.store.LatestAttempt(ctx, jobID)
	if err != nil {
		return err
	}
	if len(attempt.ContainerIDs) == 0 {
		return fmt.Errorf("job %s has no containers", jobID)
	}
	for _, id := range attempt.ContainerIDs {
		if err := fn(ctx, id); err != nil {
			return err
		}
	}
	return nil
}
