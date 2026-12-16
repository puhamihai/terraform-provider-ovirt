package ovirt

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	ovirtsdk4 "github.com/ovirt/go-ovirt"
	ovirtclient "github.com/ovirt/go-ovirt-client/v3"
)

// vmSizeFields are the ovirt_vm attributes that are updated in place by applyVMSize instead of
// replacing the VM.
var vmSizeFields = []string{"memory", "maximum_memory", "cpu_cores", "cpu_sockets", "cpu_threads"}

// vmSizeAPI reads and updates the CPU and memory configuration of a VM on the engine.
// go-ovirt-client v3 only sends the name and comment on a VM update, so these calls go
// through the raw oVirt SDK.
type vmSizeAPI interface {
	// getVM returns the VM. With nextRun set, the engine returns the configuration the VM will
	// have after its next restart, or the current configuration when no change is pending.
	getVM(vmID string, nextRun bool) (*ovirtsdk4.Vm, error)
	// updateVM sends a VM update. Changes the engine can hot-plug on a running VM are applied
	// at once, the others are stored as the next-run configuration.
	updateVM(vmID string, vm *ovirtsdk4.Vm) error
}

type sdkVMSizeAPI struct {
	conn *ovirtsdk4.Connection
}

func (a sdkVMSizeAPI) getVM(vmID string, nextRun bool) (*ovirtsdk4.Vm, error) {
	resp, err := a.conn.SystemService().VmsService().VmService(vmID).Get().NextRun(nextRun).Send()
	if err != nil {
		return nil, err
	}
	vm, ok := resp.Vm()
	if !ok {
		return nil, fmt.Errorf("the engine response for VM %s contains no VM", vmID)
	}
	return vm, nil
}

func (a sdkVMSizeAPI) updateVM(vmID string, vm *ovirtsdk4.Vm) error {
	_, err := a.conn.SystemService().VmsService().VmService(vmID).Update().Vm(vm).Send()
	return err
}

// vmSizeClient returns the API used for CPU and memory updates. The second return value is false
// when no SDK connection is available (mock mode).
func (p *provider) vmSizeClient() (vmSizeAPI, bool) {
	if p.vmSizeAPI != nil {
		return p.vmSizeAPI, true
	}
	legacyClient, ok := p.client.(ovirtclient.ClientWithLegacySupport)
	if !ok {
		return nil, false
	}
	return sdkVMSizeAPI{conn: legacyClient.GetSDKClient()}, true
}

// vmCPUTopology is a CPU topology as configured on ovirt_vm.
type vmCPUTopology struct {
	cores   int64
	sockets int64
	threads int64
}

// vmSizeRequest holds the CPU and memory values that changed in the plan. A nil field is left
// unchanged on the engine.
type vmSizeRequest struct {
	memory    *int64
	maxMemory *int64
	topology  *vmCPUTopology
}

func (r vmSizeRequest) empty() bool {
	return r.memory == nil && r.maxMemory == nil && r.topology == nil
}

// vmSizeRequestFromData collects the changed CPU and memory values. A value removed from the
// configuration is not sent: the VM keeps what it has.
func vmSizeRequestFromData(data *schema.ResourceData) vmSizeRequest {
	req := vmSizeRequest{}
	if data.HasChange("memory") {
		if memory, ok := data.GetOk("memory"); ok {
			value := int64(memory.(int))
			req.memory = &value
		}
	}
	if data.HasChange("maximum_memory") {
		if maxMemory, ok := data.GetOk("maximum_memory"); ok {
			value := int64(maxMemory.(int))
			req.maxMemory = &value
		}
	}
	if data.HasChanges("cpu_cores", "cpu_sockets", "cpu_threads") {
		cores, coresOK := data.GetOk("cpu_cores")
		sockets, socketsOK := data.GetOk("cpu_sockets")
		threads, threadsOK := data.GetOk("cpu_threads")
		if coresOK && socketsOK && threadsOK {
			req.topology = &vmCPUTopology{
				cores:   int64(cores.(int)),
				sockets: int64(sockets.(int)),
				threads: int64(threads.(int)),
			}
		}
	}
	return req
}

// buildVMSizeUpdate builds the VM update for req. current is the VM as the engine has it now. It is
// used to lower the guaranteed memory when the memory drops below it, which the engine rejects.
func buildVMSizeUpdate(req vmSizeRequest, current *ovirtsdk4.Vm) (*ovirtsdk4.Vm, error) {
	builder := ovirtsdk4.NewVmBuilder()
	policy := ovirtsdk4.NewMemoryPolicyBuilder()
	setPolicy := false
	if req.memory != nil {
		builder.Memory(*req.memory)
		if currentGuaranteedMemory(current) > *req.memory {
			policy.Guaranteed(*req.memory)
			setPolicy = true
		}
	}
	if req.maxMemory != nil {
		policy.Max(*req.maxMemory)
		setPolicy = true
	}
	if setPolicy {
		builder.MemoryPolicyBuilder(policy)
	}
	if req.topology != nil {
		builder.CpuBuilder(
			ovirtsdk4.NewCpuBuilder().TopologyBuilder(
				ovirtsdk4.NewCpuTopologyBuilder().
					Cores(req.topology.cores).
					Sockets(req.topology.sockets).
					Threads(req.topology.threads),
			),
		)
	}
	return builder.Build()
}

// currentGuaranteedMemory returns the guaranteed memory of vm, or 0 when it is not known.
func currentGuaranteedMemory(vm *ovirtsdk4.Vm) int64 {
	if vm == nil {
		return 0
	}
	policy, ok := vm.MemoryPolicy()
	if !ok {
		return 0
	}
	guaranteed, _ := policy.Guaranteed()
	return guaranteed
}

// vmSizeMismatches lists the values in req that vm does not have.
func vmSizeMismatches(req vmSizeRequest, vm *ovirtsdk4.Vm) []string {
	var mismatches []string
	if req.memory != nil {
		memory, _ := vm.Memory()
		if memory != *req.memory {
			mismatches = append(mismatches, fmt.Sprintf("memory is %d, requested %d", memory, *req.memory))
		}
	}
	if req.maxMemory != nil {
		var maxMemory int64
		if policy, ok := vm.MemoryPolicy(); ok {
			maxMemory, _ = policy.Max()
		}
		if maxMemory != *req.maxMemory {
			mismatches = append(
				mismatches,
				fmt.Sprintf("maximum_memory is %d, requested %d", maxMemory, *req.maxMemory),
			)
		}
	}
	if req.topology != nil {
		var cores, sockets, threads int64
		if cpu, ok := vm.Cpu(); ok {
			if topology, ok := cpu.Topology(); ok {
				cores, _ = topology.Cores()
				sockets, _ = topology.Sockets()
				threads, _ = topology.Threads()
			}
		}
		if cores != req.topology.cores || sockets != req.topology.sockets || threads != req.topology.threads {
			mismatches = append(
				mismatches,
				fmt.Sprintf(
					"CPU topology is %d cores, %d sockets, %d threads, requested %d cores, %d sockets, %d threads",
					cores, sockets, threads, req.topology.cores, req.topology.sockets, req.topology.threads,
				),
			)
		}
	}
	return mismatches
}

// applyVMSize updates the memory and CPU topology of an existing VM in place.
//
// On a running VM the engine hot-plugs what it can: more CPU sockets with the same cores and threads
// per socket, and more memory in steps of 256 MiB up to the maximum memory. Everything else (less
// memory, a different number of cores or threads per socket, a new maximum memory) is stored as the
// next-run configuration and takes effect when the VM is restarted. A failed CPU hot-plug is reverted
// by the engine without an API error, so the result is read back and checked.
//
// On failure the state keeps its previous values, so the next plan shows the change again.
func (p *provider) applyVMSize(
	ctx context.Context,
	data *schema.ResourceData,
	vmID string,
	diags diag.Diagnostics,
) diag.Diagnostics {
	req := vmSizeRequestFromData(data)
	if req.empty() {
		return diags
	}
	api, ok := p.vmSizeClient()
	if !ok {
		return append(diags, diag.Diagnostic{
			Severity: diag.Warning,
			Summary:  "CPU and memory changes not applied",
			Detail:   "The configured client does not expose the underlying oVirt SDK connection (mock mode?), skipping the CPU and memory update.",
		})
	}
	fail := func(summary string, err error) diag.Diagnostics {
		data.Partial(true)
		return append(diags, errorToDiag(summary, err))
	}

	current, err := api.getVM(vmID, false)
	if err != nil {
		return fail(fmt.Sprintf("read VM %s before the CPU and memory update", vmID), err)
	}
	sdkVM, err := buildVMSizeUpdate(req, current)
	if err != nil {
		return fail("build CPU and memory VM update", err)
	}
	err = retryWhileVMLocked(ctx, vmLockRetryInitialBackoff, vmLockRetryMaxBackoff, func() error {
		return api.updateVM(vmID, sdkVM)
	})
	if err != nil {
		return fail(fmt.Sprintf("update CPU and memory of VM %s", vmID), err)
	}

	nextRun, err := api.getVM(vmID, true)
	if err != nil {
		return fail(fmt.Sprintf("read VM %s after the CPU and memory update", vmID), err)
	}
	if mismatches := vmSizeMismatches(req, nextRun); len(mismatches) > 0 {
		return fail(
			fmt.Sprintf("CPU and memory update of VM %s not applied", vmID),
			fmt.Errorf(
				"the engine accepted the update but the VM configuration does not match it (%s); check the VM events, a failed CPU hot-plug is reverted by the engine",
				strings.Join(mismatches, "; "),
			),
		)
	}

	running, err := api.getVM(vmID, false)
	if err != nil {
		return append(diags, diag.Diagnostic{
			Severity: diag.Warning,
			Summary:  fmt.Sprintf("Could not check whether VM %s needs a restart", vmID),
			Detail:   err.Error(),
		})
	}
	if pending := vmSizeMismatches(req, running); len(pending) > 0 {
		diags = append(diags, diag.Diagnostic{
			Severity: diag.Warning,
			Summary:  fmt.Sprintf("VM %s needs a restart for part of the CPU and memory change", vmID),
			Detail: fmt.Sprintf(
				"The engine stored these values as the next-run configuration, they take effect after the VM is restarted: %s.",
				strings.Join(pending, "; "),
			),
		})
	}
	return diags
}
