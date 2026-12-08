package queue

import (
	"sort"

	"gpu-scheduler/internal/domain"
)

// GPUClaim 是排队任务里的一份显卡需求，Eligible 只含它现在用得上的空闲卡。
type GPUClaim struct {
	Needs    int
	Eligible []string
}

// Waiting 是一条排队任务。同优先级按 CreatedAt 排，优先级数值更小的更优先。
type Waiting struct {
	ID        string
	Priority  domain.Priority
	CreatedAt int64
	Claims    []GPUClaim
}

// Pick 按优先级、再按提交时间挑选下一个能开跑的任务。
// 同一优先级里，前面的人卡不够时，后面卡够的可以先上。
// 这一档都上不了时，把他们还差的空闲卡留下来，低优先级只能用剩下的。
// reserved 是留给更高优先级的卡，调用方启动选中任务时不能再分这些卡。
func Pick(waiting []Waiting, fits func(id string, reserved []string) bool) (id string, reserved []string, ok bool) {
	ordered := append([]Waiting(nil), waiting...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Priority != ordered[j].Priority {
			return ordered[i].Priority < ordered[j].Priority
		}
		return ordered[i].CreatedAt < ordered[j].CreatedAt
	})
	held := make([]string, 0)
	for start := 0; start < len(ordered); {
		priority := ordered[start].Priority
		end := start + 1
		for end < len(ordered) && ordered[end].Priority == priority {
			end++
		}
		band := ordered[start:end]
		for _, job := range band {
			if fits(job.ID, held) {
				return job.ID, append([]string(nil), held...), true
			}
		}
		for _, job := range band {
			held = append(held, reserveClaims(job.Claims, held)...)
		}
		start = end
	}
	return "", nil, false
}

// ReserveGPUs 在空闲卡少于需求时，把这些空闲卡全部留下来。卡已经够数时不留。
func ReserveGPUs(needs int, eligible []string) []string {
	if needs <= 0 || len(eligible) == 0 || len(eligible) >= needs {
		return nil
	}
	return append([]string(nil), eligible...)
}

func reserveClaims(claims []GPUClaim, already []string) []string {
	held := make(map[string]struct{}, len(already))
	for _, id := range already {
		held[id] = struct{}{}
	}
	extra := make([]string, 0)
	for _, claim := range claims {
		free := make([]string, 0, len(claim.Eligible))
		for _, id := range claim.Eligible {
			if _, ok := held[id]; ok {
				continue
			}
			free = append(free, id)
		}
		for _, id := range ReserveGPUs(claim.Needs, free) {
			if _, ok := held[id]; ok {
				continue
			}
			held[id] = struct{}{}
			extra = append(extra, id)
		}
	}
	return extra
}
