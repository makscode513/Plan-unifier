package plan

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// WriteTree displays the unified graph using only the public model.
func WriteTree(out io.Writer, p Plan, includeRejected bool) error {
	if err := p.Validate(); err != nil {
		return err
	}
	nodes := make(map[string]Node)
	children := make(map[string][]Edge)
	metrics := make(map[Ref][]Metric)
	extensions := make(map[Ref]int)
	for _, n := range p.Nodes {
		nodes[n.ID] = n
	}
	for _, e := range p.Edges {
		children[e.From] = append(children[e.From], e)
	}
	for _, edges := range children {
		sort.SliceStable(edges, func(i, j int) bool {
			return edges[i].Kind == edges[j].Kind && edges[i].Position < edges[j].Position ||
				edges[i].Kind < edges[j].Kind
		})
	}
	for _, m := range p.Metrics {
		metrics[m.Target] = append(metrics[m.Target], m)
	}
	for _, x := range p.Extensions {
		extensions[x.Target]++
	}

	var s strings.Builder
	writeMetrics := func(indent string, ref Ref) {
		for _, m := range metrics[ref] {
			fmt.Fprintf(&s, "%s%s/%s = %s %s [%s, %s, %s, %s]\n", indent, m.Kind, m.Object, m.Value,
				m.Unit, m.Scope, m.Phase, m.ValueKind, m.Accounting)
		}
	}
	seen := make(map[string]bool)
	var visit func(string, string, string)
	visit = func(id, indent, label string) {
		if seen[id] {
			fmt.Fprintf(&s, "%s%s%s (see above)\n", indent, label, id)
			return
		}
		seen[id] = true
		n := nodes[id]
		fmt.Fprintf(&s, "%s%s%s %s (%s)", indent, label, id, n.Kind, n.NativeName)
		if a := n.Access; a != nil {
			for _, entry := range [][2]string{{"source", a.Source}, {"method", a.Method}, {"index", a.Index}} {
				if entry[1] != "" {
					fmt.Fprintf(&s, " %s=%q", entry[0], entry[1])
				}
			}
			if a.Covering != nil {
				fmt.Fprintf(&s, " covering=%t", *a.Covering)
			}
		}
		if n.Join != nil {
			fmt.Fprintf(&s, " join=%s algorithm=%s", n.Join.Type, n.Join.Algorithm)
		}
		if n.Limit != nil {
			fmt.Fprintf(&s, " limit=%s", *n.Limit)
		}
		if count := extensions[NodeRef(id)]; count != 0 {
			fmt.Fprintf(&s, " extensions=%d", count)
		}
		s.WriteByte('\n')
		for _, k := range n.OrderBy {
			fmt.Fprintf(&s, "%s  order=%q %s\n", indent, k.Expression, k.Direction)
		}
		for _, predicate := range n.Predicates {
			fmt.Fprintf(&s, "%s  %s=%s\n", indent, predicate.Role, predicate.Value)
		}
		writeMetrics(indent+"  ", NodeRef(id))
		for _, e := range children[id] {
			prefix := fmt.Sprintf("%s[%d]", e.Kind, e.Position)
			if e.Role != "" {
				prefix += "/" + e.Role
			}
			if e.Correlated != nil {
				prefix += fmt.Sprintf(" (correlated=%t)", *e.Correlated)
			}
			visit(e.To, indent+"  ", prefix+": ")
		}
	}
	writeMetrics("", PlanRef())
	for _, v := range p.Variants {
		if v.Role == "rejected" && !includeRejected {
			continue
		}
		fmt.Fprintf(&s, "%s %s\n", v.Role, v.ID)
		writeMetrics("  ", VariantRef(v.ID))
		for _, root := range v.Roots {
			visit(root, "  ", "")
		}
	}
	_, err := io.WriteString(out, s.String())
	return err
}
