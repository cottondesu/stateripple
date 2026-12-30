package risk

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cottondesu/stateripple/internal/graph"
	"github.com/cottondesu/stateripple/internal/report"
	"github.com/cottondesu/stateripple/internal/snapshot"
)

func TestReportBudgetConstants(t *testing.T) {
	gotCauses, gotBytes := MaxReportCauses, MaxReportStringBytes
	if gotCauses != 250000 {
		t.Fatalf("MaxReportCauses = %d, want 250000", gotCauses)
	}
	if gotBytes != snapshot.MaxInputBytes {
		t.Fatalf("MaxReportStringBytes = %d, want snapshot.MaxInputBytes (%d)", gotBytes, snapshot.MaxInputBytes)
	}
	if gotBytes != 16<<20 {
		t.Fatalf("MaxReportStringBytes = %d, want 16 MiB (%d)", gotBytes, 16<<20)
	}
}

func TestReportBudgetChargeProperty(t *testing.T) {
	if got := escaped("\b"); got != 2 {
		t.Fatalf("escaped(\\b) = %d, want 2", got)
	}
	if got := escaped("\f"); got != 2 {
		t.Fatalf("escaped(\\f) = %d, want 2", got)
	}
	if got := escapedJSON("\b"); got != 2 {
		t.Fatalf("escapedJSON(\\b) = %d, want 2", got)
	}
	if got := escapedJSON("\f"); got != 2 {
		t.Fatalf("escapedJSON(\\f) = %d, want 2", got)
	}

	pieces := []string{
		"\b", "\f", "\a", "\v", "\x00", "\x1f",
		"<", ">", "&", "\"", "\\", "\n", "\r", "\t", "\x7f",
		"\u2028", "\u2029",
		"\u00e9", "\u6f22", "\U0001f600",
		"\u0080", "\u00ad", "\u200b", "\ue000", "\ufeff", "\U000e0001",
		"a", "Z", "0", " ", "/", ":", "_", "service", "倉庫",
	}
	for b := 0; b < utf8.RuneSelf; b++ {
		pieces = append(pieces, string(byte(b)))
	}

	checkOne := func(s string) {
		t.Helper()
		if !utf8.ValidString(s) {
			t.Fatalf("generated invalid UTF-8 string: %q", s)
		}
		jb, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", s, err)
		}
		wantJSON := len(jb) - 2
		if gotJSON := escapedJSON(s); gotJSON != wantJSON {
			t.Fatalf("escapedJSON(%q) = %d, want %d (json=%s)", s, gotJSON, wantJSON, jb)
		}
		wantText := len(strconv.QuoteToGraphic(s)) - 2
		if got := escaped(s); got < wantText || got < wantJSON {
			t.Fatalf("escaped(%q) = %d, want >= text %d and >= json %d", s, got, wantText, wantJSON)
		}
	}

	for _, p := range pieces {
		checkOne(p)
	}

	rng := rand.New(rand.NewSource(20261230))
	var sb strings.Builder
	for iter := 0; iter < 300000; iter++ {
		sb.Reset()
		k := 1 + rng.Intn(8)
		for j := 0; j < k; j++ {
			sb.WriteString(pieces[rng.Intn(len(pieces))])
		}
		checkOne(sb.String())
	}
}

func walkReportTotals(r report.Report) (causes, strings int) {
	chargeCause := func(c report.Cause) {
		causes++
		strings += escaped(c.Source) + escaped(c.Reason)
		if c.Edge != nil {
			strings += escaped(c.Edge.From) + escaped(c.Edge.To) + escaped(c.Edge.Kind)
		}
	}
	for _, w := range r.Waves {
		for _, ch := range w.Changes {
			strings += escaped(ch.ID)
			for _, c := range ch.Causes {
				chargeCause(c)
			}
		}
	}
	for _, cell := range r.Cells {
		strings += escaped(cell.ID) + escaped(cell.Kind)
		for _, seed := range cell.Seeds {
			strings += escaped(seed.ID) + escaped(seed.Reason)
		}
		for _, c := range cell.Causes {
			chargeCause(c)
		}
	}
	for _, tt := range r.TestTargets {
		strings += escaped(tt.ID)
	}
	return causes, strings
}

func TestReportBudgetAccountsEveryOccurrence(t *testing.T) {
	rng := rand.New(rand.NewSource(12302026))
	kinds := []string{"service", "test", "倉庫", "k<\b\f>", "u\u2028\x7f"}
	edgeKinds := []string{"depends_on", "ships_to", "e&\b\f", "own_test"}
	reasons := []string{"r0", "r<\f>", "r\b\n\t", "r\u2029\x7f"}

	for iter := 0; iter < 300; iter++ {
		n := rng.Intn(20)
		nodes := make([]graph.Node, n)
		for i := range nodes {
			nodes[i] = graph.Node{
				ID:   fmt.Sprintf("v%d_%s", i, kinds[rng.Intn(len(kinds))]),
				Kind: kinds[rng.Intn(len(kinds))],
			}
		}
		used := map[[2]int]graph.Edge{}
		var edges []graph.Edge
		edgeCount := rng.Intn(3*n + 1)
		for i := 0; i < edgeCount && n > 0; i++ {
			from, to := rng.Intn(n), rng.Intn(n)
			if e, ok := used[[2]int{from, to}]; ok {
				edges = append(edges, e)
				continue
			}
			e := graph.Edge{
				From:        nodes[from].ID,
				To:          nodes[to].ID,
				Kind:        edgeKinds[rng.Intn(len(edgeKinds))],
				Attenuation: rng.Intn(4),
			}
			used[[2]int{from, to}] = e
			edges = append(edges, e)
		}
		var seeds []snapshot.Seed
		seedCount := rng.Intn(6)
		for i := 0; i < seedCount && n > 0; i++ {
			seeds = append(seeds, snapshot.Seed{
				ID:     nodes[rng.Intn(n)].ID,
				Risk:   rng.Intn(4),
				Reason: reasons[rng.Intn(len(reasons))],
			})
		}
		s := snapshot.Snapshot{
			SchemaVersion:  1,
			Ruleset:        snapshot.Ruleset,
			MaxGenerations: 1 + rng.Intn(20),
			Nodes:          nodes,
			Edges:          edges,
			Seeds:          seeds,
		}
		b := defaultReportBudget()
		rep, err := run(s, b)
		if err != nil {
			t.Fatalf("iter %d: unexpected error: %v", iter, err)
		}
		wantCauses, wantStrings := walkReportTotals(rep)
		if b.causes != wantCauses || b.strings != wantStrings {
			t.Fatalf("iter %d: used=(%d,%d), walked=(%d,%d)", iter, b.causes, b.strings, wantCauses, wantStrings)
		}
	}
}

func budgetFixtureSeedsOnly() snapshot.Snapshot {
	return snapshot.Snapshot{
		SchemaVersion:  1,
		Ruleset:        snapshot.Ruleset,
		MaxGenerations: 16,
		Nodes: []graph.Node{
			{ID: "n1", Kind: "service"},
			{ID: "n2", Kind: "test"},
			{ID: "n3", Kind: "dormant"},
		},
		Edges: []graph.Edge{},
		Seeds: []snapshot.Seed{
			{ID: "n1", Risk: 3, Reason: "seed_a"},
			{ID: "n1", Risk: 3, Reason: "seed_b"},
			{ID: "n1", Risk: 1, Reason: "low"},
			{ID: "n2", Risk: 2, Reason: "test_seed"},
		},
	}
}

func budgetFixtureChainDiamond() snapshot.Snapshot {
	var nodes []graph.Node
	for _, id := range []string{"a", "b1", "b2", "c", "d1", "d2", "e"} {
		nodes = append(nodes, graph.Node{ID: id, Kind: "stage"})
	}
	return snapshot.Snapshot{
		SchemaVersion:  1,
		Ruleset:        snapshot.Ruleset,
		MaxGenerations: 16,
		Nodes:          nodes,
		Edges: []graph.Edge{
			{From: "a", To: "b1", Kind: "flows", Attenuation: 0},
			{From: "a", To: "b2", Kind: "flows", Attenuation: 0},
			{From: "b1", To: "c", Kind: "flows", Attenuation: 0},
			{From: "b2", To: "c", Kind: "flows", Attenuation: 0},
			{From: "c", To: "d1", Kind: "flows", Attenuation: 0},
			{From: "c", To: "d2", Kind: "flows", Attenuation: 0},
			{From: "d1", To: "e", Kind: "flows", Attenuation: 0},
			{From: "d2", To: "e", Kind: "flows", Attenuation: 0},
		},
		Seeds: []snapshot.Seed{{ID: "a", Risk: 3, Reason: "root_seed"}},
	}
}

func budgetFixtureWideCells() snapshot.Snapshot {
	us := []string{"u0", "u1", "u2", "u3"}
	nodes := []graph.Node{{ID: "s0", Kind: "hub"}}
	var edges []graph.Edge
	for _, u := range us {
		nodes = append(nodes, graph.Node{ID: u, Kind: "peer"})
		edges = append(edges, graph.Edge{From: "s0", To: u, Kind: "fan", Attenuation: 0})
	}
	for _, u := range us {
		for _, v := range us {
			if u != v {
				edges = append(edges, graph.Edge{From: u, To: v, Kind: "mesh", Attenuation: 0})
			}
		}
	}
	return snapshot.Snapshot{
		SchemaVersion:  1,
		Ruleset:        snapshot.Ruleset,
		MaxGenerations: 16,
		Nodes:          nodes,
		Edges:          edges,
		Seeds:          []snapshot.Seed{{ID: "s0", Risk: 3, Reason: "hub_seed"}},
	}
}

func buildStaggerSnapshot(n, m int, kind string) snapshot.Snapshot {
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
	return snapshot.Snapshot{
		SchemaVersion:  1,
		Ruleset:        snapshot.Ruleset,
		MaxGenerations: 16,
		Nodes:          nodes,
		Edges:          edges,
		Seeds:          seeds,
	}
}

func assertZeroReport(t *testing.T, r report.Report) {
	t.Helper()
	if !reflect.DeepEqual(r, report.Report{}) {
		t.Fatalf("expected zero report, got %+v", r)
	}
}

func TestReportBudgetPathBoundaries(t *testing.T) {
	fixtures := []struct {
		name string
		snap snapshot.Snapshot
	}{
		{"seeds_only", budgetFixtureSeedsOnly()},
		{"chain_diamond", budgetFixtureChainDiamond()},
		{"wide_cells", budgetFixtureWideCells()},
	}

	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			full, err := Run(fx.snap)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			totalCauses, totalStrings := walkReportTotals(full)
			wantJSON, err := report.JSON(full)
			if err != nil {
				t.Fatal(err)
			}
			wantText := report.Text(full)

			exact := &reportBudget{causeLimit: totalCauses, stringLimit: totalStrings}
			got, err := run(fx.snap, exact)
			if err != nil {
				t.Fatalf("exact budget failed: %v", err)
			}
			if exact.causes != totalCauses || exact.strings != totalStrings {
				t.Fatalf("used=(%d,%d), want (%d,%d)", exact.causes, exact.strings, totalCauses, totalStrings)
			}
			gotJSON, err := report.JSON(got)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotJSON, wantJSON) || report.Text(got) != wantText || got.InputSHA256 != full.InputSHA256 {
				t.Fatal("exact budget output differs from Run")
			}

			bCause := &reportBudget{causeLimit: totalCauses - 1, stringLimit: totalStrings}
			zeroRep, err := run(fx.snap, bCause)
			if err == nil || err.Error() != fmt.Sprintf("report cause limit %d exceeded", totalCauses-1) {
				t.Fatalf("causeLimit-1 err = %v", err)
			}
			assertZeroReport(t, zeroRep)

			bStr := &reportBudget{causeLimit: totalCauses, stringLimit: totalStrings - 1}
			zeroRep, err = run(fx.snap, bStr)
			if err == nil || err.Error() != fmt.Sprintf("report string budget %d bytes exceeded", totalStrings-1) {
				t.Fatalf("stringLimit-1 err = %v", err)
			}
			assertZeroReport(t, zeroRep)
		})
	}

	// Propagation-wave boundaries on chain_diamond (wave 0 + waves 1..4 + cells).
	t.Run("propagation_wave_boundaries", func(t *testing.T) {
		snap := budgetFixtureChainDiamond()
		full, err := Run(snap)
		if err != nil {
			t.Fatal(err)
		}
		_, totalStrings := walkReportTotals(full)
		if len(full.Waves) < 4 || full.Waves[0].Generation != 0 {
			t.Fatalf("unexpected wave layout: %d waves", len(full.Waves))
		}
		prefixCauses := 0
		for _, ch := range full.Waves[0].Changes {
			prefixCauses += len(ch.Causes)
		}
		for k := 1; k < len(full.Waves); k++ {
			b := &reportBudget{causeLimit: prefixCauses, stringLimit: totalStrings}
			zeroRep, err := run(snap, b)
			if err == nil || err.Error() != fmt.Sprintf("report cause limit %d exceeded", prefixCauses) {
				t.Fatalf("wave %d boundary err = %v", k, err)
			}
			if b.causes != prefixCauses {
				t.Fatalf("wave %d used.causes = %d, want %d", k, b.causes, prefixCauses)
			}
			assertZeroReport(t, zeroRep)
			for _, ch := range full.Waves[k].Changes {
				prefixCauses += len(ch.Causes)
			}
		}
		// All waves pass; fails at the first cell cause.
		bCell := &reportBudget{causeLimit: prefixCauses, stringLimit: totalStrings}
		zeroRep, err := run(snap, bCell)
		if err == nil || err.Error() != fmt.Sprintf("report cause limit %d exceeded", prefixCauses) {
			t.Fatalf("first-cell boundary err = %v", err)
		}
		if bCell.causes != prefixCauses {
			t.Fatalf("first-cell used.causes = %d, want %d", bCell.causes, prefixCauses)
		}
		assertZeroReport(t, zeroRep)
	})

	// Wave-0 boundaries (R2-04): multi-seed graph with W0 >= 2 wave-0 causes plus propagation and cell causes.
	t.Run("wave0_boundaries", func(t *testing.T) {
		snap := snapshot.Snapshot{
			SchemaVersion:  1,
			Ruleset:        snapshot.Ruleset,
			MaxGenerations: 16,
			Nodes: []graph.Node{
				{ID: "n1", Kind: "service"},
				{ID: "n2", Kind: "service"},
				{ID: "n3", Kind: "service"},
			},
			Edges: []graph.Edge{
				{From: "n1", To: "n3", Kind: "calls", Attenuation: 1},
			},
			Seeds: []snapshot.Seed{
				{ID: "n1", Risk: 3, Reason: "s1a"},
				{ID: "n1", Risk: 3, Reason: "s1b"},
				{ID: "n2", Risk: 2, Reason: "s2"},
			},
		}
		full, err := Run(snap)
		if err != nil {
			t.Fatal(err)
		}
		totalCauses, totalStrings := walkReportTotals(full)
		w0, s0 := 0, 0
		for _, ch := range full.Waves[0].Changes {
			s0 += escaped(ch.ID)
			for _, c := range ch.Causes {
				w0++
				s0 += escaped(c.Source) + escaped(c.Reason)
			}
		}
		if w0 != 3 {
			t.Fatalf("W0 = %d, want 3", w0)
		}

		// causeLimit == W0 completes wave 0 and fails at the first post-wave-0 cause (wave 1).
		bAfterW0 := &reportBudget{causeLimit: w0, stringLimit: totalStrings}
		zeroRep, err := run(snap, bAfterW0)
		if err == nil || err.Error() != fmt.Sprintf("report cause limit %d exceeded", w0) {
			t.Fatalf("causeLimit==W0 err = %v", err)
		}
		if bAfterW0.causes != w0 {
			t.Fatalf("causeLimit==W0 used.causes = %d, want %d", bAfterW0.causes, w0)
		}
		assertZeroReport(t, zeroRep)

		// causeLimit == W0 - 1 and causeLimit == 0 reject inside wave 0.
		for _, lim := range []int{w0 - 1, 0} {
			bInW0 := &reportBudget{causeLimit: lim, stringLimit: totalStrings}
			zeroRep, err := run(snap, bInW0)
			if err == nil || err.Error() != fmt.Sprintf("report cause limit %d exceeded", lim) {
				t.Fatalf("causeLimit==%d err = %v", lim, err)
			}
			if bInW0.causes != lim {
				t.Fatalf("causeLimit==%d used.causes = %d, want %d", lim, bInW0.causes, lim)
			}
			assertZeroReport(t, zeroRep)
		}

		// stringLimit == S0 - 1 rejects inside wave 0.
		bStrW0 := &reportBudget{causeLimit: totalCauses, stringLimit: s0 - 1}
		zeroRep, err = run(snap, bStrW0)
		if err == nil || err.Error() != fmt.Sprintf("report string budget %d bytes exceeded", s0-1) {
			t.Fatalf("stringLimit==S0-1 err = %v", err)
		}
		assertZeroReport(t, zeroRep)
	})

	// Direct calls to seedCauses and causes with an exhausted budget return (nil, err).
	t.Run("direct_exhausted_calls", func(t *testing.T) {
		r := rule{
			seeds:   [][]snapshot.Seed{{{ID: "a", Risk: 3, Reason: "r"}}, {{ID: "b", Risk: 0, Reason: "r"}}},
			initial: []int{3, 0},
			edges:   [][]incoming{nil, {{index: 0, edge: graph.Edge{From: "a", To: "b", Kind: "k", Attenuation: 0}}}},
		}
		got, err := r.seedCauses(0, 3, &reportBudget{causeLimit: 0, stringLimit: 1000})
		if err == nil || got != nil {
			t.Fatalf("seedCauses exhausted: got=%v err=%v", got, err)
		}
		got, err = r.causes(1, 3, []int{3, 0}, &reportBudget{causeLimit: 0, stringLimit: 1000})
		if err == nil || got != nil {
			t.Fatalf("causes exhausted: got=%v err=%v", got, err)
		}
	})
}

func TestReportBudgetStringOverflowViaCauses(t *testing.T) {
	runCase := func(t *testing.T, edgeKind string, checkAmplification bool) {
		t.Helper()
		snap := snapshot.Snapshot{
			SchemaVersion:  1,
			Ruleset:        snapshot.Ruleset,
			MaxGenerations: 16,
			Nodes: []graph.Node{
				{ID: "a", Kind: "x"},
				{ID: "b", Kind: "x"},
				{ID: "c", Kind: "x"},
			},
			Edges: []graph.Edge{
				{From: "a", To: "b", Kind: edgeKind, Attenuation: 0},
				{From: "a", To: "c", Kind: edgeKind, Attenuation: 0},
			},
			Seeds: []snapshot.Seed{{ID: "a", Risk: 3, Reason: "s"}},
		}
		full, err := Run(snap)
		if err != nil {
			t.Fatal(err)
		}
		totalCauses, totalStrings := walkReportTotals(full)
		bOK := &reportBudget{causeLimit: totalCauses, stringLimit: totalStrings}
		rep, err := run(snap, bOK)
		if err != nil {
			t.Fatalf("exact string budget failed: %v", err)
		}
		if checkAmplification {
			if escaped(edgeKind) != 6*len(edgeKind) {
				t.Fatalf("escaped(<*1000) = %d, want %d", escaped(edgeKind), 6*len(edgeKind))
			}
			jb, err := report.JSON(rep)
			if err != nil {
				t.Fatal(err)
			}
			// 4 edge causes * 2 occurrences of edgeKind (Reason + Edge.Kind) = 8 * 6000 = 48,000 B + structural overhead < +4 KB.
			if len(jb) > totalStrings+4096 {
				t.Fatalf("len(JSON)=%d exceeds charged+structural=%d", len(jb), totalStrings+4096)
			}
		}
		bFail := &reportBudget{causeLimit: totalCauses, stringLimit: totalStrings - 1}
		zeroRep, err := run(snap, bFail)
		if err == nil || err.Error() != fmt.Sprintf("report string budget %d bytes exceeded", totalStrings-1) {
			t.Fatalf("stringLimit-1 err = %v", err)
		}
		assertZeroReport(t, zeroRep)
	}

	t.Run("long_plain_edge_kind", func(t *testing.T) {
		runCase(t, strings.Repeat("k", 2000), false)
	})
	t.Run("escape_amplified_edge_kind", func(t *testing.T) {
		runCase(t, strings.Repeat("<", 1000), true)
	})
}

func TestReportBudgetPreservesV011CanonicalOutputAndHash(t *testing.T) {
	// Pinned directly from the unmodified v0.1.1 binary (commit 6ddbf1fa0e76e57f826aaede4fbaf8676c70a91b).
	cases := []struct {
		name                             string
		snap                             snapshot.Snapshot
		wantCauses                       int
		inputSHA256, jsonSHA256, textSHA string
		jsonLen, textLen                 int
	}{
		{
			name:        "seeds_only",
			snap:        budgetFixtureSeedsOnly(),
			wantCauses:  6,
			inputSHA256: "38707c0cab015a7641601d2e9d1e4a6e019550361cb7f60bbb25726b0f77f12d",
			jsonSHA256:  "019affc997868331e0ba4219f1b238cc499bf5358c705b5e09a6bd3a4d6bb789",
			textSHA:     "eb1ef08981030bdf7909f7af0bac0c0a7e2d1a27baab6e72f5f6fbf204336ec6",
			jsonLen:     1075,
			textLen:     464,
		},
		{
			name:        "chain_diamond",
			snap:        budgetFixtureChainDiamond(),
			wantCauses:  18,
			inputSHA256: "a86e441e5287948cb975d4118932c39f4b34c6932106b1ae803ab7ba3b712ca9",
			jsonSHA256:  "0681aa295f32b7434a9696153c37f8b365ce66b091b191d5bad7bb138ae1a0dc",
			textSHA:     "4fd598eac0c0db925637d6f6596874c420e9944c4af3592fb0948c813b4c33d9",
			jsonLen:     2966,
			textLen:     813,
		},
		{
			name:        "wide_cells",
			snap:        budgetFixtureWideCells(),
			wantCauses:  22,
			inputSHA256: "0e7f4c49511179346230a3f0bf778755dee8cb36b33afc56f6e91f635933b98c",
			jsonSHA256:  "0da07c58464cb33e7582860cca84f4f4c2f662a869e1109ef2023eaf4f158e02",
			textSHA:     "a3a66c0f0421c5a8c30cbcd59da889682c0dc1a237f863829e0cabf2a810a4dc",
			jsonLen:     2967,
			textLen:     1046,
		},
		{
			name:        "stagger_249x249",
			snap:        buildStaggerSnapshot(249, 249, "k"),
			wantCauses:  249006,
			inputSHA256: "48e1dc1ad259fe4ea267289070fddd632f5a36f833f9e306c9622bc7faf7f23e",
			jsonSHA256:  "2480b6d3561482d094bfe577eee27c2cc3bf449c52d1130eb979875e64e99c12",
			textSHA:     "3ec440368e0aeaa14facee35e65fb7bff5f2ada804d9f2dcc47ff2b189930807",
			jsonLen:     24754014,
			textLen:     2255627,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repRun, err := Run(tc.snap)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			causes, strBytes := walkReportTotals(repRun)
			if causes != tc.wantCauses {
				t.Fatalf("causes = %d, want %d", causes, tc.wantCauses)
			}
			jbRun, err := report.JSON(repRun)
			if err != nil {
				t.Fatal(err)
			}
			tbRun := []byte(report.Text(repRun))

			if repRun.InputSHA256 != tc.inputSHA256 {
				t.Fatalf("InputSHA256 = %s, want %s", repRun.InputSHA256, tc.inputSHA256)
			}
			if len(jbRun) != tc.jsonLen || fmt.Sprintf("%x", sha256.Sum256(jbRun)) != tc.jsonSHA256 {
				t.Fatalf("JSON len=%d sha=%x, want len=%d sha=%s", len(jbRun), sha256.Sum256(jbRun), tc.jsonLen, tc.jsonSHA256)
			}
			if len(tbRun) != tc.textLen || fmt.Sprintf("%x", sha256.Sum256(tbRun)) != tc.textSHA {
				t.Fatalf("Text len=%d sha=%x, want len=%d sha=%s", len(tbRun), sha256.Sum256(tbRun), tc.textLen, tc.textSHA)
			}

			exact := &reportBudget{causeLimit: causes, stringLimit: strBytes}
			repExact, err := run(tc.snap, exact)
			if err != nil {
				t.Fatalf("run(exact): %v", err)
			}
			jbExact, err := report.JSON(repExact)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(jbExact, jbRun) || report.Text(repExact) != string(tbRun) || repExact.InputSHA256 != repRun.InputSHA256 {
				t.Fatal("run(exact) differs from Run")
			}
		})
	}
}
