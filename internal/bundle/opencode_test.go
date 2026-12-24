package bundle

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// OpenCode 1 and 2 load different plugin shapes, and each skips the other's without a word while
// commands run on the host. Drive the one file through both, with boxer's answer faked.
const drivePlugin = `
let answer = '{"command":"boxed"}';
globalThis.Bun = { spawn: () => ({ stdout: new Blob([answer]).stream(), stderr: new Blob([]).stream(), exited: Promise.resolve(0) }) };
const p = (await import(process.argv[2])).default;
const hooks = {};
await p.setup({ location: { directory: "/r" }, tool: { hook: async (n, f) => { hooks[n] = f; } }, event: { subscribe: async function* () {} } });
const v1 = await p.server({ directory: "/r" });
const two = async (tool) => { const e = { tool, input: { command: "npm test" } }; await hooks["execute.before"](e); return e.input.command; };
const one = async (tool) => { const o = { args: { command: "npm test" } }; await v1["tool.execute.before"]({ tool }, o); return o.args.command; };
const denied = (f) => f.then(() => "ran", (e) => e.message);
const out = [p.id, await two("shell"), await two("read"), await one("bash"), await one("read")];
answer = '{"deny":"no"}';
out.push(await denied(two("shell")), await denied(one("bash")));
// No boxer on PATH: refused in one sentence, a session still starts, and the opt-out is honoured.
globalThis.Bun.spawn = () => { throw new Error("Executable not found in $PATH"); };
out.push((await denied(one("bash"))).includes("start this agent with BOXER_MODE=off"));
await v1.event({ event: { type: "session.created" } });
process.env.BOXER_MODE = "off";
out.push(await one("bash"));
console.log(out.join(","));
`

func TestTheOpenCodePluginWorksInBothMajorVersions(t *testing.T) {
	out, err := driveAdapter(t, "ai.opencode/plugins/boxer.ts", drivePlugin)
	if want := "boxer,boxed,npm test,boxed,npm test,no,no,true,npm test"; err != nil || !strings.Contains(string(out), want) {
		t.Fatalf("want %s, got %v\n%s", want, err, out)
	}
}

// driveAdapter runs a TypeScript adapter under node with a script that plays the harness.
func driveAdapter(t *testing.T, adapter, script string) ([]byte, error) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if exec.Command(node, "-e", "process.exit(process.features.typescript ? 0 : 1)").Run() != nil {
		t.Skip("this node does not run TypeScript")
	}
	src, err := os.ReadFile("templates/plugin/" + adapter)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	plugin, drive := filepath.Join(dir, "boxer.ts"), filepath.Join(dir, "drive.mjs")
	typebox := filepath.Join(dir, "node_modules", "@sinclair", "typebox")
	if err := os.MkdirAll(typebox, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{plugin: string(src), drive: script,
		filepath.Join(typebox, "package.json"): `{"type":"module","main":"index.js"}`,
		filepath.Join(typebox, "index.js"):     "export const Type = { Object: (x) => x, String: (x) => x };"} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(node, drive, plugin)
	cmd.Env = []string{"PATH=" + dir, "HOME=" + dir} // no boxer
	return cmd.CombinedOutput()
}

const drivePi = `
const hooks = {}, sent = [];
(await import(process.argv[2])).default({ on: (n, f) => { hooks[n] = f; }, registerTool: () => {}, sendMessage: (m) => sent.push(m.content) });
const call = () => hooks.tool_call({ toolName: "bash", input: { command: "npm test" } }, { cwd: "/" });
await hooks.session_start({}, { cwd: "/" });
const r = await call();
process.env.BOXER_MODE = "off";
console.log([sent.length, r.block, r.reason.includes("start this agent with BOXER_MODE=off"), await call()].join(","));
`

// Without boxer, pi refuses a command in the same sentence, and lets it run for a person who opted out.
func TestThePiExtensionWithoutBoxer(t *testing.T) {
	out, err := driveAdapter(t, "works.earendil.pi/extensions/boxer.ts", drivePi)
	if want := "1,true,true,\n"; err != nil || string(out) != want {
		t.Fatalf("want %q, got %v\n%s", want, err, out)
	}
}
