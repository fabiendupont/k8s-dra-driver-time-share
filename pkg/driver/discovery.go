package driver

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"

	resourceapi "k8s.io/api/resource/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"github.com/fabiendupont/k8s-dra-driver-time-share/pkg/timeslot"
)

const (
	// resourceSliceMaxDevices is the hard limit on devices per ResourceSlice
	// enforced by kube-apiserver validation (resource.ResourceSliceMaxDevices
	// in Kubernetes). Publishing a slice with more devices is rejected, so the
	// driver must shard devices across multiple slices of the same pool when
	// a node has more slots than this.
	//
	// The limit drops to 64 when any device in the slice uses taints,
	// counter consumption, or list-type attributes (none of which this
	// driver publishes today), so it must not be raised beyond 128 here.
	resourceSliceMaxDevices = 128

	// DefaultMaxDevicesPerSlice is the default shard size for the packed
	// slice mode. It matches the API server hard limit, so sharding only
	// kicks in above it.
	DefaultMaxDevicesPerSlice = resourceSliceMaxDevices
)

// SliceMode defines how devices are grouped into ResourceSlices.
type SliceMode string

const (
	// SliceModePacked packs devices sequentially, up to MaxDevicesPerSlice
	// devices per slice. Slice names are positional: <node>-<driver>,
	// <node>-<driver>-1, ...
	SliceModePacked SliceMode = "packed"

	// SliceModePerCore publishes one slice per CPU core, so each core's
	// time-share block (its CorePartition) maps to one ResourceSlice named
	// <node>-<driver>-core<N>. This yields more, smaller slices with stable
	// per-core names. A core's devices are still split across further
	// slices if they exceed MaxDevicesPerSlice.
	SliceModePerCore SliceMode = "per-core"
)

// ParseSliceMode converts a slice mode string into a SliceMode.
func ParseSliceMode(s string) (SliceMode, error) {
	switch mode := SliceMode(s); mode {
	case SliceModePacked, SliceModePerCore:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid slice mode %q (must be %q or %q)",
			s, SliceModePacked, SliceModePerCore)
	}
}

// shard is one ResourceSlice to be published: its full name, the devices it
// contains, and the labels carried on the slice object.
type shard struct {
	name    string
	devices []resourceapi.Device
	labels  map[string]string
}

// SlicePublisher publishes and updates ResourceSlices for time slot devices.
//
// The Kubernetes API limits each ResourceSlice to 128 devices. To support
// nodes with more time slots than that, devices are sharded across multiple
// slices that all belong to the same ResourcePool (driver + pool name +
// generation). The scheduler merges all slices of a pool into a single
// allocation domain, so sharding is transparent to users.
type SlicePublisher struct {
	client             kubernetes.Interface
	driverName         string
	nodeName           string
	mode               SliceMode
	maxDevicesPerSlice int
}

// NewSlicePublisher creates a publisher that manages ResourceSlices.
//
// mode selects how devices are grouped into slices (see SliceMode).
// maxDevicesPerSlice caps how many devices a single slice may contain;
// values <= 0 select the default (128) and values above the API server hard
// limit are clamped to it.
func NewSlicePublisher(client kubernetes.Interface, driverName, nodeName string, mode SliceMode, maxDevicesPerSlice int) *SlicePublisher {
	if maxDevicesPerSlice <= 0 {
		maxDevicesPerSlice = DefaultMaxDevicesPerSlice
	}
	if maxDevicesPerSlice > resourceSliceMaxDevices {
		klog.InfoS("Clamping max devices per ResourceSlice to the API server hard limit",
			"requested", maxDevicesPerSlice,
			"limit", resourceSliceMaxDevices)
		maxDevicesPerSlice = resourceSliceMaxDevices
	}
	return &SlicePublisher{
		client:             client,
		driverName:         driverName,
		nodeName:           nodeName,
		mode:               mode,
		maxDevicesPerSlice: maxDevicesPerSlice,
	}
}

// PublishSlices creates or updates the ResourceSlices for the node's time
// slots, sharding devices across as many slices of the same pool as needed.
//
// All slices of the pool share one generation number. The generation is only
// incremented when the published device set changes, so an unchanged
// restart keeps the pool stable while consumers (the scheduler) refresh
// their view of the pool whenever the generation does move.
func (sp *SlicePublisher) PublishSlices(ctx context.Context, partitions []*timeslot.CorePartition) error {
	shards := sp.buildShards(partitions)

	var allDevices []resourceapi.Device
	desired := make(map[string]struct{}, len(shards))
	for _, sh := range shards {
		desired[sh.name] = struct{}{}
		allDevices = append(allDevices, sh.devices...)
	}

	existing, err := sp.listPoolSlices(ctx)
	if err != nil {
		return fmt.Errorf("listing existing ResourceSlices: %w", err)
	}

	generation := nextGeneration(existing, allDevices)

	ownerRef, err := sp.nodeOwnerReference(ctx)
	if err != nil {
		klog.ErrorS(err, "Could not set Node owner reference on ResourceSlices; slices will not be garbage-collected on node removal")
	}

	var errs []error
	for _, sh := range shards {
		if err := sp.publishShard(ctx, sh, len(shards), generation, ownerRef); err != nil {
			errs = append(errs, err)
		}
	}

	// Remove slices from a previous layout (e.g. after the mode, shard size,
	// or core configuration changed) so no stale devices remain advertised.
	for name, slice := range existing {
		if _, wanted := desired[name]; !wanted {
			if err := sp.client.ResourceV1().ResourceSlices().Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("deleting stale ResourceSlice %s: %w", name, err))
				continue
			}
			klog.InfoS("Deleted stale ResourceSlice", "name", name, "devices", len(slice.Spec.Devices))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return err
	}

	klog.InfoS("Published ResourceSlices for pool",
		"pool", sp.nodeName,
		"devices", len(allDevices),
		"slices", len(shards),
		"mode", sp.mode,
		"maxDevicesPerSlice", sp.maxDevicesPerSlice,
		"generation", generation,
	)
	return nil
}

// baseName returns the un-suffixed ResourceSlice name for this publisher.
// The name is kept stable across releases so upgrades edit slices in place;
// discovery is meant to go through labels (see sliceLabels) or field
// selectors rather than typing names.
func (sp *SlicePublisher) baseName() string {
	return fmt.Sprintf("%s-%s", sp.nodeName, sp.driverName)
}

// sliceLabels returns the labels shared by the node's slices. They allow
// discovering slices without knowing their generated names: by node, or in
// per-core mode by core. The keys live in the driver's domain.
func (sp *SlicePublisher) sliceLabels(core *int) map[string]string {
	labels := map[string]string{
		sp.driverName + "/node": truncateLabelValue(sp.nodeName),
	}
	if core != nil {
		labels[sp.driverName+"/core"] = strconv.Itoa(*core)
	}
	return labels
}

// truncateLabelValue shortens a value to the 63-character label value limit.
func truncateLabelValue(v string) string {
	if len(v) > 63 {
		return v[:63]
	}
	return v
}

// buildShards groups the node's devices into shards (slices) according to
// the configured mode. Both modes guarantee that no shard exceeds
// maxDevicesPerSlice.
func (sp *SlicePublisher) buildShards(partitions []*timeslot.CorePartition) []shard {
	perCore := sp.buildDevicesPerCore(partitions)

	var shards []shard
	switch sp.mode {
	case SliceModePerCore:
		for i, devices := range perCore {
			base := fmt.Sprintf("%s-core%d", sp.baseName(), partitions[i].Core)
			labels := sp.sliceLabels(&partitions[i].Core)
			for j, chunk := range chunkDevices(devices, sp.maxDevicesPerSlice) {
				shards = append(shards, shard{name: suffixName(base, j), devices: chunk, labels: labels})
			}
		}
	default: // SliceModePacked
		labels := sp.sliceLabels(nil)
		var flat []resourceapi.Device
		for _, devices := range perCore {
			flat = append(flat, devices...)
		}
		for j, chunk := range chunkDevices(flat, sp.maxDevicesPerSlice) {
			shards = append(shards, shard{name: suffixName(sp.baseName(), j), devices: chunk, labels: labels})
		}
	}

	// Publish a single empty slice rather than nothing.
	if len(shards) == 0 {
		shards = append(shards, shard{name: sp.baseName(), labels: sp.sliceLabels(nil)})
	}
	return shards
}

// suffixName appends the chunk index to a slice base name. Chunk 0 keeps
// the un-suffixed name for backward compatibility with single-slice
// layouts; further chunks append their index.
func suffixName(base string, index int) string {
	if index == 0 {
		return base
	}
	return fmt.Sprintf("%s-%d", base, index)
}

// chunkDevices splits devices into consecutive chunks of at most size.
func chunkDevices(devices []resourceapi.Device, size int) [][]resourceapi.Device {
	if len(devices) == 0 {
		return nil
	}
	var chunks [][]resourceapi.Device
	for lo := 0; lo < len(devices); lo += size {
		hi := min(lo+size, len(devices))
		chunks = append(chunks, devices[lo:hi])
	}
	return chunks
}

// publishShard creates or updates one ResourceSlice of the pool.
func (sp *SlicePublisher) publishShard(ctx context.Context, sh shard, shardCount int, generation int64, ownerRef []metav1.OwnerReference) error {
	slice := &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:            sh.name,
			Labels:          sh.labels,
			OwnerReferences: ownerRef,
		},
		Spec: resourceapi.ResourceSliceSpec{
			Driver:   sp.driverName,
			NodeName: &sp.nodeName,
			Pool: resourceapi.ResourcePool{
				Name:               sp.nodeName,
				Generation:         generation,
				ResourceSliceCount: int64(shardCount),
			},
			Devices: sh.devices,
		},
	}

	_, err := sp.client.ResourceV1().ResourceSlices().Create(ctx, slice, metav1.CreateOptions{})
	if err == nil {
		klog.InfoS("Created ResourceSlice", "name", slice.Name, "devices", len(sh.devices))
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating ResourceSlice %s: %w", slice.Name, err)
	}

	// Slice already exists — fetch and update.
	existing, getErr := sp.client.ResourceV1().ResourceSlices().Get(ctx, slice.Name, metav1.GetOptions{})
	if getErr != nil {
		return fmt.Errorf("creating ResourceSlice %s: %w; fetching existing: %v", slice.Name, err, getErr)
	}

	slice.ResourceVersion = existing.ResourceVersion
	if slice.OwnerReferences == nil && len(existing.OwnerReferences) > 0 {
		slice.OwnerReferences = existing.OwnerReferences
	}
	if _, err := sp.client.ResourceV1().ResourceSlices().Update(ctx, slice, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("updating ResourceSlice %s: %w", slice.Name, err)
	}
	klog.InfoS("Updated ResourceSlice", "name", slice.Name, "devices", len(sh.devices))
	return nil
}

// listPoolSlices returns all ResourceSlices belonging to this publisher's
// pool (same driver and pool name). The field selector narrows the listing
// server-side; the pool and driver checks filter client-side so the result
// is also correct when the selector is not honored (e.g. fake clients).
func (sp *SlicePublisher) listPoolSlices(ctx context.Context) (map[string]*resourceapi.ResourceSlice, error) {
	list, err := sp.client.ResourceV1().ResourceSlices().List(ctx, metav1.ListOptions{
		FieldSelector: fmt.Sprintf("spec.nodeName=%s,spec.driver=%s", sp.nodeName, sp.driverName),
	})
	if err != nil {
		return nil, err
	}

	result := make(map[string]*resourceapi.ResourceSlice)
	for i := range list.Items {
		s := &list.Items[i]
		if s.Spec.Driver != sp.driverName || s.Spec.Pool.Name != sp.nodeName {
			continue
		}
		result[s.Name] = s
	}
	return result, nil
}

// nextGeneration computes the generation number for the pool being
// published. It starts from the highest generation currently stored in the
// pool and increments it when the device set changed, so consumers of the
// slices know to refresh their view of the pool. An unchanged restart keeps
// the current generation.
func nextGeneration(existing map[string]*resourceapi.ResourceSlice, desired []resourceapi.Device) int64 {
	var generation int64
	var existingDevices []resourceapi.Device
	for _, slice := range existing {
		if slice.Spec.Pool.Generation > generation {
			generation = slice.Spec.Pool.Generation
		}
		existingDevices = append(existingDevices, slice.Spec.Devices...)
	}
	if !devicesEqual(existingDevices, desired) {
		generation++
	}
	return generation
}

// devicesEqual compares two device lists ignoring order.
func devicesEqual(a, b []resourceapi.Device) bool {
	if len(a) != len(b) {
		return false
	}
	sortDevices := func(devices []resourceapi.Device) []resourceapi.Device {
		sorted := make([]resourceapi.Device, len(devices))
		copy(sorted, devices)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
		return sorted
	}
	return apiequality.Semantic.DeepEqual(sortDevices(a), sortDevices(b))
}

// DeleteSlices removes all ResourceSlices of this publisher's pool from the
// API server so stale devices are not advertised.
func (sp *SlicePublisher) DeleteSlices(ctx context.Context) error {
	slices, err := sp.listPoolSlices(ctx)
	if err != nil {
		return fmt.Errorf("listing ResourceSlices: %w", err)
	}

	var errs []error
	for name := range slices {
		if err := sp.client.ResourceV1().ResourceSlices().Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("deleting ResourceSlice %s: %w", name, err))
			continue
		}
		klog.InfoS("Deleted ResourceSlice", "name", name)
	}
	return errors.Join(errs...)
}

// buildDevicesPerCore converts each core partition into its DRA devices,
// preserving the partition order.
func (sp *SlicePublisher) buildDevicesPerCore(partitions []*timeslot.CorePartition) [][]resourceapi.Device {
	result := make([][]resourceapi.Device, 0, len(partitions))
	for _, p := range partitions {
		devices := make([]resourceapi.Device, 0, len(p.Slots))
		for _, slot := range p.Slots {
			devices = append(devices, buildDevice(slot))
		}
		result = append(result, devices)
	}
	return result
}

// buildDevice converts one time slot into its DRA device definition.
func buildDevice(slot timeslot.TimeSlot) resourceapi.Device {
	attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
		"core": {
			IntValue: int64Ptr(int64(slot.Core)),
		},
		"slotIndex": {
			IntValue: int64Ptr(int64(slot.Index)),
		},
		"offsetNs": {
			IntValue: int64Ptr(slot.Offset.Nanoseconds()),
		},
		"runtimeNs": {
			IntValue: int64Ptr(slot.Runtime.Nanoseconds()),
		},
		"periodNs": {
			IntValue: int64Ptr(slot.Period.Nanoseconds()),
		},
		"utilizationMillis": {
			IntValue: int64Ptr(slot.UtilizationMillis()),
		},
		"numaNode": {
			IntValue: int64Ptr(int64(slot.NUMANode)),
		},
	}
	if slot.CpufreqGovernor != "" {
		attrs["cpufreqGovernor"] = resourceapi.DeviceAttribute{
			StringValue: stringPtr(slot.CpufreqGovernor),
		}
	}
	if slot.CpufreqBaseKhz >= 0 {
		attrs["cpufreqBaseKhz"] = resourceapi.DeviceAttribute{
			IntValue: int64Ptr(slot.CpufreqBaseKhz),
		}
	}
	if slot.PhysicalPackageID >= 0 {
		attrs["physicalPackageId"] = resourceapi.DeviceAttribute{
			IntValue: int64Ptr(int64(slot.PhysicalPackageID)),
		}
	}
	if slot.L3CacheID >= 0 {
		attrs["cacheGroupID"] = resourceapi.DeviceAttribute{
			IntValue: int64Ptr(int64(slot.L3CacheID)),
		}
	}
	if slot.Features != "" {
		attrs["cpuFeatures"] = resourceapi.DeviceAttribute{
			StringValue: stringPtr(slot.Features),
		}
	}

	return resourceapi.Device{
		Name:       slot.ID,
		Attributes: attrs,
	}
}

// nodeOwnerReference fetches the Node object and returns an owner reference
// so the ResourceSlice is garbage-collected when the node is removed.
func (sp *SlicePublisher) nodeOwnerReference(ctx context.Context) ([]metav1.OwnerReference, error) {
	node, err := sp.client.CoreV1().Nodes().Get(ctx, sp.nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting node %s: %w", sp.nodeName, err)
	}
	return []metav1.OwnerReference{
		{
			APIVersion: "v1",
			Kind:       "Node",
			Name:       node.Name,
			UID:        node.UID,
		},
	}, nil
}

func int64Ptr(v int64) *int64 {
	return &v
}

func stringPtr(v string) *string {
	return &v
}
