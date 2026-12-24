package vm_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// guard runs script in node against one section of unkernel.mjs. The guest's own kernel stops most
// of what these ask for before the supervisor sees it, but that kernel is the guest's to change, so
// what the supervisor answers is asked of it directly.
func guard(t *testing.T, section, script string, args ...string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	src, err := os.ReadFile("unkernel.mjs")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(src), "// ---- "+section+" ")
	body, _, end := strings.Cut(rest, "\n// ---- ")
	if !ok || !end {
		t.Fatalf("no section %q in unkernel.mjs", section)
	}
	_, body, _ = strings.Cut(body, "\n")
	file := filepath.Join(t.TempDir(), "guard.mjs")
	if err := os.WriteFile(file, []byte(`import fs from "node:fs"; import assert from "node:assert/strict";
class FsError extends Error { constructor(code, m) { super(m); this.code = code } }
const U = { FsError }; const spec = {}; const args = process.argv.slice(2);
`+body+"\n"+script), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, append([]string{file}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestUnkernelMountFollowsNoLinkOutOfItself(t *testing.T) {
	base := t.TempDir()
	for _, d := range []string{"work/real", "outside"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"work/real/s", "outside/s"} {
		if err := os.WriteFile(filepath.Join(base, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"work/dir": "outside", "work/file": "outside/s"} {
		if err := os.Symlink(filepath.Join(base, to), filepath.Join(base, link)); err != nil {
			t.Fatal(err)
		}
	}
	guard(t, "the mounts", `
const [work, outside] = args, f = rootedFs(work), before = fs.lstatSync(outside + "/s", { bigint: true });
const rw = { read: true, write: true }, text = (h) => new TextDecoder().decode(h.read(0, 99));
assert.equal(text(f.open("/real/s", rw)), "work/real/s");
assert.equal(f.getattr("/dir").type, "symlink");
for (const p of ["/dir/s", "/dir/../real/s", "/../outside/s", "/real/./s", "real/s", "/real\0/s"]) {
  for (const [name, op] of Object.entries({
    getattr: () => f.getattr(p), open: () => f.open(p, rw), readlink: () => f.readlink(p),
    create: () => f.create(p + "2", 0o644), mkdir: () => f.mkdir(p + "3", 0o755), symlink: () => f.symlink(p + "4", "x"),
    remove: () => f.remove(p, false), setattr: () => f.setattr(p, { mode: 0o777, size: 0 }),
    "rename out": () => f.rename("/real/s", p), "rename in": () => f.rename(p, "/real/t"),
    "link out": () => f.link("/real/s", p + "5"), "link in": () => f.link(p, "/real/u"),
  })) assert.throws(op, undefined, name + " " + p);
}
assert.throws(() => f.readdir("/dir"));
// A link itself may be read, moved and removed. What it points at is not opened, changed or linked.
assert.throws(() => f.open("/file", rw));
assert.throws(() => f.create("/file", 0o644));
assert.throws(() => f.link("/file", "/real/v"));
f.setattr("/file", { mode: 0o600, mtimeMs: 1e12 });
assert.equal(f.readlink("/file"), outside + "/s");
f.rename("/file", "/moved"); f.remove("/moved", false);
assert.deepEqual(fs.readdirSync(outside), ["s"]);
const after = fs.lstatSync(outside + "/s", { bigint: true });
assert.deepEqual([after.mode, after.size, after.mtimeNs], [before.mode, before.size, before.mtimeNs]);
assert.deepEqual(f.readdir("/real").map((e) => e.name), ["s"]);
`, filepath.Join(base, "work"), filepath.Join(base, "outside"))
}

func TestUnkernelNetworkPolicy(t *testing.T) {
	guard(t, "the network", `
let policy, inner, options;
U.directBackend = () => ({ connect() {}, udp() {}, lookup: async (n) => ({ "a.com": ["9.9.9.9"], "b.com": ["8.8.8.8"] })[n] });
U.policyBackend = (i, p, o) => { inner = i; policy = p; options = o; return i; };
const tcp = (host, port, name) => policy({ transport: "tcp", host, port, name }), udp = (host) => policy({ transport: "udp", host, port: 53 });
const as = (s) => { for (const k in spec) delete spec[k]; Object.assign(spec, s); denials.length = 0; return network(); };

assert.equal(as({ network: "off" }), undefined);

as({ network: "on" });
assert.equal(tcp("1.1.1.1", 22), true);
for (const h of ["127.0.0.1", "127.9.9.9", "0.0.0.0"]) assert.equal(tcp(h, 80), false, h);

as({ network: "allowlist", allow_hosts: ["A.com"], allow_cidrs: ["10.1.0.0/16", "192.0.2.7", "0.0.0.0/32"] });
assert.equal(options.connectByName, true);
assert.equal(tcp("9.9.9.9", 22), false, "an address before its name was looked up");
assert.deepEqual(await inner.lookup("a.COM."), ["9.9.9.9"]);
await assert.rejects(inner.lookup("b.com"), { code: "ENOTFOUND" }); // nor is it asked of the resolver
assert.equal(denials.at(-1).dest, "b.com");
assert.equal(tcp("9.9.9.9", 22), true);
assert.equal(tcp("9.9.9.9", 443, "a.com"), true);
assert.equal(tcp("9.9.9.9", 443, "b.com"), false, "another site behind an allowed address");
assert.equal(tcp("8.8.8.8", 443), false);
assert.equal(denials.at(-1).dest, "8.8.8.8:443");
assert.deepEqual(tcp("10.1.2.3", 443, "b.com"), { host: "10.1.2.3" });
assert.deepEqual(tcp("192.0.2.7", 22), { host: "192.0.2.7" });
assert.equal(tcp("192.0.2.8", 22), false);
assert.deepEqual(udp("10.1.2.3"), { host: "10.1.2.3" });
const told = denials.length;
assert.equal(udp("9.9.9.9"), false);
assert.equal(denials.length, told, "QUIC to an allowed host is not a refusal to report");
assert.equal(tcp("0.0.0.0", 80), false);

as({ network: "allowlist", allow_cidrs: ["0.0.0.0/0"] });
assert.deepEqual(tcp("1.1.1.1", 22), { host: "1.1.1.1" });
assert.equal(tcp("127.0.0.1", 22), false, "this machine's loopback");

as({ network: "allowlist", allow_hosts: ["a.com"], enforce_sni: true });
await inner.lookup("a.com");
assert.equal(tcp("9.9.9.9", 22), false);
assert.equal(tcp("9.9.9.9", 443, "a.com"), true);
`)
}
