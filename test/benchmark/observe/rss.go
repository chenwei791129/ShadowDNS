package observe

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// RSS samples the process's current resident bytes even before metrics are up.
func RSS(ctx context.Context, pid int) (uint64, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("invalid PID %d", pid)
	}
	switch runtime.GOOS {
	case "linux":
		f, err := os.Open(fmt.Sprintf("/proc/%d/statm", pid))
		if err != nil {
			return 0, err
		}
		defer func() { _ = f.Close() }()
		var virtual, resident uint64
		if _, err := fmt.Fscan(f, &virtual, &resident); err != nil {
			return 0, fmt.Errorf("read statm for PID %d: %w", pid, err)
		}
		return resident * uint64(os.Getpagesize()), nil
	case "darwin":
		ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		cmd := exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "rss=")
		cmd.WaitDelay = 100 * time.Millisecond
		out, err := cmd.Output()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		if err != nil {
			return 0, fmt.Errorf("read RSS for PID %d: %w", pid, err)
		}
		kib, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return 0, err
		}
		return kib * 1024, nil
	default:
		return 0, fmt.Errorf("RSS unavailable on %s", runtime.GOOS)
	}
}
