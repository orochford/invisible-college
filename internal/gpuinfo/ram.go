package gpuinfo

import (
	"context"
	"os"
	"strconv"
	"strings"
)

// RAMMB is the computer's memory in MB (0 when unknown).
func RAMMB(ctx context.Context) int {
	switch GOOS {
	case "linux":
		b, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return 0
		}
		for _, l := range strings.Split(string(b), "\n") {
			if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemTotal:" {
				kb, _ := strconv.Atoi(f[1])
				return kb / 1024
			}
		}
	case "darwin":
		out, _ := Runner(ctx, "sysctl", "-n", "hw.memsize")
		n, _ := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
		return int(n >> 20)
	case "windows":
		return windowsRAMMB()
	}
	return 0
}
