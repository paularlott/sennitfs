package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// device counts what reached the block device in SYSFS, such as
// /sys/block/loop3: only there do the filesystem's journal and inodes show.
type device struct{ writes, bytes, flushes uint64 }

func readDevice(sys string) (d device) {
	b, err := os.ReadFile(sys + "/stat")
	check(err)
	var f [17]uint64
	for i, x := range strings.Fields(string(b)) {
		fmt.Sscan(x, &f[i])
	}
	return device{f[4], f[6] * 512, f[15]}
}

func inodes(dir string) uint64 {
	var s unix.Statfs_t
	check(unix.Statfs(dir, &s))
	return uint64(s.Files) - uint64(s.Ffree)
}

// benchWear stores small and large chunks and shows what that writes, for each
// chunk, once all of it is on the disk.
func benchWear(root, sys string, small, large int) {
	header("**Written to the disk for each chunk**, 64 writers",
		"Chunk", "Kind", "Sync", "Chunks/s", "Bytes written / bytes stored", "Flushes per 1000", "Files per chunk", "Reopen, s", "Deleting half: bytes written / bytes deleted")
	for _, x := range []struct{ size, count int }{{4 * kib, small}, {64 * kib, small / 8}, {mib, large}} {
		for _, kind := range kinds {
			for _, sync := range []bool{false, true} {
				n := x.count
				if sync {
					n /= 8
				}
				dir := filepath.Join(root, "wear")
				chunks := makeChunks(n, x.size)
				settle()
				was, files := readDevice(sys), inodes(root)
				begun := time.Now()
				s := open(dir, kind, sync)
				stamps, _ := putAll(s, chunks, 64)
				took := time.Since(begun)
				check(s.Close())
				unix.Sync()
				now := readDevice(sys)
				made := inodes(root) - files
				begun = time.Now()
				s = open(dir, kind, sync)
				reopen := time.Since(begun)
				mid := readDevice(sys)
				parallel(64, n/2, func(_ []byte, i int) { check(s.Delete(chunks[i*2].hash, stamps[i*2])) })
				check(s.Reclaim(context.Background()))
				check(s.Close())
				unix.Sync()
				end := readDevice(sys)
				row(size(x.size), kind, sync, fmt.Sprintf("%.0f", float64(n)/took.Seconds()),
					fmt.Sprintf("%.2f", float64(now.bytes-was.bytes)/float64(n*x.size)),
					fmt.Sprintf("%.1f", float64(now.flushes-was.flushes)/float64(n)*1000),
					fmt.Sprintf("%.3f", float64(made)/float64(n)), fmt.Sprintf("%.2f", reopen.Seconds()),
					fmt.Sprintf("%.2f", float64(end.bytes-mid.bytes)/float64(n/2*x.size)))
				check(os.RemoveAll(dir))
			}
		}
	}
}

func size(n int) string {
	if n >= mib {
		return fmt.Sprintf("%d MiB", n/mib)
	}
	return fmt.Sprintf("%d KiB", n/kib)
}
