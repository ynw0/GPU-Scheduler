package queue

import (
	"testing"

	"gpu-scheduler/internal/domain"
)

func TestPickBackfillsSamePriority(t *testing.T) {
	id, _, ok := Pick([]Waiting{
		{ID: "large", Priority: domain.PriorityNormal, CreatedAt: 1, Claims: []GPUClaim{{Needs: 2, Eligible: []string{"g0"}}}},
		{ID: "small", Priority: domain.PriorityNormal, CreatedAt: 2, Claims: []GPUClaim{{Needs: 1, Eligible: []string{"g0"}}}},
	}, func(id string, _ []string) bool {
		return id == "small"
	})
	if !ok || id != "small" {
		t.Fatalf("got %q, ok=%v", id, ok)
	}
}

func TestPickHoldsCardsForHigherPriority(t *testing.T) {
	id, reserved, ok := Pick([]Waiting{
		{ID: "high", Priority: domain.PriorityHigh, CreatedAt: 1, Claims: []GPUClaim{{Needs: 2, Eligible: []string{"g0"}}}},
		{ID: "low", Priority: domain.PriorityNormal, CreatedAt: 2, Claims: []GPUClaim{{Needs: 1, Eligible: []string{"g0"}}}},
	}, func(id string, reserved []string) bool {
		if id == "high" {
			return false
		}
		return len(reserved) == 0
	})
	if ok {
		t.Fatalf("expected the free card to stay with the higher priority job, got %q reserved=%v", id, reserved)
	}
}

func TestPickBackfillsWhenHigherPriorityIsNotShortOfCards(t *testing.T) {
	id, reserved, ok := Pick([]Waiting{
		{ID: "high", Priority: domain.PriorityHigh, CreatedAt: 1, Claims: []GPUClaim{{Needs: 1, Eligible: []string{"g0", "g1"}}}},
		{ID: "low", Priority: domain.PriorityNormal, CreatedAt: 2, Claims: []GPUClaim{{Needs: 1, Eligible: []string{"g0", "g1"}}}},
	}, func(id string, reserved []string) bool {
		return id == "low" && len(reserved) == 0
	})
	if !ok || id != "low" || len(reserved) != 0 {
		t.Fatalf("got %q reserved=%v ok=%v", id, reserved, ok)
	}
}

func TestPickPrefersHigherPriorityThatFits(t *testing.T) {
	id, _, ok := Pick([]Waiting{
		{ID: "late-high", Priority: domain.PriorityHigh, CreatedAt: 5, Claims: []GPUClaim{{Needs: 1, Eligible: []string{"g0"}}}},
		{ID: "early-low", Priority: domain.PriorityNormal, CreatedAt: 1, Claims: []GPUClaim{{Needs: 1, Eligible: []string{"g0"}}}},
	}, func(string, []string) bool { return true })
	if !ok || id != "late-high" {
		t.Fatalf("got %q, ok=%v", id, ok)
	}
}
