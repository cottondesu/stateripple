package adapters

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func replicaEmbedUnits(packages []goPackage, root string, patterns map[string][]string, changes []string, ownerWork int64) (int64, map[string][]owner) {
	dirs := map[string]goPackage{}
	for _, p := range packages {
		rel, err := filepath.Rel(root, p.Dir)
		if err == nil {
			dirs[filepath.ToSlash(rel)] = p
		}
	}
	keys := make([]string, 0, len(patterns))
	for k := range patterns {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var total int64
	result := map[string][]owner{}
	for _, source := range keys {
		dir := path.Dir(source)
		p, known := dirs[dir]
		target := owner{classification: "former_embed", risk: 3}
		if known {
			target.id = "pkg:" + p.ImportPath
		}
		if strings.HasSuffix(source, "_test.go") {
			target.classification = "former_test_embed"
			target.risk = 2
			target.id = ""
			if known && hasTests(p) {
				target.id = "test:" + p.ImportPath
			}
		}
		for _, changed := range changes {
			total += int64(3)*(int64(len(dir))+int64(len(changed))) + 64
			relative, err := filepath.Rel(filepath.FromSlash(dir), filepath.FromSlash(changed))
			if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				continue
			}
			relative = filepath.ToSlash(relative)
			for _, pat := range patterns[source] {
				pat = strings.TrimPrefix(pat, "all:")
				matched := false
				for candidate := relative; candidate != "."; candidate = path.Dir(candidate) {
					total += (int64(len(pat)) + 1) * (int64(len(candidate)) + 1)
					if ok, err := path.Match(pat, candidate); err != nil || ok {
						matched = true
						break
					}
				}
				if matched {
					total += ownerWork
					result[changed] = append(result[changed], target)
					break
				}
			}
		}
	}
	return total, result
}

func TestFormerEmbedOwnersWorkBoundaryMultiPatternAncestor(t *testing.T) {
	root := "/repo"
	packages := []goPackage{
		{ImportPath: "example.com/m", Dir: "/repo", GoFiles: []string{"main.go"}},
		{ImportPath: "example.com/m/sub", Dir: "/repo/sub", GoFiles: []string{"sub.go"}, TestGoFiles: []string{"sub_test.go"}},
	}
	patterns := map[string][]string{}
	// Insert in reverse lexicographical order to exercise sorted source iteration.
	patterns["sub/sub_test.go"] = []string{"*.nomatch", "deep/*", "deep"}
	patterns["root_embed.go"] = []string{"*.txt", "all:sub/*", "sub/deep"}
	changes := []string{
		"note.txt",
		"sub/item.dat",
		"sub/deep/leaf/file.bin",
		"other/unmatched.md",
	}

	expectedUnits, wantOwners := replicaEmbedUnits(packages, root, patterns, changes, embedOwnerWork)

	limOK := defaultEmbedLimits()
	limOK.workLimit = expectedUnits
	got, err := matchFormerEmbeds(context.Background(), root, packages, patterns, changes, limOK)
	if err != nil {
		t.Fatalf("exact workLimit=%d failed: %v", expectedUnits, err)
	}
	if !reflect.DeepEqual(got, wantOwners) {
		t.Fatalf("owners = %+v, want %+v", got, wantOwners)
	}
	// Sorted source order: root_embed.go precedes sub/sub_test.go on shared path sub/deep/leaf/file.bin.
	shared := got["sub/deep/leaf/file.bin"]
	if len(shared) != 2 || shared[0].id != "pkg:example.com/m" || shared[1].id != "test:example.com/m/sub" {
		t.Fatalf("unexpected shared owners order: %+v", shared)
	}

	limFail := defaultEmbedLimits()
	limFail.workLimit = expectedUnits - 1
	gotFail, err := matchFormerEmbeds(context.Background(), root, packages, patterns, changes, limFail)
	if !errors.Is(err, errEmbedMatchWork) || gotFail != nil {
		t.Fatalf("workLimit-1: got=%v err=%v", gotFail, err)
	}
}

func TestFormerEmbedOwnersCallLimitBeforeExecution(t *testing.T) {
	root := "/repo"
	packages := []goPackage{{ImportPath: "example.com/m", Dir: "/repo", GoFiles: []string{"main.go"}}}
	// Pattern immediately matches any file, and its Match charge (302 * 10 = 3020) exceeds Rel charge (3*(1+9)+64 = 94).
	pat := strings.Repeat("*", 301)
	patterns := map[string][]string{"embed.go": {pat}}
	changes := []string{"asset.txt"}

	matchUnits := (int64(len(pat)) + 1) * (int64(len("asset.txt")) + 1)

	limPass := defaultEmbedLimits()
	limPass.callLimit = matchUnits
	got, err := matchFormerEmbeds(context.Background(), root, packages, patterns, changes, limPass)
	if err != nil || len(got["asset.txt"]) != 1 {
		t.Fatalf("exact callLimit failed: got=%v err=%v", got, err)
	}

	limFail := defaultEmbedLimits()
	limFail.callLimit = matchUnits - 1
	gotFail, err := matchFormerEmbeds(context.Background(), root, packages, patterns, changes, limFail)
	if !errors.Is(err, errEmbedMatchWork) || gotFail != nil {
		t.Fatalf("callLimit-1: got=%v err=%v", gotFail, err)
	}

	// Rel call ceiling before Rel execution.
	relUnits := int64(3)*(int64(len("."))+int64(len("asset.txt"))) + 64
	limRelFail := defaultEmbedLimits()
	limRelFail.callLimit = relUnits - 1
	gotRelFail, err := matchFormerEmbeds(context.Background(), root, packages, patterns, changes, limRelFail)
	if !errors.Is(err, errEmbedMatchWork) || gotRelFail != nil {
		t.Fatalf("rel callLimit-1: got=%v err=%v", gotRelFail, err)
	}
}

func TestFormerEmbedOwnersNeverReturnsPartialMap(t *testing.T) {
	root := "/repo"
	packages := []goPackage{{ImportPath: "example.com/m", Dir: "/repo", GoFiles: []string{"main.go"}}}
	patterns := map[string][]string{"embed.go": {"*"}}
	changes := []string{"a.txt", "b.txt", "c.txt", "d.txt"}

	fullUnits, fullMap := replicaEmbedUnits(packages, root, patterns, changes, embedOwnerWork)
	if len(fullMap) != 4 {
		t.Fatalf("expected 4 matches, got %d", len(fullMap))
	}
	// Allow 3 matches to complete and fail during the 4th.
	lim := defaultEmbedLimits()
	lim.workLimit = fullUnits - 1
	got, err := matchFormerEmbeds(context.Background(), root, packages, patterns, changes, lim)
	if !errors.Is(err, errEmbedMatchWork) || got != nil {
		t.Fatalf("partial map leaked or wrong error: got=%v err=%v", got, err)
	}
}

func TestFormerEmbedOwnersDeterministicUnderLimits(t *testing.T) {
	root := "/repo"
	packages := []goPackage{{ImportPath: "example.com/m", Dir: "/repo", GoFiles: []string{"main.go"}}}
	type entry struct {
		key  string
		pats []string
	}
	entries := []entry{
		{"s0/embed.go", []string{"*.txt"}},
		{"s1/embed.go", []string{"*.md", "sub/*"}},
		{"s2/embed.go", []string{"*"}},
		{"s3/embed.go", []string{strings.Repeat("a", 500)}},
		{"s4/embed.go", []string{"deep/*"}},
	}
	changes := []string{"s0/a.txt", "s1/b.md", "s2/c.bin", "s3/d.txt", "s4/deep/e.txt"}

	baseMap := map[string][]string{}
	for _, e := range entries {
		baseMap[e.key] = e.pats
	}
	totalUnits, _ := replicaEmbedUnits(packages, root, baseMap, changes, embedOwnerWork)
	lim := defaultEmbedLimits()
	lim.workLimit = totalUnits / 2

	rng := rand.New(rand.NewSource(42))
	var wantErr string
	for iter := 0; iter < 20; iter++ {
		perm := append([]entry{}, entries...)
		rng.Shuffle(len(perm), func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })
		m := make(map[string][]string, len(perm))
		for _, e := range perm {
			m[e.key] = e.pats
		}
		got, err := matchFormerEmbeds(context.Background(), root, packages, m, changes, lim)
		if !errors.Is(err, errEmbedMatchWork) || got != nil {
			t.Fatalf("iter %d: got=%v err=%v", iter, got, err)
		}
		if iter == 0 {
			wantErr = err.Error()
		} else if err.Error() != wantErr {
			t.Fatalf("iter %d: err=%q, want %q", iter, err.Error(), wantErr)
		}

		// Dual condition: cancelled ctx must always win over work limit.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		gotCancel, errCancel := matchFormerEmbeds(ctx, root, packages, m, changes, lim)
		if !errors.Is(errCancel, context.Canceled) || errors.Is(errCancel, errEmbedMatchWork) || gotCancel != nil {
			t.Fatalf("iter %d dual condition: got=%v err=%v", iter, gotCancel, errCancel)
		}
	}
}

func TestFormerEmbedOwnersRetainsNonSeedOwners(t *testing.T) {
	root := "/repo"
	packages := []goPackage{
		{ImportPath: "example.com/m", Dir: "/repo", GoFiles: []string{"main.go"}},
		{ImportPath: "example.com/m/notest", Dir: "/repo/notest", GoFiles: []string{"p.go"}},
	}

	// 100,001 (> snapshot.MaxSeeds = 100,000) matches retained without matcher rejection.
	changes := make([]string, 100001)
	for i := range changes {
		changes[i] = fmt.Sprintf("f%06d", i)
	}
	gotMany, err := formerEmbedOwners(context.Background(), root, packages, map[string][]string{"embed.go": {"*"}}, changes)
	if err != nil || len(gotMany) != 100001 {
		t.Fatalf("100,001 owners: len=%d err=%v", len(gotMany), err)
	}

	// Empty-id owners (_test.go in unknown dir and in testless package) and go.mod/go.sum owners.
	nonSeedPatterns := map[string][]string{
		"unknown/old_test.go": {"doc.md"},
		"notest/gone_test.go": {"data.txt"},
		"embed.go":            {"go.mod", "go.sum"},
	}
	gotNonSeed, err := formerEmbedOwners(context.Background(), root, packages, nonSeedPatterns, []string{
		"unknown/doc.md",
		"notest/data.txt",
		"go.mod",
		"go.sum",
	})
	if err != nil || gotNonSeed == nil {
		t.Fatalf("non-seed owners err=%v got=%v", err, gotNonSeed)
	}
	if len(gotNonSeed["unknown/doc.md"]) != 1 || gotNonSeed["unknown/doc.md"][0].id != "" || gotNonSeed["unknown/doc.md"][0].classification != "former_test_embed" {
		t.Fatalf("unknown/doc.md owners = %+v", gotNonSeed["unknown/doc.md"])
	}
	if len(gotNonSeed["notest/data.txt"]) != 1 || gotNonSeed["notest/data.txt"][0].id != "" {
		t.Fatalf("notest/data.txt owners = %+v", gotNonSeed["notest/data.txt"])
	}
	if len(gotNonSeed["go.mod"]) != 1 || gotNonSeed["go.mod"][0].id != "pkg:example.com/m" || len(gotNonSeed["go.sum"]) != 1 {
		t.Fatalf("go.mod/go.sum owners = %+v / %+v", gotNonSeed["go.mod"], gotNonSeed["go.sum"])
	}
}

type countingCancelContext struct {
	context.Context
	cancelAt int
	calls    int
}

func (c *countingCancelContext) Err() error {
	c.calls++
	if c.calls >= c.cancelAt {
		return context.Canceled
	}
	return nil
}

func TestFormerEmbedOwnersCancellation(t *testing.T) {
	root := "/repo"
	// >= 257 packages and >= 1,025 source keys so setup checks land mid-loop in dirs (i==256) and keys (i==1024),
	// plus pre-sort, post-sort, and inside the metered matching loop.
	packages := make([]goPackage, 260)
	for i := range packages {
		packages[i] = goPackage{
			ImportPath: fmt.Sprintf("example.com/m/p%03d", i),
			Dir:        fmt.Sprintf("/repo/p%03d", i),
			GoFiles:    []string{"p.go"},
		}
	}
	patterns := make(map[string][]string, 1030)
	for i := 0; i < 1030; i++ {
		patterns[fmt.Sprintf("p%04d/embed.go", i)] = []string{"*"}
	}
	changes := []string{"p0000/a.txt", "p0001/b.txt", "p0002/c.txt"}

	// Over-limit budget (workLimit tight enough to fail later in matching if ctx did not cancel first),
	// with small cancelInterval so check 8 fires on the first metered operation.
	lim := embedLimits{
		workLimit:      500,
		callLimit:      embedCallLimit,
		cancelInterval: 1,
		ownerWork:      embedOwnerWork,
	}

	// Check sites:
	// 1 = entry
	// 2 = dirs i=0, 3 = dirs i=256 (mid-loop)
	// 4 = keys i=0, 5 = keys i=1024 (mid-loop)
	// 6 = pre-sort
	// 7 = post-sort
	// 8 = first metered operation in matching loop
	for _, cancelAt := range []int{1, 3, 5, 6, 7, 8} {
		t.Run(fmt.Sprintf("check_%d", cancelAt), func(t *testing.T) {
			cctx := &countingCancelContext{Context: context.Background(), cancelAt: cancelAt}
			got, err := matchFormerEmbeds(cctx, root, packages, patterns, changes, lim)
			if !errors.Is(err, context.Canceled) || errors.Is(err, errEmbedMatchWork) || got != nil {
				t.Fatalf("cancelAt=%d: got=%v err=%v", cancelAt, got, err)
			}
			if cctx.calls != cancelAt {
				t.Fatalf("cancelAt=%d: Err() called %d times", cancelAt, cctx.calls)
			}
		})
	}

	t.Run("already_cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := formerEmbedOwners(ctx, root, packages, patterns, changes)
		if !errors.Is(err, context.Canceled) || got != nil {
			t.Fatalf("already cancelled: got=%v err=%v", got, err)
		}
	})

	t.Run("realtime_timeout", func(t *testing.T) {
		manySources := make(map[string][]string, 2000)
		for i := 0; i < 2000; i++ {
			manySources[fmt.Sprintf("d%04d/embed.go", i)] = []string{"*.txt"}
		}
		manyChanges := make([]string, 25000)
		for j := range manyChanges {
			manyChanges[j] = fmt.Sprintf("d%04d/f%05d.txt", j%2000, j)
		}
		hugeLim := defaultEmbedLimits()
		hugeLim.workLimit = 1 << 60
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		got, err := matchFormerEmbeds(ctx, root, nil, manySources, manyChanges, hugeLim)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) || got != nil {
			t.Fatalf("timeout: got=%v err=%v", got, err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("cancellation took %v (> 3s)", elapsed)
		}
	})
}

func make600ByteRelPath(idx int) string {
	// 5 components: 120 / 120 / 120 / 120 / 116 bytes + 4 '/' separators = 600 bytes exactly.
	// Uses no 'x' bytes so literal "xxx..." patterns fail on byte 0 without matching.
	c1 := fmt.Sprintf("d%02d%s", idx, strings.Repeat("p", 117))
	c2 := strings.Repeat("q", 120)
	c3 := strings.Repeat("r", 120)
	c4 := strings.Repeat("s", 120)
	c5 := fmt.Sprintf("f%02d%s.dat", idx, strings.Repeat("t", 109))
	rel := strings.Join([]string{c1, c2, c3, c4, c5}, "/")
	if len(rel) != 600 {
		panic(fmt.Sprintf("rel len = %d, want 600", len(rel)))
	}
	return rel
}

func hasWarningPrefix(warnings []string, prefix string) bool {
	for _, w := range warnings {
		if strings.HasPrefix(w, prefix) {
			return true
		}
	}
	return false
}

func changeClassMap(m Metadata) map[string]string {
	out := make(map[string]string, len(m.Changes))
	for _, c := range m.Changes {
		out[c.Path] = c.Classification
	}
	return out
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func TestAnalyzeBaseEmbedWorkLimitIsIncomplete(t *testing.T) {
	longPath := make600ByteRelPath(0)
	files := map[string]string{
		"go.mod":    "module example.com/m\n\ngo 1.23\n",
		"main.go":   "package m\nfunc M() {}\n",
		"README.md": "before\n",
		longPath:    "before\n",
		// 60,001 * 601 = 36,060,601 > 2^25 (embedCallLimit = 33,554,432).
		"embed.go": "package m\n//go:embed *" + strings.Repeat("a", 59999) + "\n",
	}
	root := fixture(t, files)
	if err := os.Remove(filepath.Join(root, "embed.go")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "README.md", "after\n")
	writeFile(t, root, longPath, "after\n")
	commit(t, root)

	s, m, err := Analyze(context.Background(), root, "HEAD^")
	if err != nil {
		t.Fatalf("Analyze err = %v", err)
	}
	if !m.Incomplete || !hasWarningPrefix(m.Warnings, "base embed analysis incomplete:") {
		t.Fatalf("incomplete=%v warnings=%v", m.Incomplete, m.Warnings)
	}
	classes := changeClassMap(m)
	if classes["README.md"] != "unknown" || classes[longPath] != "unknown" {
		t.Fatalf("classifications = %v", classes)
	}
	if !containsString(m.UnknownChanges, "README.md") || !containsString(m.UnknownChanges, longPath) {
		t.Fatalf("UnknownChanges = %v", m.UnknownChanges)
	}
	for _, sd := range s.Seeds {
		if strings.HasPrefix(sd.Reason, "former_embed") || strings.HasPrefix(sd.Reason, "former_test_embed") {
			t.Fatalf("unexpected former embed seed: %+v", sd)
		}
	}
}

func TestAnalyzeBaseEmbedWorkLimitAfterMatchDiscardsPartial(t *testing.T) {
	var bLines strings.Builder
	bLines.WriteString("package m\n")
	lit := strings.Repeat("x", 32000)
	for i := 0; i < 15; i++ {
		bLines.WriteString("//go:embed ")
		bLines.WriteString(lit)
		bLines.WriteByte('\n')
	}

	files := map[string]string{
		"go.mod":      "module example.com/m\n\ngo 1.23\n",
		"main.go":     "package m\nfunc M() {}\n",
		"matched.txt": "before\n",
		"README.md":   "before\n",
		"a_embed.go":  "package m\n//go:embed matched.txt\n",
		"b_embed.go":  bLines.String(),
	}
	longPaths := make([]string, 11)
	for i := range longPaths {
		longPaths[i] = make600ByteRelPath(i)
		files[longPaths[i]] = "before\n"
	}

	root := fixture(t, files)
	if err := os.Remove(filepath.Join(root, "a_embed.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "b_embed.go")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "matched.txt", "after\n")
	writeFile(t, root, "README.md", "after\n")
	for _, p := range longPaths {
		writeFile(t, root, p, "after\n")
	}
	commit(t, root)

	s, m, err := Analyze(context.Background(), root, "HEAD^")
	if err != nil {
		t.Fatalf("Analyze err = %v", err)
	}
	if !m.Incomplete || !hasWarningPrefix(m.Warnings, "base embed analysis incomplete:") {
		t.Fatalf("incomplete=%v warnings=%v", m.Incomplete, m.Warnings)
	}
	for _, sd := range s.Seeds {
		if strings.HasPrefix(sd.Reason, "former_embed") || strings.HasPrefix(sd.Reason, "former_test_embed") {
			t.Fatalf("partial former-embed seed leaked: %+v", sd)
		}
	}
	classes := changeClassMap(m)
	if classes["matched.txt"] != "unknown" || classes["README.md"] != "unknown" {
		t.Fatalf("matched.txt=%q README.md=%q (want both unknown)", classes["matched.txt"], classes["README.md"])
	}
	if !containsString(m.UnknownChanges, "matched.txt") || !containsString(m.UnknownChanges, "README.md") {
		t.Fatalf("UnknownChanges = %v", m.UnknownChanges)
	}
}

func TestAnalyzePreservesNonSeedFormerOwnerClassification(t *testing.T) {
	t.Run("empty_id_former_test_owner", func(t *testing.T) {
		files := map[string]string{
			"go.mod":             "module example.com/m\n\ngo 1.23\n",
			"main.go":            "package m\nfunc M() {}\n",
			"README.md":          "before\n",
			"legacy/doc.md":      "before\n",
			"legacy/old_test.go": "package legacy\nimport _ \"embed\"\n//go:embed doc.md\nvar doc string\n",
		}
		root := fixture(t, files)
		if err := os.Remove(filepath.Join(root, "legacy/old_test.go")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, root, "legacy/doc.md", "after\n")
		writeFile(t, root, "README.md", "after\n")
		commit(t, root)

		s, m, err := Analyze(context.Background(), root, "HEAD^")
		if err != nil {
			t.Fatalf("Analyze err = %v", err)
		}
		if !m.Incomplete {
			t.Fatalf("expected Incomplete=true, got false (warnings=%v)", m.Warnings)
		}
		if !containsString(m.Warnings, "former embed owner unavailable: legacy/doc.md") {
			t.Fatalf("missing unavailable-owner warning: %v", m.Warnings)
		}
		classes := changeClassMap(m)
		if classes["legacy/doc.md"] != "unknown" {
			t.Fatalf("legacy/doc.md classification = %q, want unknown", classes["legacy/doc.md"])
		}
		if !containsString(m.UnknownChanges, "legacy/doc.md") {
			t.Fatalf("legacy/doc.md missing from UnknownChanges: %v", m.UnknownChanges)
		}
		if classes["README.md"] != "excluded_document" {
			t.Fatalf("README.md classification = %q, want excluded_document", classes["README.md"])
		}
		for _, sd := range s.Seeds {
			if strings.Contains(sd.Reason, "legacy/doc.md") {
				t.Fatalf("unexpected seed for empty-id owner: %+v", sd)
			}
		}
	})

	t.Run("go_mod_former_owner", func(t *testing.T) {
		files := map[string]string{
			"go.mod":   "module example.com/m\n\ngo 1.23\n",
			"main.go":  "package m\nfunc M() {}\n",
			"embed.go": "package m\nimport _ \"embed\"\n//go:embed go.mod\nvar mod string\n",
		}
		root := fixture(t, files)
		if err := os.Remove(filepath.Join(root, "embed.go")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, root, "go.mod", "module example.com/m\n\ngo 1.23\n// updated\n")
		commit(t, root)

		s, m, err := Analyze(context.Background(), root, "HEAD^")
		if err != nil || m.Incomplete {
			t.Fatalf("err=%v incomplete=%v warnings=%v", err, m.Incomplete, m.Warnings)
		}
		classes := changeClassMap(m)
		if classes["go.mod"] != "module" {
			t.Fatalf("go.mod classification = %q, want module", classes["go.mod"])
		}
		foundModuleSeed := false
		for _, sd := range s.Seeds {
			if strings.HasPrefix(sd.Reason, "former_embed") {
				t.Fatalf("unexpected former_embed seed for go.mod: %+v", sd)
			}
			if sd.ID == "pkg:example.com/m" && sd.Risk == 3 && sd.Reason == "module_changed:go.mod" {
				foundModuleSeed = true
			}
		}
		if !foundModuleSeed {
			t.Fatalf("missing module_changed:go.mod seed in %+v", s.Seeds)
		}
	})
}
