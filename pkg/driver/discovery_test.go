package driver

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/fabiendupont/k8s-dra-driver-time-share/pkg/timeslot"
)

const testNodeName = "test-node"

func sliceBaseName() string {
	return testNodeName + "-" + testDriverName
}

func newSlicePublisher(client kubernetes.Interface, maxDevicesPerSlice int) *SlicePublisher {
	return NewSlicePublisher(client, testDriverName, testNodeName, SliceModePacked, maxDevicesPerSlice)
}

func newPerCorePublisher(client kubernetes.Interface, maxDevicesPerSlice int) *SlicePublisher {
	return NewSlicePublisher(client, testDriverName, testNodeName, SliceModePerCore, maxDevicesPerSlice)
}

func newPartitions(t *testing.T, cores, slotCount int) []*timeslot.CorePartition {
	t.Helper()
	partitions, err := timeslot.PartitionNode(&timeslot.NodeConfig{
		Cores:     makeCores(cores),
		Period:    1 * time.Millisecond,
		SlotCount: slotCount,
	})
	if err != nil {
		t.Fatalf("partitioning cores: %v", err)
	}
	return partitions
}

func makeCores(n int) []int {
	cores := make([]int, n)
	for i := range cores {
		cores[i] = i
	}
	return cores
}

func listSlices(t *testing.T, client *fake.Clientset) []resourceapi.ResourceSlice {
	t.Helper()
	list, err := client.ResourceV1().ResourceSlices().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing ResourceSlices: %v", err)
	}
	return list.Items
}

func getSlice(t *testing.T, client *fake.Clientset, name string) *resourceapi.ResourceSlice {
	t.Helper()
	slice, err := client.ResourceV1().ResourceSlices().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting ResourceSlice %s: %v", name, err)
	}
	return slice
}

func TestNewSlicePublisherClampsMaxDevices(t *testing.T) {
	tests := []struct {
		name     string
		request  int
		expected int
	}{
		{name: "zero uses default", request: 0, expected: DefaultMaxDevicesPerSlice},
		{name: "negative uses default", request: -5, expected: DefaultMaxDevicesPerSlice},
		{name: "above API limit is clamped", request: 1000, expected: resourceSliceMaxDevices},
		{name: "valid value kept", request: 64, expected: 64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sp := newSlicePublisher(fake.NewSimpleClientset(), tt.request)
			if sp.maxDevicesPerSlice != tt.expected {
				t.Fatalf("maxDevicesPerSlice = %d, want %d", sp.maxDevicesPerSlice, tt.expected)
			}
		})
	}
}

func TestPublishSlicesSingleShard(t *testing.T) {
	client := fake.NewSimpleClientset()
	sp := newSlicePublisher(client, DefaultMaxDevicesPerSlice)

	if err := sp.PublishSlices(context.Background(), newPartitions(t, 2, 2)); err != nil {
		t.Fatalf("PublishSlices failed: %v", err)
	}

	slices := listSlices(t, client)
	if len(slices) != 1 {
		t.Fatalf("got %d slices, want 1", len(slices))
	}
	slice := slices[0]
	if want := sliceBaseName(); slice.Name != want {
		t.Fatalf("slice name = %q, want %q", slice.Name, want)
	}
	if len(slice.Spec.Devices) != 4 {
		t.Fatalf("got %d devices, want 4", len(slice.Spec.Devices))
	}
	if slice.Spec.Pool.ResourceSliceCount != 1 {
		t.Fatalf("resourceSliceCount = %d, want 1", slice.Spec.Pool.ResourceSliceCount)
	}
	if slice.Spec.Pool.Generation != 1 {
		t.Fatalf("generation = %d, want 1 for a fresh pool", slice.Spec.Pool.Generation)
	}
	if slice.Spec.Pool.Name != testNodeName {
		t.Fatalf("pool name = %q, want %q", slice.Spec.Pool.Name, testNodeName)
	}
}

func TestPublishSlicesShardsDevices(t *testing.T) {
	client := fake.NewSimpleClientset()
	// 5 cores x 2 slots = 10 devices, shard size 3 -> 4 slices (3+3+3+1).
	sp := newSlicePublisher(client, 3)

	if err := sp.PublishSlices(context.Background(), newPartitions(t, 5, 2)); err != nil {
		t.Fatalf("PublishSlices failed: %v", err)
	}

	slices := listSlices(t, client)
	if len(slices) != 4 {
		t.Fatalf("got %d slices, want 4", len(slices))
	}

	base := sliceBaseName()
	wantCounts := map[string]int{
		base:        3,
		base + "-1": 3,
		base + "-2": 3,
		base + "-3": 1,
	}

	deviceNames := make(map[string]struct{})
	for name, want := range wantCounts {
		slice := getSlice(t, client, name)
		if len(slice.Spec.Devices) != want {
			t.Fatalf("slice %s: got %d devices, want %d", name, len(slice.Spec.Devices), want)
		}
		if slice.Spec.Pool.ResourceSliceCount != 4 {
			t.Fatalf("slice %s: resourceSliceCount = %d, want 4", name, slice.Spec.Pool.ResourceSliceCount)
		}
		if slice.Spec.Pool.Generation != 1 {
			t.Fatalf("slice %s: generation = %d, want 1", name, slice.Spec.Pool.Generation)
		}
		for _, dev := range slice.Spec.Devices {
			if _, dup := deviceNames[dev.Name]; dup {
				t.Fatalf("device %q appears in more than one slice", dev.Name)
			}
			deviceNames[dev.Name] = struct{}{}
		}
	}
	if len(deviceNames) != 10 {
		t.Fatalf("got %d unique devices across shards, want 10", len(deviceNames))
	}
}

func TestPublishSlicesAboveAPILimit(t *testing.T) {
	client := fake.NewSimpleClientset()
	// 30 cores x 5 slots = 150 devices > the API limit of 128, so the
	// default shard size must split the pool into two slices.
	sp := newSlicePublisher(client, DefaultMaxDevicesPerSlice)

	if err := sp.PublishSlices(context.Background(), newPartitions(t, 30, 5)); err != nil {
		t.Fatalf("PublishSlices failed: %v", err)
	}

	slices := listSlices(t, client)
	if len(slices) != 2 {
		t.Fatalf("got %d slices, want 2", len(slices))
	}
	total := 0
	for _, slice := range slices {
		if len(slice.Spec.Devices) > resourceSliceMaxDevices {
			t.Fatalf("slice %s has %d devices, above the API limit of %d",
				slice.Name, len(slice.Spec.Devices), resourceSliceMaxDevices)
		}
		total += len(slice.Spec.Devices)
	}
	if total != 150 {
		t.Fatalf("got %d devices across slices, want 150", total)
	}
}

func TestPublishSlicesGenerationStability(t *testing.T) {
	client := fake.NewSimpleClientset()
	sp := newSlicePublisher(client, DefaultMaxDevicesPerSlice)

	partitions := newPartitions(t, 2, 2)
	if err := sp.PublishSlices(context.Background(), partitions); err != nil {
		t.Fatalf("first PublishSlices failed: %v", err)
	}

	// Republishing the same content must not bump the generation.
	if err := sp.PublishSlices(context.Background(), partitions); err != nil {
		t.Fatalf("second PublishSlices failed: %v", err)
	}
	slice := getSlice(t, client, sliceBaseName())
	if slice.Spec.Pool.Generation != 1 {
		t.Fatalf("generation = %d after unchanged republish, want 1", slice.Spec.Pool.Generation)
	}

	// Changing the device set must bump the generation.
	if err := sp.PublishSlices(context.Background(), newPartitions(t, 2, 3)); err != nil {
		t.Fatalf("third PublishSlices failed: %v", err)
	}
	slice = getSlice(t, client, sliceBaseName())
	if slice.Spec.Pool.Generation != 2 {
		t.Fatalf("generation = %d after device set change, want 2", slice.Spec.Pool.Generation)
	}
	if len(slice.Spec.Devices) != 6 {
		t.Fatalf("got %d devices, want 6", len(slice.Spec.Devices))
	}
}

func TestPublishSlicesDeletesStaleShards(t *testing.T) {
	client := fake.NewSimpleClientset()
	// Start with a small shard size to force multiple slices.
	small := newSlicePublisher(client, 2)
	if err := small.PublishSlices(context.Background(), newPartitions(t, 2, 2)); err != nil {
		t.Fatalf("PublishSlices with small shards failed: %v", err)
	}
	if got := len(listSlices(t, client)); got != 2 {
		t.Fatalf("got %d slices, want 2", got)
	}

	// Republish the same devices with a larger shard size: the pool must
	// collapse to a single slice and the extra shard must be deleted.
	large := newSlicePublisher(client, DefaultMaxDevicesPerSlice)
	if err := large.PublishSlices(context.Background(), newPartitions(t, 2, 2)); err != nil {
		t.Fatalf("PublishSlices with large shards failed: %v", err)
	}

	slices := listSlices(t, client)
	if len(slices) != 1 {
		t.Fatalf("got %d slices after re-sharding, want 1", len(slices))
	}
	if len(slices[0].Spec.Devices) != 4 {
		t.Fatalf("got %d devices, want 4", len(slices[0].Spec.Devices))
	}
}

func TestDeleteSlices(t *testing.T) {
	client := fake.NewSimpleClientset()
	sp := newSlicePublisher(client, 2)
	if err := sp.PublishSlices(context.Background(), newPartitions(t, 3, 2)); err != nil {
		t.Fatalf("PublishSlices failed: %v", err)
	}
	if got := len(listSlices(t, client)); got != 3 {
		t.Fatalf("got %d slices, want 3", got)
	}

	if err := sp.DeleteSlices(context.Background()); err != nil {
		t.Fatalf("DeleteSlices failed: %v", err)
	}
	if got := len(listSlices(t, client)); got != 0 {
		t.Fatalf("got %d slices after deletion, want 0", got)
	}

	// Deleting an already-empty pool must succeed.
	if err := sp.DeleteSlices(context.Background()); err != nil {
		t.Fatalf("DeleteSlices on empty pool failed: %v", err)
	}
}

func TestPublishSlicesIgnoresOtherPools(t *testing.T) {
	client := fake.NewSimpleClientset()

	// A slice from the same driver but a different node's pool.
	other := &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "other-node-" + testDriverName},
		Spec: resourceapi.ResourceSliceSpec{
			Driver:   testDriverName,
			NodeName: stringPtr("other-node"),
			Pool:     resourceapi.ResourcePool{Name: "other-node", Generation: 7, ResourceSliceCount: 1},
		},
	}
	if _, err := client.ResourceV1().ResourceSlices().Create(context.Background(), other, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating other pool slice: %v", err)
	}

	sp := newSlicePublisher(client, DefaultMaxDevicesPerSlice)
	if err := sp.PublishSlices(context.Background(), newPartitions(t, 2, 2)); err != nil {
		t.Fatalf("PublishSlices failed: %v", err)
	}

	// The other pool's slice must be untouched.
	slices := listSlices(t, client)
	if len(slices) != 2 {
		t.Fatalf("got %d slices, want 2", len(slices))
	}
	getSlice(t, client, "other-node-"+testDriverName)
}

func TestPublishSlicesSetsOwnerReference(t *testing.T) {
	client := fake.NewSimpleClientset()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testNodeName, UID: "node-uid"}}
	if _, err := client.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating node: %v", err)
	}

	sp := newSlicePublisher(client, DefaultMaxDevicesPerSlice)
	if err := sp.PublishSlices(context.Background(), newPartitions(t, 1, 2)); err != nil {
		t.Fatalf("PublishSlices failed: %v", err)
	}

	slice := getSlice(t, client, sliceBaseName())
	if len(slice.OwnerReferences) != 1 {
		t.Fatalf("got %d owner references, want 1", len(slice.OwnerReferences))
	}
	ref := slice.OwnerReferences[0]
	if ref.Kind != "Node" || ref.Name != testNodeName || ref.UID != "node-uid" {
		t.Fatalf("unexpected owner reference: %+v", ref)
	}
}

func TestParseSliceMode(t *testing.T) {
	for _, mode := range []string{"packed", "per-core"} {
		got, err := ParseSliceMode(mode)
		if err != nil {
			t.Fatalf("ParseSliceMode(%q) failed: %v", mode, err)
		}
		if got != SliceMode(mode) {
			t.Fatalf("ParseSliceMode(%q) = %q, want %q", mode, got, mode)
		}
	}
	if _, err := ParseSliceMode("per-gpu"); err == nil {
		t.Fatal("ParseSliceMode accepted an invalid mode")
	}
}

func TestPublishSlicesPerCoreMode(t *testing.T) {
	client := fake.NewSimpleClientset()
	sp := newPerCorePublisher(client, DefaultMaxDevicesPerSlice)

	if err := sp.PublishSlices(context.Background(), newPartitions(t, 3, 2)); err != nil {
		t.Fatalf("PublishSlices failed: %v", err)
	}

	slices := listSlices(t, client)
	if len(slices) != 3 {
		t.Fatalf("got %d slices, want 3 (one per core)", len(slices))
	}

	base := sliceBaseName()
	deviceNames := make(map[string]struct{})
	for _, core := range []int{0, 1, 2} {
		slice := getSlice(t, client, fmt.Sprintf("%s-core%d", base, core))
		if len(slice.Spec.Devices) != 2 {
			t.Fatalf("slice for core %d: got %d devices, want 2", core, len(slice.Spec.Devices))
		}
		if slice.Spec.Pool.ResourceSliceCount != 3 {
			t.Fatalf("slice for core %d: resourceSliceCount = %d, want 3", core, slice.Spec.Pool.ResourceSliceCount)
		}
		if slice.Spec.Pool.Generation != 1 {
			t.Fatalf("slice for core %d: generation = %d, want 1", core, slice.Spec.Pool.Generation)
		}
		if slice.Spec.Pool.Name != testNodeName {
			t.Fatalf("slice for core %d: pool name = %q, want %q", core, slice.Spec.Pool.Name, testNodeName)
		}
		for _, dev := range slice.Spec.Devices {
			if _, dup := deviceNames[dev.Name]; dup {
				t.Fatalf("device %q appears in more than one slice", dev.Name)
			}
			deviceNames[dev.Name] = struct{}{}
		}
	}
	if len(deviceNames) != 6 {
		t.Fatalf("got %d unique devices across slices, want 6", len(deviceNames))
	}
}

func TestPublishSlicesPerCoreModeSplitsLargeCores(t *testing.T) {
	client := fake.NewSimpleClientset()
	// Per-core mode with a shard size below the slots per core: each core's
	// devices must be split across further slices instead of exceeding the
	// cap.
	sp := newPerCorePublisher(client, 1)

	if err := sp.PublishSlices(context.Background(), newPartitions(t, 2, 2)); err != nil {
		t.Fatalf("PublishSlices failed: %v", err)
	}

	base := sliceBaseName()
	wantNames := []string{
		base + "-core0",
		base + "-core0-1",
		base + "-core1",
		base + "-core1-1",
	}
	slices := listSlices(t, client)
	if len(slices) != len(wantNames) {
		t.Fatalf("got %d slices, want %d", len(slices), len(wantNames))
	}
	for _, name := range wantNames {
		slice := getSlice(t, client, name)
		if len(slice.Spec.Devices) != 1 {
			t.Fatalf("slice %s: got %d devices, want 1", name, len(slice.Spec.Devices))
		}
		if slice.Spec.Pool.ResourceSliceCount != int64(len(wantNames)) {
			t.Fatalf("slice %s: resourceSliceCount = %d, want %d", name, slice.Spec.Pool.ResourceSliceCount, len(wantNames))
		}
	}
}

func TestPublishSlicesModeSwitchCleansUp(t *testing.T) {
	client := fake.NewSimpleClientset()

	// Start in per-core mode.
	perCore := newPerCorePublisher(client, DefaultMaxDevicesPerSlice)
	if err := perCore.PublishSlices(context.Background(), newPartitions(t, 2, 2)); err != nil {
		t.Fatalf("PublishSlices in per-core mode failed: %v", err)
	}
	if got := len(listSlices(t, client)); got != 2 {
		t.Fatalf("got %d slices after per-core publish, want 2", got)
	}

	// Switch to packed mode with the same devices: the core-indexed slices
	// must be replaced by the single packed slice.
	packed := newSlicePublisher(client, DefaultMaxDevicesPerSlice)
	if err := packed.PublishSlices(context.Background(), newPartitions(t, 2, 2)); err != nil {
		t.Fatalf("PublishSlices in packed mode failed: %v", err)
	}

	slices := listSlices(t, client)
	if len(slices) != 1 {
		t.Fatalf("got %d slices after mode switch, want 1", len(slices))
	}
	base := sliceBaseName()
	if slices[0].Name != base {
		t.Fatalf("slice name = %q, want %q", slices[0].Name, base)
	}
	if len(slices[0].Spec.Devices) != 4 {
		t.Fatalf("got %d devices, want 4", len(slices[0].Spec.Devices))
	}

	// Switch back to per-core mode: the packed slice must be replaced by
	// the core-indexed slices.
	if err := perCore.PublishSlices(context.Background(), newPartitions(t, 2, 2)); err != nil {
		t.Fatalf("PublishSlices back in per-core mode failed: %v", err)
	}
	slices = listSlices(t, client)
	if len(slices) != 2 {
		t.Fatalf("got %d slices after switching back to per-core, want 2", len(slices))
	}
	getSlice(t, client, base+"-core0")
	getSlice(t, client, base+"-core1")
}

func TestPublishSlicesPerCoreModeGenerationStability(t *testing.T) {
	client := fake.NewSimpleClientset()
	sp := newPerCorePublisher(client, DefaultMaxDevicesPerSlice)

	partitions := newPartitions(t, 2, 2)
	if err := sp.PublishSlices(context.Background(), partitions); err != nil {
		t.Fatalf("first PublishSlices failed: %v", err)
	}
	if err := sp.PublishSlices(context.Background(), partitions); err != nil {
		t.Fatalf("second PublishSlices failed: %v", err)
	}
	for _, core := range []int{0, 1} {
		slice := getSlice(t, client, fmt.Sprintf("%s-core%d", sliceBaseName(), core))
		if slice.Spec.Pool.Generation != 1 {
			t.Fatalf("core %d: generation = %d after unchanged republish, want 1", core, slice.Spec.Pool.Generation)
		}
	}
}

func TestPublishSlicesLabels(t *testing.T) {
	client := fake.NewSimpleClientset()

	// Packed mode: every slice carries the node label, no core label.
	packed := newSlicePublisher(client, DefaultMaxDevicesPerSlice)
	if err := packed.PublishSlices(context.Background(), newPartitions(t, 2, 2)); err != nil {
		t.Fatalf("PublishSlices in packed mode failed: %v", err)
	}
	slice := getSlice(t, client, sliceBaseName())
	if got := slice.Labels[testDriverName+"/node"]; got != testNodeName {
		t.Fatalf("packed: node label = %q, want %q", got, testNodeName)
	}
	if _, ok := slice.Labels[testDriverName+"/core"]; ok {
		t.Fatal("packed: unexpected core label on a mixed-core slice")
	}

	// Per-core mode: each slice also carries the core label.
	perCore := newPerCorePublisher(client, DefaultMaxDevicesPerSlice)
	if err := perCore.PublishSlices(context.Background(), newPartitions(t, 2, 2)); err != nil {
		t.Fatalf("PublishSlices in per-core mode failed: %v", err)
	}
	for _, core := range []int{0, 1} {
		slice := getSlice(t, client, fmt.Sprintf("%s-core%d", sliceBaseName(), core))
		if got := slice.Labels[testDriverName+"/node"]; got != testNodeName {
			t.Fatalf("core %d: node label = %q, want %q", core, got, testNodeName)
		}
		if got := slice.Labels[testDriverName+"/core"]; got != fmt.Sprint(core) {
			t.Fatalf("core %d: core label = %q, want %q", core, got, fmt.Sprint(core))
		}
	}
}

func TestSliceLabelsTruncateLongNodeNames(t *testing.T) {
	longNode := strings.Repeat("n", 80)
	sp := NewSlicePublisher(fake.NewSimpleClientset(), testDriverName, longNode, SliceModePacked, DefaultMaxDevicesPerSlice)
	labels := sp.sliceLabels(nil)
	got := labels[testDriverName+"/node"]
	if len(got) != 63 {
		t.Fatalf("node label length = %d, want 63 (label value limit)", len(got))
	}
}

// TestPublishSlicesAdoptsLegacySlice simulates upgrading from a previous
// release: the old driver published a single slice with the same name but
// no pool generation and no labels. The new publisher must adopt and update
// it in place — same name, labels added, generation stable when devices are
// unchanged — rather than deleting and recreating it.
func TestPublishSlicesAdoptsLegacySlice(t *testing.T) {
	client := fake.NewSimpleClientset()

	partitions := newPartitions(t, 2, 2)

	// Build the same devices the current publisher produces; the legacy
	// release wrote identical device content, only the pool generation
	// and labels were absent.
	sp := newSlicePublisher(client, DefaultMaxDevicesPerSlice)
	perCore := sp.buildDevicesPerCore(partitions)
	var legacyDevices []resourceapi.Device
	for _, devices := range perCore {
		legacyDevices = append(legacyDevices, devices...)
	}

	legacy := &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: sliceBaseName()},
		Spec: resourceapi.ResourceSliceSpec{
			Driver:   testDriverName,
			NodeName: stringPtr(testNodeName),
			Pool:     resourceapi.ResourcePool{Name: testNodeName, ResourceSliceCount: 1},
			Devices:  legacyDevices,
		},
	}
	if _, err := client.ResourceV1().ResourceSlices().Create(context.Background(), legacy, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating legacy slice: %v", err)
	}

	// Upgrade: publish with the current driver.
	if err := sp.PublishSlices(context.Background(), partitions); err != nil {
		t.Fatalf("PublishSlices failed: %v", err)
	}

	slices := listSlices(t, client)
	if len(slices) != 1 {
		t.Fatalf("got %d slices after upgrade, want 1 (in-place update, no recreation)", len(slices))
	}
	slice := slices[0]
	if slice.Name != sliceBaseName() {
		t.Fatalf("slice name = %q, want %q", slice.Name, sliceBaseName())
	}
	if len(slice.Spec.Devices) != 4 {
		t.Fatalf("got %d devices, want 4", len(slice.Spec.Devices))
	}
	// The legacy pool had generation 0 (unset); an unchanged device set
	// must keep it at 0 so consumers do not see a spurious refresh.
	if slice.Spec.Pool.Generation != 0 {
		t.Fatalf("generation = %d after upgrade with unchanged devices, want 0", slice.Spec.Pool.Generation)
	}
	// Labels must be added to the pre-existing slice.
	if got := slice.Labels[testDriverName+"/node"]; got != testNodeName {
		t.Fatalf("node label = %q, want %q", got, testNodeName)
	}
}
