package domain

import "testing"

func TestRetryFromFailedIsAllowed(t *testing.T) {
	if err := ValidateTransition(JobFailed, JobQueued); err != nil {
		t.Fatal(err)
	}
	if err := ValidateTransition(JobSucceeded, JobQueued); err == nil {
		t.Fatal("succeeded must remain terminal")
	}
}

func TestFreezeReleasesThenRequeues(t *testing.T) {
	if err := ValidateTransition(JobRunning, JobFreezing); err != nil {
		t.Fatal(err)
	}
	if err := ValidateTransition(JobPaused, JobFreezing); err != nil {
		t.Fatal(err)
	}
	if err := ValidateTransition(JobFreezing, JobFrozen); err != nil {
		t.Fatal(err)
	}
	if err := ValidateTransition(JobFrozen, JobQueued); err != nil {
		t.Fatal(err)
	}
	if err := ValidateTransition(JobFrozen, JobRunning); err == nil {
		t.Fatal("frozen job must be requeued before it can run")
	}
}
