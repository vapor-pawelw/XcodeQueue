package assets

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"testing"

	"xcodequeue/internal/ports"
)

const benchmarkLFSPaths = 20866

func BenchmarkLFS(b *testing.B) {
	request, names := benchmarkFixture(b)
	b.Run("discovery", func(b *testing.B) {
		for _, tc := range []struct {
			label string
			paths []string
			count int
		}{
			{"all", nil, len(names)},
			{"explicit_32", names[:32], 32},
			{"explicit_16000", names[:16000], 16000},
		} {
			b.Run(tc.label, func(b *testing.B) {
				for b.Loop() {
					pointers, err := commitPointers(b.Context(), request.Registration.Builder.Path, request.Commit, tc.paths)
					if err != nil || len(pointers) != tc.count {
						b.Fatalf("found %d pointers, wanted %d (%v)", len(pointers), tc.count, err)
					}
				}
			})
		}
	})
	b.Run("preflight", func(b *testing.B) {
		builder := request.Registration.Builder.Path
		for _, tc := range []struct {
			label string
			paths []string
		}{
			{"all", nil},
			{"explicit_32", names[:32]},
			{"explicit_16000", names[:16000]},
		} {
			b.Run(tc.label, func(b *testing.B) {
				request := request
				request.RequiredPaths = tc.paths
				b.Run("pointers", func(b *testing.B) {
					for b.Loop() {
						b.StopTimer()
						runGit(b, builder, "checkout", "-f", "HEAD", "--", ".")
						b.StartTimer()
						benchmarkMaterialize(b, request)
					}
				})
				b.Run("payloads", func(b *testing.B) {
					benchmarkMaterialize(b, request)
					for b.Loop() {
						benchmarkMaterialize(b, request)
					}
				})
			})
		}
	})
}

func benchmarkMaterialize(b *testing.B, request ports.AssetRequest) {
	b.Helper()
	if diags, err := (Materializer{}).Materialize(b.Context(), request); err != nil || len(diags) != 0 {
		b.Fatalf("materialize: %v, %v", diags, err)
	}
}

func benchmarkFixture(b *testing.B) (ports.AssetRequest, []string) {
	files := make(map[string][]byte, benchmarkLFSPaths)
	names := make([]string, benchmarkLFSPaths)
	payload := make([]byte, 4096)
	for i := range names {
		name := fmt.Sprintf("Vendor/group-%02d/asset-%05d.bin", i%64, i)
		binary.LittleEndian.PutUint64(payload, uint64(i))
		files[name] = pointerFor(payload)
		names[i] = name
	}
	for i := range 4096 {
		files[fmt.Sprintf("Sources/group-%02d/file-%05d.txt", i%64, i)] = []byte(fmt.Sprintf("source file %d\n", i))
	}
	request := stagedRepo(b, files)
	bindAssetBuilder(b, &request, 0)
	objects := filepath.Join(request.Registration.Repository.GitCommonDir, "lfs", "objects")
	for i := range names {
		binary.LittleEndian.PutUint64(payload, uint64(i))
		oid := fmt.Sprintf("%x", sha256.Sum256(payload))
		write(b, filepath.Join(objects, oid[:2], oid[2:4], oid), payload)
	}
	return request, names
}
