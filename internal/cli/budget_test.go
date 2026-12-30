package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/cottondesu/stateripple/internal/cli"
	"github.com/cottondesu/stateripple/internal/graph"
	"github.com/cottondesu/stateripple/internal/snapshot"
)

func overBudgetSnapshotJSON(t *testing.T) string {
	t.Helper()
	const n = 250
	src := make([]string, n)
	tgt := make([]string, n)
	for i := 0; i < n; i++ {
		src[i] = fmt.Sprintf("s%05d", i)
		tgt[i] = fmt.Sprintf("t%05d", i)
	}
	nodes := make([]graph.Node, 0, 3+2*n)
	for _, id := range []string{"d2", "d3", "x"} {
		nodes = append(nodes, graph.Node{ID: id, Kind: "x"})
	}
	for _, id := range src {
		nodes = append(nodes, graph.Node{ID: id, Kind: "x"})
	}
	for _, id := range tgt {
		nodes = append(nodes, graph.Node{ID: id, Kind: "x"})
	}
	edges := make([]graph.Edge, 0, 1+2*n+n*n)
	edges = append(edges, graph.Edge{From: "d3", To: "x", Kind: "k", Attenuation: 0})
	for _, s := range src {
		edges = append(edges,
			graph.Edge{From: "x", To: s, Kind: "k", Attenuation: 0},
			graph.Edge{From: "d2", To: s, Kind: "k", Attenuation: 0},
		)
	}
	for _, s := range src {
		for _, tg := range tgt {
			edges = append(edges, graph.Edge{From: s, To: tg, Kind: "k", Attenuation: 0})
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
	b, err := json.Marshal(snapshot.Snapshot{
		SchemaVersion:  1,
		Ruleset:        snapshot.Ruleset,
		MaxGenerations: 16,
		Nodes:          nodes,
		Edges:          edges,
		Seeds:          seeds,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSimulateRejectsOverBudgetReport(t *testing.T) {
	input := inputFile(t, overBudgetSnapshotJSON(t))
	const wantStderr = "stateripple: simulate: report cause limit 250000 exceeded\n"

	for _, format := range []string{"json", "text"} {
		t.Run("stdout_"+format, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), []string{"simulate", "--input", input, "--format", format}, &stdout, &stderr)
			if code != 1 || stdout.Len() != 0 || stderr.String() != wantStderr {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
		})

		t.Run("new_out_not_created_"+format, func(t *testing.T) {
			outDir := t.TempDir()
			out := filepath.Join(outDir, "report."+format)
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), []string{"simulate", "--input", input, "--format", format, "--out", out}, &stdout, &stderr)
			if code != 1 || stdout.Len() != 0 || stderr.String() != wantStderr {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if _, err := os.Lstat(out); !os.IsNotExist(err) {
				t.Fatalf("--out created or unexpected stat err: %v", err)
			}
			entries, err := os.ReadDir(outDir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("outDir entries = %v, err = %v", entries, err)
			}
		})

		t.Run("existing_out_preserved_"+format, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "existing."+format)
			want := []byte("pre-existing report\n")
			if err := os.WriteFile(out, want, 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(out)
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), []string{"simulate", "--input", input, "--format", format, "--out", out}, &stdout, &stderr)
			if code != 1 || stdout.Len() != 0 || stderr.String() != wantStderr {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			after, err := os.Stat(out)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) || after.Mode().Perm() != 0o600 || !os.SameFile(before, after) {
				t.Fatalf("existing --out altered: got=%q mode=%#o", got, after.Mode().Perm())
			}
		})
	}
}
