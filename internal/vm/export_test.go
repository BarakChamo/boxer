package vm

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

// SwapProcessesForTest replaces the process table and kill used by the boot-process sweep.
func SwapProcessesForTest(list func() ([]byte, error), end func(int) error) (restore func()) {
	l, e := listProcesses, endProcess
	listProcesses, endProcess = list, end
	return func() { listProcesses, endProcess = l, e }
}
