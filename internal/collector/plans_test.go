package collector

import (
	"testing"
	"time"
)

func TestPlanShape(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		same bool
	}{
		{"numbers differ", "Index Cond: (id = 42)", "Index Cond: (id = 43)", true},
		{"strings differ", "Filter: (name = 'bob'::text)", "Filter: (name = 'it''s'::text)", true},
		{"decimals differ", "Filter: (price > 9.99)", "Filter: (price > 100)", true},
		{"scan type differs", "Index Scan using t_pkey on t", "Seq Scan on t", false},
		{"digits in names kept", "Index Scan using orders_2025_idx on t", "Index Scan using orders_2026_idx on t", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := planShape(tt.a) == planShape(tt.b); got != tt.same {
				t.Errorf("same shape = %v, want %v", got, tt.same)
			}
		})
	}
}

func TestAddPlansEvict(t *testing.T) {
	tt := newTotals()
	tt.add([]QueryStat{{QueryID: 1, LastBucket: at(60)}})
	tt.addPlans([]PlanStat{
		{QueryID: 1, Bucket: at(0), Plan: "Seq Scan on t", Calls: 1},
		{QueryID: 2, Bucket: at(60), Plan: "Seq Scan on u", Calls: 1},
	})
	tt.evictIdle(30 * time.Minute)
	if _, ok := tt.byPlan[queryKey{queryID: 1}]; ok {
		t.Error("query 1's plans were not evicted after an hour idle")
	}
	if _, ok := tt.byPlan[queryKey{queryID: 2}]; !ok {
		t.Error("query 2's plans were evicted while active")
	}
}
