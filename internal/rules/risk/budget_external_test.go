package risk_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/cottondesu/stateripple/internal/graph"
	"github.com/cottondesu/stateripple/internal/report"
	"github.com/cottondesu/stateripple/internal/rules/risk"
	"github.com/cottondesu/stateripple/internal/snapshot"
)

func staggerExternal(n, m int, kind string) snapshot.Snapshot {
	src := make([]string, n)
	for i := range src {
		src[i] = fmt.Sprintf("s%05d", i)
	}
	tgt := make([]string, m)
	for j := range tgt {
		tgt[j] = fmt.Sprintf("t%05d", j)
	}
	nodes := make([]graph.Node, 0, 3+n+m)
	for _, id := range []string{"d2", "d3", "x"} {
		nodes = append(nodes, graph.Node{ID: id, Kind: "x"})
	}
	for _, id := range src {
		nodes = append(nodes, graph.Node{ID: id, Kind: "x"})
	}
	for _, id := range tgt {
		nodes = append(nodes, graph.Node{ID: id, Kind: "x"})
	}
	edges := make([]graph.Edge, 0, 1+2*n+n*m)
	edges = append(edges, graph.Edge{From: "d3", To: "x", Kind: kind, Attenuation: 0})
	for _, s := range src {
		edges = append(edges,
			graph.Edge{From: "x", To: s, Kind: kind, Attenuation: 0},
			graph.Edge{From: "d2", To: s, Kind: kind, Attenuation: 0},
		)
	}
	for _, s := range src {
		for _, t := range tgt {
			edges = append(edges, graph.Edge{From: s, To: t, Kind: kind, Attenuation: 0})
		}
	}
	seeds := make([]snapshot.Seed, 0, n+2)
	for _, s := range src {
		seeds = append(seeds, snapshot.Seed{ID: s, Risk: 1, Reason: "seed"})
	}
	seeds = append(seeds,
		snapshot.Seed{ID: "d2", Risk: 2, Reason: "seed"},
		snapshot.Seed{ID: "d3", Risk: 3, Reason: "seed"},
	)
	return generic(16, nodes, edges, seeds)
}

func TestRunRejectsOverBudgetAtRealLimits(t *testing.T) {
	t.Run("under_cause_limit_249x249", func(t *testing.T) {
		rep, err := risk.Run(staggerExternal(249, 249, "k"))
		if err != nil {
			t.Fatalf("249x249 unexpectedly failed: %v", err)
		}
		if rep.Status != "complete" || len(rep.InputSHA256) != 64 {
			t.Fatalf("unexpected report status/hash: %+v", rep.Status)
		}
	})

	t.Run("over_cause_limit_250x250", func(t *testing.T) {
		rep, err := risk.Run(staggerExternal(250, 250, "k"))
		if err == nil || err.Error() != "report cause limit 250000 exceeded" {
			t.Fatalf("250x250 err = %v, want report cause limit 250000 exceeded", err)
		}
		if !reflect.DeepEqual(rep, report.Report{}) {
			t.Fatalf("expected zero report, got %+v", rep)
		}
	})

	t.Run("over_string_budget_escape_amplified", func(t *testing.T) {
		rep, err := risk.Run(staggerExternal(30, 30, strings.Repeat("<", 1000)))
		if err == nil || err.Error() != "report string budget 16777216 bytes exceeded" {
			t.Fatalf("escape stagger err = %v, want report string budget 16777216 bytes exceeded", err)
		}
		if !reflect.DeepEqual(rep, report.Report{}) {
			t.Fatalf("expected zero report, got %+v", rep)
		}
	})

	t.Run("over_string_budget_inside_wave0", func(t *testing.T) {
		// 2,000 distinct seeded nodes: 2,000 * (125 + 125 + 9,000) = 18,500,000 > 16,777,216 charged inside wave 0.
		idSuffix := strings.Repeat("<", 20)
		reason := strings.Repeat("<", 1500)
		nodes := make([]graph.Node, 2000)
		seeds := make([]snapshot.Seed, 2000)
		for i := range nodes {
			id := fmt.Sprintf("n%04d%s", i, idSuffix)
			nodes[i] = graph.Node{ID: id, Kind: "x"}
			seeds[i] = snapshot.Seed{ID: id, Risk: 3, Reason: reason}
		}
		rep, err := risk.Run(generic(16, nodes, nil, seeds))
		if err == nil || err.Error() != "report string budget 16777216 bytes exceeded" {
			t.Fatalf("wave0 string budget err = %v, want report string budget 16777216 bytes exceeded", err)
		}
		if !reflect.DeepEqual(rep, report.Report{}) {
			t.Fatalf("expected zero report, got %+v", rep)
		}
	})
}
