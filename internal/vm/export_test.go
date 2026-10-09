package vm

import "time"

// Exported for tests in the vm_test package: both are unexported implementation details whose
// behaviour is worth asserting directly, because getting either wrong is silent.
var (
	SecretFlagsForTest    = secretFlags
	ClassifyDockerForTest = classifyDocker
)
var ClassifyAppleForTest = classifyApple

// DecodeAppleForTest parses `container inspect` output without needing the runtime.
func DecodeAppleForTest(out string) ([]Machine, error) { return Apple{Bin: "container"}.decode(out) }

// WithSELinuxLabelForTest exposes the mount relabelling to the external tests.
var WithSELinuxLabelForTest = withSELinuxLabel

// LoopbackPortForTest exposes how a publish spec is bound on the container backends.
var LoopbackPortForTest = loopbackPort
var SmolvmFailureForTest = smolvmFailure

// DockerStateForTest is the state boxer reads from a container docker reports in status s.
func DockerStateForTest(s string) string {
	var in dockerInspect
	in.State.Status = s
	return in.machine().State
}

// SwapProcessesForTest replaces the process table and kill used by the boot-process sweep. A
// process the table still lists once it was ended is not waited for, nor killed.
func SwapProcessesForTest(list func() ([]byte, error), end func(int) error) (restore func()) {
	l, e, k, w := listProcesses, endProcess, killProcess, bootExitWait
	listProcesses, endProcess, killProcess, bootExitWait = list, end, func(int) error { return nil }, 0
	return func() { listProcesses, endProcess, killProcess, bootExitWait = l, e, k, w }
}

// SwapKillForTest replaces the SIGKILL of a boot process that outlived bootExitWait, set to wait.
func SwapKillForTest(kill func(int) error, wait time.Duration) (restore func()) {
	k, w := killProcess, bootExitWait
	killProcess, bootExitWait = kill, wait
	return func() { killProcess, bootExitWait = k, w }
}
