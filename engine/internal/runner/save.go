package runner

import (
	"fmt"
	"io"
	"strings"

	"github.com/jgchn/jingles/adapterkit/podkit"
)

// SaveUsage is jingles-save's usage line.
const SaveUsage = "usage: jingles-save DEST_IN_WORKTREE [--gzip] < DATA"

// maxSave bounds what jingles-save reads.
const maxSave = 64 << 20

// SaveMain is jingles-save: it writes stdin to DEST in the worktree
// (podkit.SaveDest), gzipped with --gzip, and returns the exit code. It needs a
// write checkout.
func SaveMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var dest string
	gz := false
	for _, a := range args {
		switch {
		case a == "--gzip" && !gz:
			gz = true
		case a != "" && !strings.HasPrefix(a, "-") && dest == "":
			dest = a
		default:
			fmt.Fprintln(stderr, SaveUsage)
			return podkit.ExitUsage
		}
	}
	if dest == "" {
		fmt.Fprintln(stderr, SaveUsage)
		return podkit.ExitUsage
	}
	if gz && !strings.HasSuffix(dest, ".gz") {
		fmt.Fprintln(stderr, "jingles-save: with --gzip the destination ends in .gz")
		return podkit.ExitUsage
	}
	path, err := podkit.SaveDest(dest)
	if err != nil {
		fmt.Fprintf(stderr, "jingles-save: %v\n", err)
		return podkit.ExitUsage
	}
	data, err := io.ReadAll(io.LimitReader(stdin, maxSave+1))
	if err != nil {
		fmt.Fprintf(stderr, "jingles-save: %v\n", err)
		return podkit.ExitFailed
	}
	if len(data) > maxSave {
		fmt.Fprintf(stderr, "jingles-save: over %d bytes\n", maxSave)
		return podkit.ExitFailed
	}
	msg, err := podkit.Save(path, dest, data, gz)
	if err != nil {
		fmt.Fprintf(stderr, "jingles-save: %v\n", err)
		return podkit.ExitFailed
	}
	fmt.Fprintln(stdout, msg)
	return 0
}
