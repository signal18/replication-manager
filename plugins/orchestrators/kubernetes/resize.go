// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	kclient "k8s.io/client-go/kubernetes"
)

// Kubernetes native memory-resize backend (KUBERNETES_OPENSVC_RESOURCE_PARITY_
// IMPLEMENTATION_PLAN.md, Phase 3/4): the Kubernetes equivalent of OpenSVC's live PG cgroup
// update, using the Pod resize subresource proved live in Kind (cluster/smoke_kind_pod_resize_test.go,
// kindsmoke build tag) -- patch the resize subresource, then confirm the kubelet-applied result on a
// LATER monitor tick before ever raising DB memory. Never block the monitor loop: every API call here
// is bounded by APICallTimeout, and the pending resize itself is bounded by ResizeConfirmTimeout.
//
// Desired-state durability: the confirmed target is NOT persisted to any Kubernetes object of its
// own. prov-db-memory is already the established durable/dynamic source (the setter updates it
// BEFORE a resize is even dispatched, the same way every other dynamic prov-db-* setting works), and
// the memory limit (DatabaseMemoryMiB, the description's cap -- the value OpenSVC renders its own
// container limit from) always derives fresh from it and from the plan -- so a later reprovision or
// restart already picks up the confirmed value with no second source of truth to keep in sync or get
// out of sync.

// ResizeState is the bounded pending state for a native Kubernetes Pod memory resize in flight.
// The caller keeps it on the server, behind an atomic pointer: it is written from the
// resize-dispatch path and read/cleared from the monitor tick, which can run on different
// goroutines. Every dispatch (ResizeHandle.SetPending) allocates a FRESH *ResizeState -- that
// pointer identity is the operation's version token: clearing/updating code always
// compare-and-swaps against the exact pointer it read (ClearPendingIfSame/MarkPendingObserved), so
// a reconciliation decision made against an old snapshot can never clear or act on a newer pending
// resize that has since superseded it.
type ResizeState struct {
	TargetMB  int       `json:"targetMB"`
	Grow      bool      `json:"grow"`
	StartedAt time.Time `json:"startedAt"`
	// TargetCPUMilli is the CPU pair carried by the same Pod resize patch (0 = the container has no
	// CPU pair, memory-only). MemChanged records whether the memory limit actually moved with this
	// request: a CPU-only step must not re-run the memory grow SQL on confirmation.
	TargetCPUMilli int64 `json:"targetCPUMilli,omitempty"`
	MemChanged     bool  `json:"memChanged"`
	// Observed is true once a monitor tick has actually seen THIS dispatch's Pod carry a non-empty
	// Status.Resize (kubelet genuinely working the request) at least once. A later clear
	// Status.Resize + matching spec is only trusted as real completion when Observed is already
	// true -- otherwise a check landing in the brief window between the resize-subresource Patch
	// call returning (which mutates spec immediately, see Resize) and kubelet reacting to it (which
	// sets Status.Resize) would read "spec matches, status clear" and false-confirm a resize kubelet
	// has not even started applying yet. See MemoryResizeConfirmed's own doc comment for the
	// underlying check.
	Observed bool `json:"observed"`
}

// ResizeConfirmTimeout bounds how long a pending native resize is allowed to stay unconfirmed
// before falling back to the restart-cookie path (mandatory safety rule: unconfirmed native resize
// must not linger forever).
const ResizeConfirmTimeout = 2 * time.Minute

// ResizeHandle is the server a resize acts on: its pending state, its restart cookie, and the
// steps of the common resize flow the confirmation completes.
type ResizeHandle interface {
	Name() string
	URL() string
	Pending() *ResizeState
	SetPending(*ResizeState)
	// MarkPendingObserved compare-and-swaps pending for a copy with Observed set and returns the
	// now-current pending state (the copy, a newer one, or nil).
	MarkPendingObserved(pending *ResizeState) *ResizeState
	// ClearPendingIfSame clears the pending state only if it is still pending (pointer identity).
	ClearPendingIfSame(pending *ResizeState)
	SetRestartCookie()
	// ApplyConfirmedGrow raises the database memory once the container's grow is confirmed.
	ApplyConfirmedGrow()
	// LogResize records the outcome of a memory (or cpu, memory false) step.
	LogResize(memory, grow, applied bool)
}

// Resize patches the Pod resize subresource toward the current database memory limit
// (DatabaseMemoryMiB of r) and returns immediately -- it can never report applied=true for a
// freshly-issued patch (mandatory safety rule: API acceptance is not a confirmed cgroup update). A
// genuinely new pending resize returns applied=false, nil WITHOUT a restart cookie (confirmation is
// pending, not failed); CompletePendingResize (monitor tick) confirms or times out later. Only a
// missing/ambiguous Pod or a patch-call failure falls back to the restart-cookie path immediately.
func (b *Backend) Resize(client kclient.Interface, h ResizeHandle, r orchestrators.Resources, grow bool) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	pod, err := b.FindDatabasePod(ctx, client, h.Name())
	if err != nil {
		h.SetRestartCookie()
		return false, err
	}
	if pod == nil {
		b.Log(config.LvlInfo, "no single live Pod found for %s, scheduling restart", h.URL())
		h.SetRestartCookie()
		return false, nil
	}

	// Same input validation as OpenSVC's live resize, which also checks it only once the backend can do a live
	// step at all (a missing live path is answered with a restart first): prov-db-memory must parse, or the resize fails and the
	// database memory is kept. A non-positive value is refused too (OpenSVC would write it as a limit).
	// No restart is scheduled: the input is invalid, not the backend. The Pod patch below carries the
	// memory pair for CPU steps as well, so this guards both.
	if mb, err := config.ParseUnitMeasurementToInt("M,bytes,required", b.Settings.Memory, true); err != nil || mb <= 0 {
		if err == nil {
			err = fmt.Errorf("not a positive size")
		}
		err = fmt.Errorf("invalid prov-db-memory %q: %w", b.Settings.Memory, err)
		b.Log(config.LvlErr, "Kubernetes Pod resize refused on %s: %s", h.URL(), err)
		return false, err
	}
	// The limit the provisioning builder renders (the description's cap): OpenSVC's docker
	// --memory is set at container creation and no resize step moves it, so while prov-db-memory
	// stays under the cap the target equals the live limit: no Pod change is made, and that is
	// reported as such (UnchangedLimitResult), never as an applied resize. Only a cap that moved
	// (a plan change, a prov-db-memory above the old cap) is patched in place. The dynamic resize on Kubernetes is otherwise unchanged by this
	// derivation; the OpenSVC pg_mem_limit write has no container-level Kubernetes counterpart
	// here and stays a tracked gap (see K8S_DBJOBS_MEMORY.md).
	dbMB, ok := DatabaseMemoryMiB(r)
	if !ok {
		// Fail safe: never report the infra step as applied when there is no limit to confirm,
		// so the database memory is not raised on this tick.
		err := fmt.Errorf("no memory limit can be derived from prov-db-memory %q", b.Settings.Memory)
		b.Log(config.LvlErr, "Kubernetes Pod memory resize refused on %s: %s", h.URL(), err)
		return false, err
	}
	target := resource.MustParse(strconv.Itoa(dbMB) + "Mi")
	cpuMilli, _ := DatabaseCPUTargetMilli(r) // 0 when the container carries no CPU pair
	existing := h.Pending()
	// A resize of OURS is tracked for this exact target but has never been observed genuinely in
	// flight -- do not trust a live spec-match+clear-status as confirmation here (the
	// patch-just-issued race, see ResizeState.Observed); fall through and re-patch instead.
	racy := existing != nil && existing.TargetMB == dbMB && existing.TargetCPUMilli == cpuMilli && !existing.Observed
	if !racy && ResizeConfirmed(pod, h.Name(), target, cpuMilli) {
		// The live Pod is ALREADY confirmed (not just requested -- Status.Resize is clear and the
		// applied value matches) at the target: e.g. a duplicate call while a previous resize's
		// confirmation is still catching up on tracked state. Nothing to do. A Pod whose spec
		// already shows the target but is still mid-kubelet-application (Status.Resize non-empty)
		// does NOT take this path -- see MemoryResizeConfirmed.
		if existing != nil {
			// a resize of OURS, now confirmed
			h.ClearPendingIfSame(existing)
			return true, nil
		}
		return b.UnchangedLimitResult(h, dbMB, grow)
	}

	// MemChanged decides whether the confirmation raises the database memory (a CPU-only step must
	// not). It is measured against what is CONFIRMED, not what the spec says: a spec already at the
	// target while the kubelet still applies an older limit is a memory change not yet done.
	currentMem, hasMem := ConfirmedContainerMemory(pod, h.Name())
	memChanged := !hasMem || currentMem.Cmp(target) != 0
	resources := map[string]string{"memory": target.String()}
	if cpuMilli > 0 {
		resources["cpu"] = resource.NewMilliQuantity(cpuMilli, resource.DecimalSI).String()
	}
	patch, err := json.Marshal(map[string]interface{}{
		"spec": map[string]interface{}{
			"containers": []map[string]interface{}{
				{
					"name": h.Name(),
					"resources": map[string]interface{}{
						"requests": resources,
						"limits":   resources,
					},
				},
			},
		},
	})
	if err != nil {
		h.SetRestartCookie()
		return false, err
	}
	if _, err := client.CoreV1().Pods(b.Settings.Namespace).Patch(ctx, pod.Name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{}, "resize"); err != nil {
		b.Log(config.LvlErr, "Kubernetes Pod memory resize request failed on %s, scheduling restart: %s", h.URL(), err)
		h.SetRestartCookie()
		return false, err
	}
	h.SetPending(&ResizeState{TargetMB: dbMB, TargetCPUMilli: cpuMilli, MemChanged: memChanged, Grow: grow, StartedAt: time.Now()})
	b.Log(config.LvlInfo, "Kubernetes Pod resize requested on %s (target=%dMi cpu=%dm), awaiting kubelet confirmation", h.URL(), dbMB, cpuMilli)
	return false, nil
}

// PodContainerMemory returns the named container's currently-REQUESTED memory limit (the field
// the resize subresource patches) -- this is the DESIRED value, not proof kubelet has actually
// applied it; see MemoryResizeConfirmed for the confirmation check.
func PodContainerMemory(pod *apiv1.Pod, containerName string) (resource.Quantity, bool) {
	for _, c := range pod.Spec.Containers {
		if c.Name != containerName {
			continue
		}
		q, ok := c.Resources.Limits[apiv1.ResourceMemory]
		return q, ok
	}
	return resource.Quantity{}, false
}

// MemoryResizeConfirmed is the ONE confirmation check used everywhere a native resize's
// completion matters (Resize's duplicate-call short-circuit AND CompletePendingResize's tick
// reconciliation): the Pod's own Status.Resize must be clear (kubelet is not still applying or have
// deferred/failed the change) AND the live container spec must already carry the target. Checking
// the spec value alone is not enough -- a resize subresource Patch mutates
// spec.containers[].resources immediately on acceptance, well before kubelet finishes applying it,
// so a spec match with a non-empty Status.Resize means a resize is IN PROGRESS, not confirmed
// (proven live in Kind: kindSmokeWaitForResizeCompletion, cluster/smoke_kind_pod_resize_test.go,
// waits for exactly this pair of conditions).
func MemoryResizeConfirmed(pod *apiv1.Pod, containerName string, target resource.Quantity) bool {
	return ResizeConfirmed(pod, containerName, target, 0)
}

// PodContainerCPU is PodContainerMemory for the CPU limit.
func PodContainerCPU(pod *apiv1.Pod, containerName string) (resource.Quantity, bool) {
	for _, c := range pod.Spec.Containers {
		if c.Name != containerName {
			continue
		}
		q, ok := c.Resources.Limits[apiv1.ResourceCPU]
		return q, ok
	}
	return resource.Quantity{}, false
}

// ResizeConfirmed is MemoryResizeConfirmed for both axes: the memory limit must match target and,
// when cpuMilli > 0, the CPU limit must match too; a Pod still carrying a resize status is never
// confirmed.
func ResizeConfirmed(pod *apiv1.Pod, containerName string, target resource.Quantity, cpuMilli int64) bool {
	if pod.Status.Resize != "" {
		return false
	}
	current, ok := PodContainerMemory(pod, containerName)
	if !ok || current.Cmp(target) != 0 {
		return false
	}
	// A spec at the target is what the API accepted, not what the kubelet applied. When the server
	// reports the applied resources (status.containerStatuses[].resources) they must hold the target
	// too: a reported structure WITHOUT the limit is an incomplete state, not a confirmation. Only a
	// server that reports no applied resources at all keeps the spec check above as the only one.
	if applied, reported, present := AppliedContainerLimit(pod, containerName, apiv1.ResourceMemory); reported && (!present || applied.Cmp(target) != 0) {
		return false
	}
	if cpuMilli > 0 {
		cpu, ok := PodContainerCPU(pod, containerName)
		if !ok || cpu.MilliValue() != cpuMilli {
			return false
		}
		if applied, reported, present := AppliedContainerLimit(pod, containerName, apiv1.ResourceCPU); reported && (!present || applied.MilliValue() != cpuMilli) {
			return false
		}
	}
	return true
}

// AppliedContainerLimit reads what the kubelet reports as applied for the container
// (status.containerStatuses[].resources). reported is false when the server does not report applied
// resources for it at all (no structure); present is false when it does report a structure that has no
// limit for the resource. The two are different: unavailable status vs an incomplete one.
func AppliedContainerLimit(pod *apiv1.Pod, containerName string, name apiv1.ResourceName) (q resource.Quantity, reported, present bool) {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != containerName || cs.Resources == nil {
			continue
		}
		q, present = cs.Resources.Limits[name]
		return q, true, present
	}
	return resource.Quantity{}, false, false
}

// ConfirmedContainerMemory is the container's memory limit as far as it is confirmed: the one the
// kubelet reports applied (none when it reports a structure without a memory limit), else, for a server
// that reports no applied resources, the spec's.
func ConfirmedContainerMemory(pod *apiv1.Pod, containerName string) (resource.Quantity, bool) {
	if q, reported, present := AppliedContainerLimit(pod, containerName, apiv1.ResourceMemory); reported {
		return q, present
	}
	return PodContainerMemory(pod, containerName)
}

// UnchangedLimitResult is the answer of Resize when the container already carries the target
// limit and nothing of ours is in flight.
//
// OpenSVC's infrastructure step for a memory move is NOT the docker --memory (set at container
// creation, never moved by a resize): its live resize writes DEFAULT.pg_mem_limit = prov-db-memory on
// the service cgroup and applies it live (PGUpdateInstanceV3); only after that does the shared flow
// raise the database memory. Kubernetes has no counterpart of that service-level step in this change
// (it would be a Pod-level limit, a separate tracked gap), and an unchanged container limit is not
// proof that it happened. So nothing is reported as applied. The shared lifecycle already has one
// outcome for a backend with no live infra step (OpenSVC v2, a resizer without a script, the restart
// resizer): not applied, with a restart scheduled so the new size applies on the next boot, and the
// database memory is NOT raised on this tick. That is followed here for a grow.
//
// This is a conservative fallback, NOT parity: Kubernetes lacks OpenSVC's live service-level memory
// step. A restart is not claimed equivalent to PGUpdateInstanceV3 -- how the OpenSVC step behaves at
// runtime is unobserved -- it only keeps the database memory from being raised without a limit
// confirmed by the step it stands for.
// For a shrink the database memory has already been lowered by the shared flow and there is no
// container limit to lower, so it is not applied and nothing is scheduled.
func (b *Backend) UnchangedLimitResult(h ResizeHandle, limitMB int, grow bool) (bool, error) {
	if !grow {
		b.Log(config.LvlInfo, "Kubernetes container limit of %s stays at %dMi: no service-level step to apply on a shrink, not reported as applied", h.URL(), limitMB)
		return false, nil
	}
	b.Log(config.LvlInfo, "Kubernetes has no live service-level memory step (OpenSVC pg_mem_limit); the container limit of %s is already %dMi, not reported as applied, scheduling restart", h.URL(), limitMB)
	h.SetRestartCookie()
	return false, nil
}

// CompletePendingResize is the monitor-tick reconciliation of a pending native Pod resize: a
// single bounded API call. Only ResizeConfirmed on the live Pod counts as confirmed --
// Deferred/Infeasible/timeout/missing-Pod/API-failure all fall back to the existing restart-cookie
// path, never a synthesized "applied" result. forceFailReason, when non-empty, skips the API call
// entirely and goes straight to the restart-cookie fallback (used when the caller already knows the
// API is unreachable and the timeout has elapsed -- client is nil in that case and must not be
// dereferenced).
func (b *Backend) CompletePendingResize(client kclient.Interface, h ResizeHandle, forceFailReason string) {
	pending := h.Pending()
	if pending == nil {
		return
	}
	fail := func(reason string) {
		b.Log(config.LvlErr, "Kubernetes Pod memory resize on %s did not confirm (%s), scheduling restart", h.URL(), reason)
		h.ClearPendingIfSame(pending)
		h.SetRestartCookie()
		h.LogResize(true, pending.Grow, false)
	}
	if forceFailReason != "" {
		fail(forceFailReason)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	pod, err := b.FindDatabasePod(ctx, client, h.Name())
	if err != nil || pod == nil {
		if time.Since(pending.StartedAt) > ResizeConfirmTimeout {
			fail("Pod not found")
		}
		return
	}

	if pod.Status.Resize != "" {
		// kubelet is genuinely working (or has deferred/failed) this request -- record that this
		// exact dispatch has been seen in flight before evaluating it below, so a LATER tick that
		// sees a clear status can trust it as real completion instead of the patch-just-issued race.
		pending = h.MarkPendingObserved(pending)
		if pending == nil {
			return // a concurrent dispatch/tick already resolved this
		}
	}

	switch pod.Status.Resize {
	case apiv1.PodResizeStatusDeferred:
		fail("resize deferred by kubelet")
		return
	case apiv1.PodResizeStatusInfeasible:
		fail("resize infeasible on this node")
		return
	}

	target := resource.MustParse(strconv.Itoa(pending.TargetMB) + "Mi")
	if pending.Observed && ResizeConfirmed(pod, h.Name(), target, pending.TargetCPUMilli) {
		h.ClearPendingIfSame(pending)
		switch {
		case pending.Grow && pending.MemChanged:
			h.ApplyConfirmedGrow()
		case pending.MemChanged:
			h.LogResize(true, false, true)
		default:
			// CPU-only step: the DB-side cpu tuning already ran with the setter; the container cap
			// has now followed.
			h.LogResize(false, pending.Grow, true)
		}
		return
	}

	if time.Since(pending.StartedAt) > ResizeConfirmTimeout {
		fail(fmt.Sprintf("timed out after %s", ResizeConfirmTimeout))
	}
	// Still in progress (or not yet observed in flight): wait for the next tick.
}
