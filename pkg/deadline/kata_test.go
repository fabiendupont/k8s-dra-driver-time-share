package deadline

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func makeFakeTaskDir(t *testing.T, procRoot string, qemuPID, tid int, comm string) {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(qemuPID), "task", strconv.Itoa(tid))
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0644); err != nil {
		t.Fatalf("WriteFile comm: %v", err)
	}
}

func TestFindVCPUThread_found(t *testing.T) {
	procRoot := t.TempDir()
	const qemuPID = 1234
	const tid = 5678

	makeFakeTaskDir(t, procRoot, qemuPID, 100, "main")
	makeFakeTaskDir(t, procRoot, qemuPID, tid, "CPU 0/KVM")
	makeFakeTaskDir(t, procRoot, qemuPID, 5679, "CPU 1/KVM")

	got, err := findVCPUThread(procRoot, qemuPID, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != tid {
		t.Errorf("got TID %d, want %d", got, tid)
	}
}

func TestFindVCPUThread_notFound(t *testing.T) {
	procRoot := t.TempDir()
	const qemuPID = 1234

	makeFakeTaskDir(t, procRoot, qemuPID, 100, "main")
	makeFakeTaskDir(t, procRoot, qemuPID, 101, "CPU 1/KVM")

	_, err := findVCPUThread(procRoot, qemuPID, 0)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}
