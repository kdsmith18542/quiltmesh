// qm-tile validates a GGUF file and prints its tiles and manifest digest.
//
//	qm-tile [-manifest out.json] file.gguf...
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"time"

	s8 "github.com/kdsmith18542/quiltmesh/spikes/s8tiler"
)

func main() {
	out := flag.String("manifest", "", "write the canonical manifest JSON here (single file only)")
	flag.Parse()
	failed := false
	for _, path := range flag.Args() {
		if err := run(path, *out); err != nil {
			fmt.Printf("REJECT %s: %v\n", path, err)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}

func run(path, out string) error {
	fh, err := os.Open(path)
	if err != nil {
		return err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return err
	}
	t0 := time.Now()
	f, err := s8.Parse(fh, uint64(st.Size()))
	if err != nil {
		return err
	}
	parseTime := time.Since(t0)
	tiles := s8.Cut(f)
	t1 := time.Now()
	sum, err := s8.Hash(fh2(fh), tiles)
	if err != nil {
		return err
	}
	hashTime := time.Since(t1)
	m, err := s8.Manifest(path, f, sum, tiles)
	if err != nil {
		return err
	}
	d := sha256.Sum256(m)
	s := s8.Summarise(tiles)
	fmt.Printf("ACCEPT %s\n  arch=%s gguf=v%d align=%d keys=%d tensors=%d size=%d data_start=%d\n",
		path, f.Architecture, f.Version, f.Alignment, f.KeyCount, len(f.Tensors), f.Size, f.DataStart)
	fmt.Printf("  tiles=%d split_roles=%d len[min/median/max]=%d/%d/%d small(<1MiB)=%d big(>256MiB)=%d\n",
		s.Tiles, s.SplitRoles, s.MinLen, s.MedianLen, s.MaxLen, s.SmallUnder1MiB, s.Over256MiB)
	fmt.Printf("  file_sha256=%s\n  manifest_digest=man:%s\n  parse=%v hash=%v\n",
		sum, hex.EncodeToString(d[:]), parseTime.Round(time.Millisecond), hashTime.Round(time.Millisecond))
	if out != "" {
		return os.WriteFile(out, m, 0o644)
	}
	return nil
}

// fh2 rewinds the file for the hashing pass.
func fh2(fh *os.File) *os.File {
	if _, err := fh.Seek(0, 0); err != nil {
		panic(err)
	}
	return fh
}
