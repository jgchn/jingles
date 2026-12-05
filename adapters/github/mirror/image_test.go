package mirror

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

// largeRepo has 50 MB of delta-compressed snapshots: git's defaults peaked over
// 1.1 GiB cloning it (an OOM kill under a 1Gi controller), lowMemoryGit about 430 MiB.
const largeRepo = "inference-sim/accuracy-dashboard"

// mirrorPeakMiB is well under the GitHub adapter pod's 1Gi limit and well over
// what the settings need, so losing them fails here even on a runner whose fewer
// CPUs mean fewer git threads.
const mirrorPeakMiB = 700

// The GitHub adapter pod's clone of a large repo stays inside its memory limit
// (tests/test_image.py's check). It runs only in the adapter runtime image, under
// scripts/runtime-image-check.sh, which needs the network.
func TestImageMirrorCloneOfALargeRepoStaysSmall(t *testing.T) {
	if os.Getenv("JINGLES_IMAGE_TEST") != "1" {
		t.Skip("runs in the runtime image (scripts/runtime-image-check.sh)")
	}
	if runtime.GOOS != "linux" {
		t.Skip("ru_maxrss is KiB only on Linux")
	}
	m := &Mirrors{DataDir: t.TempDir()}
	if err := m.Sync(context.Background(), largeRepo, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(m.Dir(largeRepo), "HEAD")); err != nil {
		t.Fatal(err)
	}
	// The largest RSS of any finished descendant: git's index-pack.
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &ru); err != nil {
		t.Fatal(err)
	}
	peak := ru.Maxrss / 1024
	t.Logf("git peak RSS on %s: %d MiB", largeRepo, peak)
	if peak >= mirrorPeakMiB {
		t.Errorf("git peaked at %d MiB, over %d", peak, mirrorPeakMiB)
	}
}
