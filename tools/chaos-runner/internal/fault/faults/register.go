package faults

import "github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"

// NewDefaultRegistry constructs a Registry populated with all built-in fault plugins.
func NewDefaultRegistry() *fault.Registry {
	reg := fault.NewRegistry()
	reg.Register(ContainerCPUThrottle{})
	reg.Register(ContainerMemoryLimit{})
	reg.Register(WorkerMemoryLeak{})
	reg.Register(WorkerLatency{})
	reg.Register(DiskPressure{})
	reg.Register(NetworkDegradation{})
	reg.Register(HostCPUStress{})
	reg.Register(HostThermalLoad{})
	reg.Register(LoadProfile{})
	return reg
}
