package deadline

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func findQEMUPID(procRoot, sandboxID string) (int, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, fmt.Errorf("reading %s: %w", procRoot, err)
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}

		commBytes, err := os.ReadFile(filepath.Join(procRoot, entry.Name(), "comm"))
		if err != nil {
			continue
		}
		comm := strings.TrimSpace(string(commBytes))
		if !strings.HasPrefix(comm, "qemu") && comm != "cloud-hypervisor" {
			continue
		}

		cmdlineBytes, err := os.ReadFile(filepath.Join(procRoot, entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(string(cmdlineBytes), "\x00")
		for _, arg := range args {
			if strings.Contains(arg, sandboxID) {
				return pid, nil
			}
		}
	}

	return 0, fmt.Errorf("no QEMU process found for sandbox %q", sandboxID)
}

func findVCPUThread(procRoot string, qemuPID, vcpuIndex int) (int, error) {
	taskDir := filepath.Join(procRoot, strconv.Itoa(qemuPID), "task")
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return 0, fmt.Errorf("reading %s: %w", taskDir, err)
	}

	target := fmt.Sprintf("CPU %d/KVM", vcpuIndex)
	for _, entry := range entries {
		tid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		commBytes, err := os.ReadFile(filepath.Join(taskDir, entry.Name(), "comm"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(commBytes)) == target {
			return tid, nil
		}
	}

	return 0, fmt.Errorf("vCPU thread %d not found in QEMU pid %d", vcpuIndex, qemuPID)
}

func applyKata(state *OCIState, vcpu, core int, runtimeNs, periodNs uint64) error {
	sandboxID := state.Annotations["io.kubernetes.cri.sandbox-id"]
	if sandboxID == "" {
		sandboxID = state.Annotations["io.kubernetes.cri-o.sandbox-id"]
	}
	if sandboxID == "" {
		sandboxID = state.ID
	}

	qemuPID, err := findQEMUPID("/proc", sandboxID)
	if err != nil {
		return fmt.Errorf("finding QEMU process: %w", err)
	}

	tid, err := findVCPUThread("/proc", qemuPID, vcpu)
	if err != nil {
		return fmt.Errorf("finding vCPU thread: %w", err)
	}

	if err := SetAffinity(tid, []int{core}); err != nil {
		return fmt.Errorf("sched_setaffinity(tid=%d, core=%d): %w", tid, core, err)
	}

	if err := SetDeadline(tid, runtimeNs, periodNs, periodNs); err != nil {
		return fmt.Errorf("kernel may have CONFIG_RT_GROUP_SCHED=y (use kernel-rt): sched_setattr(tid=%d): %w",
			tid, err)
	}

	fmt.Fprintf(os.Stderr, "Applied SCHED_DEADLINE to Kata vCPU tid %d (sandbox=%s vcpu=%d core=%d runtime=%dns period=%dns)\n",
		tid, sandboxID, vcpu, core, runtimeNs, periodNs)
	return nil
}
