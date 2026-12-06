package plan_test

import (
	"strings"
	"testing"

	"plan-unifier/plan"
)

func TestValidateGraph(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*plan.Plan)
	}{
		{"valid", "", func(*plan.Plan) {}},
		{"dangling edge", "invalid edge", func(p *plan.Plan) { p.Edges[0].To = "missing" }},
		{"cycle", "cycle", func(p *plan.Plan) { p.Edges[0].To = "n1" }},
		{"unreachable", "unreachable", func(p *plan.Plan) { p.Edges = nil }},
		{"overlapping variants", "multiple variants", func(p *plan.Plan) {
			p.Variants = append(p.Variants, plan.Variant{ID: "v2", Role: "rejected", Roots: []string{"n2"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := plan.Plan{
				SchemaVersion: plan.SchemaVersion,
				Source:        plan.Source{DBMS: "test", Format: "json"},
				Variants:      []plan.Variant{{ID: "v1", Role: "selected", Roots: []string{"n1"}}},
				Nodes: []plan.Node{
					{ID: "n1", Kind: plan.Sort, NativeName: "sort", Path: "$"},
					{ID: "n2", Kind: plan.Scan, NativeName: "scan", Path: "$/input"},
				},
				Edges: []plan.Edge{{ID: "e1", From: "n1", To: "n2", Kind: plan.Input}},
			}
			tc.change(&p)
			err := p.Validate()
			if tc.want == "" && err != nil ||
				tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}
