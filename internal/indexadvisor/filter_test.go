package indexadvisor

import (
	"reflect"
	"testing"
)

func TestConditions(t *testing.T) {
	eq := func(c string) condition { return condition{c, true} }
	rng := func(c string) condition { return condition{c, false} }
	for _, tc := range []struct {
		name, filter, alias string
		want                []condition
	}{
		{"one equality", `(o.customer_id = $1)`, "o", []condition{eq("customer_id")}},
		{"and", `((a.abalance <> 0) AND (a.bid = $1))`, "a", []condition{eq("bid")}},
		{"three", `((o.status = 'open'::text) AND (o.customer_id = $1) AND (o.created_at > (now() - '1 day'::interval)))`, "o",
			[]condition{eq("status"), eq("customer_id"), rng("created_at")}},
		{"nested and", `((o.a = 1) AND ((o.b = 2) AND (o.c = 3)))`, "o", []condition{eq("a"), eq("b"), eq("c")}},
		{"varchar", `((o.email)::text = $1)`, "o", []condition{eq("email")}},
		{"any", `(o.id = ANY ('{1,2}'::integer[]))`, "o", []condition{eq("id")}},
		{"is null", `(o.deleted_at IS NULL)`, "o", []condition{eq("deleted_at")}},
		{"is not null", `(o.deleted_at IS NOT NULL)`, "o", nil},
		{"constant first", `($1 = o.id)`, "o", []condition{eq("id")}},
		{"range twice", `((o.t >= $1) AND (o.t < $2))`, "o", []condition{rng("t")}},
		{"equality replaces range", `((o.t >= $1) AND (o.t = $2))`, "o", []condition{eq("t")}},
		{"or", `((o.a = 1) OR (o.b = 2))`, "o", nil},
		{"or inside and", `((o.c = 3) AND ((o.a = 1) OR (o.b = 2)))`, "o", []condition{eq("c")}},
		{"function of the column", `(lower(o.email) = $1)`, "o", nil},
		{"arithmetic on the column", `((o.a + 1) = $1)`, "o", nil},
		{"like", `(o.name ~~ 'x%'::text)`, "o", nil},
		{"column of the same table", `(o.a = o.b)`, "o", nil},
		{"column of the same table in an expression", `(o.a = (o.b + 1))`, "o", nil},
		{"other alias", `(x.a = 1)`, "o", nil},
		{"alias that ends the same", `(o.a = (xo.b + 1))`, "o", []condition{eq("a")}},
		{"quoted names", `("Order"."Customer Id" = $1)`, "Order", []condition{eq("Customer Id")}},
		{"AND and parenthesis inside a string", `((o.a = 'x) AND (y'::text) AND (o.b = 'it''s'::text))`, "o",
			[]condition{eq("a"), eq("b")}},
		{"boolean column", `o.active`, "o", nil},
		{"empty", ``, "o", nil},
		{"unbalanced", `((o.a = 1`, "o", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := conditions(tc.filter, tc.alias); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("conditions(%s) = %v, want %v", tc.filter, got, tc.want)
			}
		})
	}
}
