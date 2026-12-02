package collector

import (
	"maps"
	"slices"
	"testing"
)

func TestParseGroupBy(t *testing.T) {
	got, err := ParseGroupBy(" application_name , comment.route,comment.service ")
	if err != nil {
		t.Fatal(err)
	}
	want := []GroupField{{Label: "application_name"}, {Label: "route", CommentKey: "route"}, {Label: "service", CommentKey: "service"}}
	if !slices.Equal(got, want) {
		t.Errorf("ParseGroupBy = %+v, want %+v", got, want)
	}
	if got, err := ParseGroupBy(""); err != nil || len(got) != 0 {
		t.Errorf(`ParseGroupBy("") = %v, %v; want none`, got, err)
	}
	for _, bad := range []string{
		"client_ip",           // not a supported field
		"comment.traceparent", // unbounded
		"comment.my-key",      // not a label name
		"comment.datname",     // clashes with the datname label
		"comment.route,comment.route",
		"comment.__name", // reserved label prefix
	} {
		if _, err := ParseGroupBy(bad); err == nil {
			t.Errorf("ParseGroupBy(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseComments(t *testing.T) {
	tests := []struct {
		in   string
		want map[string]string
	}{
		{"", map[string]string{}},
		{"/* plain text */", map[string]string{}},
		{
			// As written by sqlcommenter: URL-encoded values.
			"/*controller='index',framework='django%3A4.2',route='%2Fpolls%2F'*/",
			map[string]string{"controller": "index", "framework": "django:4.2", "route": "/polls/"},
		},
		{`/*app='it\'s'*/`, map[string]string{"app": "it's"}},
		{"/* a='1' */, /* a='2' */", map[string]string{"a": "2"}},
	}
	for _, tt := range tests {
		if got := parseComments(tt.in); !maps.Equal(got, tt.want) {
			t.Errorf("parseComments(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// TestWorkloadEvictFreesSlot checks an idle group frees its slot for a
// new group, while __other__ keeps its count.
func TestWorkloadEvictFreesSlot(t *testing.T) {
	w := newWorkloadTotals([]GroupField{{Label: "application_name"}}, 1)
	w.add([]WorkloadStat{
		{Datname: "db", ApplicationName: "old", LastBucket: at(0), Calls: 1},
		{Datname: "db", ApplicationName: "late", LastBucket: at(0), Calls: 2},
	})
	w.evictIdle(at(30))
	w.add([]WorkloadStat{{Datname: "db", ApplicationName: "new", LastBucket: at(60), Calls: 3}})
	var got []string
	for _, s := range w.series() {
		got = append(got, s.labels[1])
	}
	if want := []string{otherGroup, "new"}; !slices.Equal(got, want) {
		t.Errorf("series = %v, want %v", got, want)
	}
	if w.other["db"].Calls != 2 {
		t.Errorf("__other__ calls = %d, want 2", w.other["db"].Calls)
	}
}
