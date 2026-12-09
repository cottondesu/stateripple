package adapters

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkGoPreflight(b *testing.B) {
	for _, sources := range []int{10, 100, 1000} {
		b.Run(fmt.Sprint(sources), func(b *testing.B) {
			root := b.TempDir()
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.invalid/perf\ngo 1.23\n"), 0o600); err != nil {
				b.Fatal(err)
			}
			files := sources
			if sources == 1000 {
				files += 9000
			}
			for i := 0; i < files; i++ {
				dir := fmt.Sprintf("pkg%04d", i/10)
				name := fmt.Sprintf("source%05d.go", i)
				if i >= sources {
					dir, name = "assets", fmt.Sprintf("asset%05d.txt", i)
				}
				if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
					b.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, dir, name), []byte("package fixture\n"), 0o600); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := preflightGoFiles(context.Background(), root, preflightEntryLimit); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
