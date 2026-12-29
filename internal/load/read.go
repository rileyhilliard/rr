package load

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/monitor"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Choose on the host so a reading takes one session, even the first time.
// Run the script through sh because the login shell may be fish.
const command = `sh -c 'if test -r /proc/stat; then
grep "^cpu" /proc/stat && echo --- && cat /proc/meminfo
else
top -l 2 -s 1 -n 0 && echo --- && vm_stat && sysctl hw.memsize && echo --- && sysctl -n hw.ncpu
fi'`

func read(ctx context.Context, client sshutil.SSHClient) (sample, error) {
	if ctx.Err() != nil {
		return sample{}, ctx.Err()
	}
	if _, local := client.(*host.LocalClient); local {
		if runtime.GOOS == "linux" {
			return linuxFiles()
		}
		return darwinCommands(ctx)
	}
	out, err := remote(ctx, client)
	if err != nil {
		return sample{}, err
	}
	parts := strings.Split(string(out), monitor.OutputSeparator+"\n")
	switch len(parts) {
	case 2:
		return linux(parts[0], parts[1]), nil
	case 3:
		return darwin(parts[0], parts[1], parts[2]), nil
	}
	return sample{}, nil
}

func remote(ctx context.Context, client sshutil.SSHClient) ([]byte, error) {
	session, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	// Only close this session. Exec would also retry a refused session
	// by taking one back from the user's command watcher.
	stop := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer func() {
		if stop() {
			_ = session.Close()
		}
	}()
	runner, ok := session.(interface{ Output(string) ([]byte, error) })
	if !ok {
		return nil, nil // a session that only supports liveness checks
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return runner.Output(command)
}

func linuxFiles() (sample, error) {
	stat, err := os.ReadFile("/proc/stat")
	if err != nil {
		return sample{}, err
	}
	mem, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return sample{}, err
	}
	return linux(string(stat), string(mem)), nil
}

// Run top directly so cancellation stops it even during its one-second wait.
func darwinCommands(ctx context.Context) (sample, error) {
	top, err := exec.CommandContext(ctx, "top", "-l", "2", "-s", "1", "-n", "0").Output()
	if err != nil {
		return sample{}, err
	}
	vm, err := exec.CommandContext(ctx, "vm_stat").Output()
	if err != nil {
		return sample{}, err
	}
	total, err := exec.CommandContext(ctx, "sysctl", "hw.memsize").Output()
	if err != nil {
		return sample{}, err
	}
	cores, err := exec.CommandContext(ctx, "sysctl", "-n", "hw.ncpu").Output()
	if err != nil {
		return sample{}, err
	}
	return darwin(string(top), string(vm)+string(total), string(cores)), nil
}

func linux(stat, mem string) sample {
	all, cores, err := monitor.ParseLinuxCPU(stat)
	if err != nil || all.Total <= 0 {
		return sample{}
	}
	ram, err := monitor.ParseLinuxMemory(mem)
	if err != nil || ram.TotalBytes <= 0 {
		return sample{}
	}
	return sample{cores: len(cores), counters: all, mem: memoryPercent(ram)}
}

func darwin(top, vm, ncpu string) sample {
	cores, err := strconv.Atoi(strings.TrimSpace(ncpu))
	if err != nil || cores <= 0 {
		return sample{}
	}
	cpu, err := monitor.ParseDarwinCPU(top)
	if err != nil || !strings.Contains(top, "CPU usage:") || !strings.Contains(top, "% idle") {
		return sample{}
	}
	if !(cpu.Percent >= 0 && cpu.Percent <= 100) {
		return sample{} // NaN would make the entire JSON result unwritable
	}
	ram, err := monitor.ParseDarwinMemory(vm)
	if err != nil || ram.TotalBytes <= 0 {
		return sample{}
	}
	return sample{cores: cores, cpu: cpu.Percent, mem: memoryPercent(ram)}
}

func memoryPercent(ram *monitor.RAMMetrics) float64 {
	return 100 * float64(ram.UsedBytes) / float64(ram.TotalBytes)
}
