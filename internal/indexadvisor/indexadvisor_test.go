package indexadvisor

import (
	"reflect"
	"testing"
)

func TestColumnSets(t *testing.T) {
	conds := []condition{{"status", true}, {"customer_id", true}, {"created_at", false}}
	got := columnSets(conds, map[string]float64{"status": 3, "customer_id": 5000, "created_at": 40000})
	want := [][]string{
		{"customer_id"},
		{"customer_id", "status"},
		{"customer_id", "status", "created_at"},
		{"created_at"},
		{"status"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := columnSets([]condition{{"t", false}}, nil); !reflect.DeepEqual(got, [][]string{{"t"}}) {
		t.Errorf("range only: %v", got)
	}
}

func TestPick(t *testing.T) {
	c := func(cost float64, used bool, columns ...string) Candidate {
		return Candidate{Columns: columns, Cost: cost, Used: used}
	}
	for _, tc := range []struct {
		name       string
		candidates []Candidate
		want       []string
	}{
		{"cheapest", []Candidate{c(50, true, "a"), c(20, true, "b")}, []string{"b"}},
		{"narrow unless clearly worse", []Candidate{c(4, true, "a"), c(1, true, "a", "b")}, []string{"a"}},
		{"wide when clearly better", []Candidate{c(20, true, "a"), c(5, true, "a", "b")}, []string{"a", "b"}},
		{"unused", []Candidate{c(20, false, "a")}, nil},
		{"too little gained", []Candidate{c(85, true, "a")}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			if b := pick(tc.candidates, 100); b != nil {
				got = b.Columns
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSearchPath(t *testing.T) {
	got := searchPath([]string{"shop.orders", "public.v*", "pg_catalog.pg_class", "shop.items", `Odd"One.t`, "bare"})
	if want := `"shop", "public", "Odd""One"`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
