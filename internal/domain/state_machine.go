package domain

import "fmt"

var allowedTransitions = map[JobState]map[JobState]struct{}{
	JobDraft:     {JobQueued: {}, JobReserved: {}, JobCanceled: {}},
	JobQueued:    {JobReserved: {}, JobCanceled: {}},
	JobReserved:  {JobCreating: {}, JobQueued: {}, JobFailed: {}, JobCanceled: {}},
	JobCreating:  {JobStarting: {}, JobFailed: {}, JobCanceled: {}},
	JobStarting:  {JobRunning: {}, JobFailed: {}, JobDegraded: {}, JobCanceled: {}},
	JobRunning:   {JobStopping: {}, JobPaused: {}, JobFreezing: {}, JobSucceeded: {}, JobFailed: {}, JobDrifted: {}, JobDegraded: {}},
	JobPaused:    {JobRunning: {}, JobFreezing: {}, JobStopping: {}, JobFailed: {}, JobOrphaned: {}},
	JobFreezing:  {JobFrozen: {}, JobStopping: {}},
	JobFrozen:    {JobQueued: {}, JobCanceled: {}},
	JobStopping:  {JobSucceeded: {}, JobFailed: {}, JobCanceled: {}},
	JobDrifted:   {JobRunning: {}, JobPaused: {}, JobFreezing: {}, JobStopping: {}, JobFailed: {}, JobOrphaned: {}},
	JobDegraded:  {JobRunning: {}, JobPaused: {}, JobFreezing: {}, JobStopping: {}, JobFailed: {}, JobOrphaned: {}},
	JobOrphaned:  {JobFailed: {}, JobCanceled: {}, JobQueued: {}},
	JobSucceeded: {},
	JobFailed:    {JobQueued: {}},
	JobCanceled:  {JobQueued: {}},
}

func ValidateTransition(from, to JobState) error {
	if _, ok := allowedTransitions[from][to]; !ok {
		return fmt.Errorf("job state transition %s -> %s is not allowed", from, to)
	}
	return nil
}
