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
console.log(out.join(","));
`

func TestTheOpenCodePluginWorksInBothMajorVersions(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if exec.Command(node, "-e", "process.exit(process.features.typescript ? 0 : 1)").Run() != nil {
		t.Skip("this node does not run TypeScript")
	}
	src, err := os.ReadFile("templates/plugin/ai.opencode/plugins/boxer.ts")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	plugin, drive := filepath.Join(dir, "boxer.ts"), filepath.Join(dir, "drive.mjs")
	for path, body := range map[string]string{plugin: string(src), drive: drivePlugin} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := exec.Command(node, drive, plugin).CombinedOutput()
	if want := "boxer,boxed,npm test,boxed,npm test,no,no"; err != nil || !strings.Contains(string(out), want) {
		t.Fatalf("want %s, got %v\n%s", want, err, out)
	}
}
