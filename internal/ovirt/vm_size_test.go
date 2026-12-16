package ovirt

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	ovirtsdk4 "github.com/ovirt/go-ovirt"
)

const gib = int64(1024 * 1024 * 1024)

// fakeVMSize is the CPU and memory configuration of a VM held by fakeVMSizeAPI.
type fakeVMSize struct {
	memory     int64
	maxMemory  int64
	guaranteed int64
	topology   vmCPUTopology
}

func (s fakeVMSize) toSDK(t *testing.T) *ovirtsdk4.Vm {
	vm, err := ovirtsdk4.NewVmBuilder().
		Memory(s.memory).
		MemoryPolicyBuilder(ovirtsdk4.NewMemoryPolicyBuilder().Max(s.maxMemory).Guaranteed(s.guaranteed)).
		CpuBuilder(ovirtsdk4.NewCpuBuilder().TopologyBuilder(
			ovirtsdk4.NewCpuTopologyBuilder().
				Cores(s.topology.cores).
				Sockets(s.topology.sockets).
				Threads(s.topology.threads),
		)).
		Build()
	if err != nil {
		t.Fatalf("build fake VM: %v", err)
	}
	return vm
}

// fakeVMSizeAPI stands in for the engine. Updates are written to the next-run configuration and,
// unless hotPlug is false, also to the running configuration. ignoreTopology drops CPU changes, the
// way the engine reverts a failed CPU hot-plug.
type fakeVMSizeAPI struct {
	t              *testing.T
	lock           sync.Mutex
	running        map[string]fakeVMSize
	nextRun        map[string]fakeVMSize
	updates        int
	hotPlug        bool
	ignoreTopology bool
}

func newFakeVMSizeAPI(t *testing.T) *fakeVMSizeAPI {
	return &fakeVMSizeAPI{
		t:       t,
		running: map[string]fakeVMSize{},
		nextRun: map[string]fakeVMSize{},
		hotPlug: true,
	}
}

// seed registers a VM with its initial configuration. Unknown VMs get the values of the first update.
func (f *fakeVMSizeAPI) seed(vmID string, size fakeVMSize) {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.running[vmID] = size
	f.nextRun[vmID] = size
}

func (f *fakeVMSizeAPI) getVM(vmID string, nextRun bool) (*ovirtsdk4.Vm, error) {
	f.lock.Lock()
	defer f.lock.Unlock()
	if nextRun {
		return f.nextRun[vmID].toSDK(f.t), nil
	}
	return f.running[vmID].toSDK(f.t), nil
}

func (f *fakeVMSizeAPI) updateVM(vmID string, vm *ovirtsdk4.Vm) error {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.updates++
	size := f.nextRun[vmID]
	if memory, ok := vm.Memory(); ok {
		size.memory = memory
	}
	if policy, ok := vm.MemoryPolicy(); ok {
		if maxMemory, ok := policy.Max(); ok {
			size.maxMemory = maxMemory
		}
		if guaranteed, ok := policy.Guaranteed(); ok {
			size.guaranteed = guaranteed
		}
	}
	if cpu, ok := vm.Cpu(); ok && !f.ignoreTopology {
		if topology, ok := cpu.Topology(); ok {
			size.topology.cores, _ = topology.Cores()
			size.topology.sockets, _ = topology.Sockets()
			size.topology.threads, _ = topology.Threads()
		}
	}
	f.nextRun[vmID] = size
	if f.hotPlug {
		f.running[vmID] = size
	}
	return nil
}

func int64Ptr(v int64) *int64 { return &v }

func TestBuildVMSizeUpdate(t *testing.T) {
	t.Parallel()
	current := fakeVMSize{memory: 4 * gib, maxMemory: 16 * gib, guaranteed: 4 * gib}.toSDK(t)

	t.Run("memory increase keeps the guaranteed memory", func(t *testing.T) {
		t.Parallel()
		vm, err := buildVMSizeUpdate(vmSizeRequest{memory: int64Ptr(8 * gib)}, current)
		if err != nil {
			t.Fatal(err)
		}
		if memory, _ := vm.Memory(); memory != 8*gib {
			t.Fatalf("expected memory %d, got %d", 8*gib, memory)
		}
		if _, ok := vm.MemoryPolicy(); ok {
			t.Fatalf("expected no memory policy in the update")
		}
		if _, ok := vm.Cpu(); ok {
			t.Fatalf("expected no CPU in the update")
		}
	})

	t.Run("memory below the guaranteed memory lowers it", func(t *testing.T) {
		t.Parallel()
		vm, err := buildVMSizeUpdate(vmSizeRequest{memory: int64Ptr(2 * gib)}, current)
		if err != nil {
			t.Fatal(err)
		}
		policy, ok := vm.MemoryPolicy()
		if !ok {
			t.Fatalf("expected a memory policy in the update")
		}
		if guaranteed, _ := policy.Guaranteed(); guaranteed != 2*gib {
			t.Fatalf("expected guaranteed memory %d, got %d", 2*gib, guaranteed)
		}
		if _, ok := policy.Max(); ok {
			t.Fatalf("expected the maximum memory to be left alone")
		}
	})

	t.Run("maximum memory and CPU topology", func(t *testing.T) {
		t.Parallel()
		vm, err := buildVMSizeUpdate(vmSizeRequest{
			maxMemory: int64Ptr(32 * gib),
			topology:  &vmCPUTopology{cores: 1, sockets: 4, threads: 1},
		}, current)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := vm.Memory(); ok {
			t.Fatalf("expected memory to be left alone")
		}
		policy, _ := vm.MemoryPolicy()
		if maxMemory, _ := policy.Max(); maxMemory != 32*gib {
			t.Fatalf("expected maximum memory %d, got %d", 32*gib, maxMemory)
		}
		cpu, _ := vm.Cpu()
		topology, _ := cpu.Topology()
		if sockets, _ := topology.Sockets(); sockets != 4 {
			t.Fatalf("expected 4 sockets, got %d", sockets)
		}
	})
}

func TestVMSizeMismatches(t *testing.T) {
	t.Parallel()
	vm := fakeVMSize{
		memory:    8 * gib,
		maxMemory: 16 * gib,
		topology:  vmCPUTopology{cores: 1, sockets: 2, threads: 1},
	}.toSDK(t)
	if m := vmSizeMismatches(vmSizeRequest{
		memory:    int64Ptr(8 * gib),
		maxMemory: int64Ptr(16 * gib),
		topology:  &vmCPUTopology{cores: 1, sockets: 2, threads: 1},
	}, vm); len(m) != 0 {
		t.Fatalf("expected no mismatches, got %v", m)
	}
	m := vmSizeMismatches(vmSizeRequest{
		memory:   int64Ptr(4 * gib),
		topology: &vmCPUTopology{cores: 1, sockets: 4, threads: 1},
	}, vm)
	if len(m) != 2 {
		t.Fatalf("expected 2 mismatches, got %v", m)
	}
}

// newVMSizeData returns resource data for an existing VM whose plan sets every CPU and memory field.
func newVMSizeData(t *testing.T, p *provider, vmID string) *schema.ResourceData {
	data := schema.TestResourceDataRaw(t, vmSchema, map[string]interface{}{
		"cluster_id":  string(p.testHelper.GetClusterID()),
		"template_id": string(p.testHelper.GetBlankTemplateID()),
		"name":        p.testHelper.GenerateTestResourceName(t),
		"memory":      int(8 * gib),
		"cpu_cores":   1,
		"cpu_sockets": 4,
		"cpu_threads": 1,
	})
	data.SetId(vmID)
	return data
}

func hasWarning(diags diag.Diagnostics, text string) bool {
	for _, d := range diags {
		if d.Severity == diag.Warning && strings.Contains(d.Summary, text) {
			return true
		}
	}
	return false
}

// TestApplyVMSizeDetectsRevertedHotPlug verifies that an update the engine accepted but did not apply,
// as after a failed CPU hot-plug, is reported as an error instead of being recorded as done.
func TestApplyVMSizeDetectsRevertedHotPlug(t *testing.T) {
	t.Parallel()
	p := newProvider(newTestLogger(t)).(*provider)
	api := newFakeVMSizeAPI(t)
	api.ignoreTopology = true
	api.seed("vm1", fakeVMSize{memory: 4 * gib, maxMemory: 16 * gib, topology: vmCPUTopology{1, 2, 1}})
	p.vmSizeAPI = api

	diags := p.applyVMSize(context.Background(), newVMSizeData(t, p, "vm1"), "vm1", nil)
	if !diags.HasError() {
		t.Fatalf("expected an error when the engine did not apply the CPU change")
	}
}

// TestApplyVMSizeWarnsWhenRestartNeeded verifies that a change stored only in the next-run
// configuration succeeds with a warning that the VM needs a restart.
func TestApplyVMSizeWarnsWhenRestartNeeded(t *testing.T) {
	t.Parallel()
	p := newProvider(newTestLogger(t)).(*provider)
	api := newFakeVMSizeAPI(t)
	api.hotPlug = false
	api.seed("vm1", fakeVMSize{memory: 4 * gib, maxMemory: 16 * gib, topology: vmCPUTopology{1, 2, 1}})
	p.vmSizeAPI = api

	diags := p.applyVMSize(context.Background(), newVMSizeData(t, p, "vm1"), "vm1", nil)
	if diags.HasError() {
		t.Fatalf("expected no error, got: %v", diags)
	}
	if !hasWarning(diags, "needs a restart") {
		t.Fatalf("expected a restart warning, got: %v", diags)
	}
	if api.updates != 1 {
		t.Fatalf("expected one update, got %d", api.updates)
	}
}

// TestVMResizeInPlace verifies that changing memory and CPU on ovirt_vm updates the VM in place:
// the VM keeps its ID and the change is sent to the engine.
func TestVMResizeInPlace(t *testing.T) {
	t.Parallel()
	p := newProvider(newTestLogger(t)).(*provider)
	api := newFakeVMSizeAPI(t)
	p.vmSizeAPI = api
	testHelper := p.getTestHelper()
	name := testHelper.GenerateTestResourceName(t)

	config := func(memoryGiB int64, sockets int) string {
		return fmt.Sprintf(
			`
provider "ovirt" {
	mock = true
}

data "ovirt_blank_template" "blank" {
}

resource "ovirt_vm" "test" {
	template_id = data.ovirt_blank_template.blank.id
	cluster_id  = "%s"
	name        = "%s"
	memory      = %d
	cpu_cores   = 1
	cpu_sockets = %d
	cpu_threads = 1
}
`,
			testHelper.GetClusterID(),
			name,
			memoryGiB*gib,
			sockets,
		)
	}

	var firstID string
	resource.UnitTest(
		t, resource.TestCase{
			ProviderFactories: p.getProviderFactories(),
			Steps: []resource.TestStep{
				{
					Config: config(1, 1),
					Check: func(s *terraform.State) error {
						rs := s.RootModule().Resources["ovirt_vm.test"]
						firstID = rs.Primary.ID
						api.seed(firstID, fakeVMSize{memory: gib, maxMemory: 4 * gib, topology: vmCPUTopology{1, 1, 1}})
						return nil
					},
				},
				{
					Config: config(2, 2),
					Check: resource.ComposeTestCheckFunc(
						func(s *terraform.State) error {
							if id := s.RootModule().Resources["ovirt_vm.test"].Primary.ID; id != firstID {
								return fmt.Errorf("VM was replaced: ID %s became %s", firstID, id)
							}
							if api.updates != 1 {
								return fmt.Errorf("expected one CPU and memory update, got %d", api.updates)
							}
							return nil
						},
						resource.TestCheckResourceAttr("ovirt_vm.test", "memory", fmt.Sprint(2*gib)),
						resource.TestCheckResourceAttr("ovirt_vm.test", "cpu_sockets", "2"),
					),
				},
				{
					// The applied change leaves no diff behind.
					Config:   config(2, 2),
					PlanOnly: true,
				},
				{
					Config:  config(2, 2),
					Destroy: true,
				},
			},
		},
	)
}
