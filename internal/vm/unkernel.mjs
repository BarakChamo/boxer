// The process behind one unkernel sandbox. unkernel is a library and not a daemon: the guest lives
// in the process that booted it, so boxer keeps this one running per sandbox and talks to it over a
// socket only this user can open. internal/vm/unkernel.go starts it and is its only client.
//
//   node unkernel.mjs <sdk entry> fetch <distro>
//   node unkernel.mjs <sdk entry> run <machine directory> <socket>
import fs from "node:fs";
import net from "node:net";
import path from "node:path";
import { Readable, Writable } from "node:stream";
import { pathToFileURL } from "node:url";

const [major, minor] = process.versions.node.split(".").map(Number);
if (major < 24 || (major === 24 && minor < 20)) {
  console.error(`unkernel needs Node 24.20 or newer; the node on PATH is ${process.versions.node}`);
  process.exit(1);
}
const [sdk, verb, arg, socketPath] = process.argv.slice(2);
const U = await import(pathToFileURL(sdk).href);
const fail = (e) => {
  console.error(e?.message ?? String(e));
  process.exit(1);
};
process.on("unhandledRejection", (e) => console.error("unhandled:", e?.message ?? e));

if (verb === "fetch") {
  await U.fetchDistro(arg).catch(fail);
  process.exit(0);
}

const dir = arg;
const spec = JSON.parse(fs.readFileSync(path.join(dir, "machine.json"), "utf8"));

// ---- the network -----------------------------------------------------------------------------

const denials = [];
function deny(operation, dest) {
  denials.push({ timestamp: new Date().toISOString(), operation, dest });
  if (denials.length > 200) denials.shift();
}

const ip4 = (s) => {
  const p = /^(\d+)\.(\d+)\.(\d+)\.(\d+)$/.exec(s);
  return p ? ((+p[1] << 24) | (+p[2] << 16) | (+p[3] << 8) | +p[4]) >>> 0 : undefined;
};

function network() {
  if (spec.network === "off") return undefined;
  const direct = U.directBackend();
  // The guest's root owns its network stack and can address a packet to 127.0.0.1, which is this
  // machine's once it is a socket here. Those are never the guest's to reach.
  const host = (a) => {
    const top = (ip4(a) ?? 0) >>> 24;
    return top === 127 || top === 0;
  };
  if (spec.network === "on") return U.policyBackend(direct, (q) => !host(q.host), { sniff: {} });

  const names = new Set((spec.allow_hosts ?? []).map((h) => h.toLowerCase()));
  const blocks = (spec.allow_cidrs ?? []).flatMap((c) => {
    const [a, bits = "32"] = c.split("/");
    const mask = +bits === 0 ? 0 : (0xffffffff << (32 - bits)) >>> 0;
    return ip4(a) === undefined ? [] : [[(ip4(a) & mask) >>> 0, mask]]; // the guest has no IPv6
  });
  const known = new Set(); // the addresses allowed names have resolved to
  const gated = {
    connect: (a, ev) => direct.connect(a, ev),
    udp: (a, ev) => direct.udp(a, ev),
    close: () => direct.close?.(),
    async lookup(name) {
      const n = name.toLowerCase().replace(/\.$/, "");
      if (!names.has(n)) {
        deny("resolve", n);
        throw Object.assign(new Error("not on the allowlist"), { code: "ENOTFOUND" });
      }
      const got = await direct.lookup(n);
      for (const a of got) known.add(a);
      return got;
    },
  };
  return U.policyBackend(gated, (q) => {
    if (host(q.host)) return false;
    const n = ip4(q.host);
    // By address as it was asked for: connectByName would follow the name the guest sent instead.
    if (blocks.some(([a, mask]) => ((n & mask) >>> 0) === a)) return { host: q.host };
    if (q.transport === "tcp") {
      if (q.name ? names.has(q.name) : known.has(q.host) && !spec.enforce_sni) return true;
      deny("connect", q.name ? `${q.name}:${q.port}` : `${q.host}:${q.port}`);
      return false;
    }
    // UDP names nobody. QUIC to an allowed host falls back to TCP, so it is not worth reporting.
    if (!known.has(q.host)) deny("connect", `${q.host}:${q.port}`);
    return false;
  }, { connectByName: true });
}

// ---- the mounts ------------------------------------------------------------------------------

// A host directory for the guest. The SDK has one, nodeFs, which hands a path the guest names to
// the host as it is, and the host follows a symbolic link in the middle of it: a guest that swaps a
// directory it holds for a link to ~/.ssh reads the files there. Here no directory on the way to a
// name may be a link. The check and what it is for are one synchronous step, so no other request of
// the guest runs between them.
//
// shortcut: a process on the host that swaps a directory for a link in that instant is not caught;
// closing it takes openat(2), which Node does not have.
function rootedFs(top) {
  const root = fs.realpathSync(top);
  const C = fs.constants;
  const error = (code, m) => new U.FsError(code, m);
  const at = (p) => {
    if (!p.startsWith("/") || p.includes("\0")) throw error("EINVAL", "bad path");
    const parts = p.split("/").filter(Boolean);
    if (parts.some((c) => c === "." || c === "..")) throw error("EINVAL", "bad path");
    let here = root;
    for (const c of parts.slice(0, -1)) {
      here += "/" + c;
      if (!fs.lstatSync(here).isDirectory()) throw error("ESTALE", "a directory on the path is no longer one");
    }
    return parts.length ? here + "/" + parts.at(-1) : root;
  };
  const attr = (st) => ({
    type: st.isDirectory() ? "dir" : st.isSymbolicLink() ? "symlink" : "file",
    mode: Number(st.mode) & 0o7777,
    size: Number(st.size),
    nlink: Number(st.nlink),
    atimeMs: Number(st.atimeNs) / 1e6,
    mtimeMs: Number(st.mtimeNs) / 1e6,
    ctimeMs: Number(st.ctimeNs) / 1e6,
    ino: st.ino,
    dev: st.dev,
  });
  const big = { bigint: true };
  const text = new TextDecoder("utf-8", { fatal: true });
  const decode = (raw) => {
    try {
      return text.decode(raw);
    } catch {
      return undefined; // a name the guest's side of the mount cannot carry
    }
  };
  const open = (rp, flags, mode) => {
    const fd = fs.openSync(rp, flags | C.O_NOFOLLOW | C.O_NONBLOCK, mode);
    const st = fs.fstatSync(fd);
    if (!st.isFile()) {
      fs.closeSync(fd);
      throw error(st.isDirectory() ? "EISDIR" : "EPERM", "not a regular file");
    }
    return {
      read(offset, length) {
        const buf = new Uint8Array(length);
        let n = 0;
        for (let got; n < length && (got = fs.readSync(fd, buf, n, length - n, offset + n)); ) n += got;
        return buf.subarray(0, n);
      },
      write(offset, data) {
        let n = 0;
        while (n < data.length) n += fs.writeSync(fd, data, n, data.length - n, offset + n);
        return n;
      },
      getattr: () => attr(fs.fstatSync(fd, big)),
      setattr(a) {
        if (a.size !== undefined) fs.ftruncateSync(fd, a.size);
        if (a.mode !== undefined) fs.fchmodSync(fd, a.mode & 0o7777);
        if (a.atimeMs !== undefined || a.mtimeMs !== undefined) {
          const now = fs.fstatSync(fd);
          fs.futimesSync(fd, (a.atimeMs ?? now.atimeMs) / 1e3, (a.mtimeMs ?? now.mtimeMs) / 1e3);
        }
      },
      fsync: () => new Promise((ok, no) => fs.fsync(fd, (e) => (e ? no(e) : ok()))),
      close: () => fs.closeSync(fd),
    };
  };
  return {
    getattr: (p) => attr(fs.lstatSync(at(p), big)),
    readdir(p) {
      const d = at(p);
      if (!fs.lstatSync(d).isDirectory()) throw error("ENOTDIR", "not a directory");
      const out = [];
      for (const raw of fs.readdirSync(d, { encoding: "buffer" })) {
        const name = decode(raw);
        if (name === undefined) continue;
        try {
          const { type, ino, dev } = attr(fs.lstatSync(`${d}/${name}`, big));
          out.push({ name, type, ino, dev });
        } catch {
          // gone since it was listed
        }
      }
      return out;
    },
    readlink(p) {
      const to = decode(fs.readlinkSync(at(p), { encoding: "buffer" }));
      if (to === undefined) throw error("EILSEQ", "a link target that is not UTF-8");
      return to;
    },
    open: (p, f) => open(at(p), (f.write ? (f.read ? C.O_RDWR : C.O_WRONLY) : C.O_RDONLY) | (f.truncate ? C.O_TRUNC : 0)),
    create: (p, mode) => open(at(p), C.O_RDWR | C.O_CREAT | C.O_EXCL, mode),
    mkdir: (p, mode) => fs.mkdirSync(at(p), { mode }),
    symlink: (p, target) => fs.symlinkSync(target, at(p)),
    remove: (p, isDir) => (isDir ? fs.rmdirSync(at(p)) : fs.unlinkSync(at(p))),
    rename: (from, to) => fs.renameSync(at(from), at(to)),
    link(target, p) {
      const from = at(target);
      if (!fs.lstatSync(from).isFile()) throw error("EPERM", "not a regular file");
      fs.linkSync(from, at(p));
    },
    setattr(p, a) {
      const rp = at(p);
      const st = fs.lstatSync(rp);
      const times = [(a.atimeMs ?? st.atimeMs) / 1e3, (a.mtimeMs ?? st.mtimeMs) / 1e3];
      const timed = a.atimeMs !== undefined || a.mtimeMs !== undefined;
      if (st.isSymbolicLink()) {
        if (a.size !== undefined) throw error("EINVAL", "a link has no size to set");
        if (timed) fs.lutimesSync(rp, ...times);
        return;
      }
      if (a.size !== undefined) fs.truncateSync(rp, a.size);
      if (a.mode !== undefined) fs.chmodSync(rp, a.mode & 0o7777);
      if (timed) fs.utimesSync(rp, ...times);
    },
    statfs: () => fs.statfsSync(root),
  };
}

// ---- boot ------------------------------------------------------------------------------------

const boot = async () => {
  const distro = await U.fetchDistro(spec.distro);
  const kernel = await U.loadKernelModule(U.bundledKernelUrl, { smp: spec.cpus > 1 });
  // What the sandbox installs lives here, across a stop.
  const disk = path.join(dir, "data.img");
  if (!fs.existsSync(disk)) {
    const fresh = disk + ".new";
    fs.rmSync(fresh, { force: true });
    await U.createImageFromKwsparse(fresh, U.bundledBoot(kernel).datadisk);
    fs.renameSync(fresh, disk);
  }
  const vm = await U.createKernel({
    kernel, distro, net: network(), cpus: spec.cpus, memoryMiB: spec.memory_mib,
    disks: [await U.openDisk(disk)], log: (m) => console.error(m),
  });
  // The disk is mounted at /data, where projects keep things too. The root file system holds it open,
  // so its own name for it can go.
  if (spec.mounts.some((m) => /^\/data(\/|$)/.test(m.guest))) {
    const r = await vm.exec("umount", ["-l", "/data"], { user: "root" });
    if (r.exitCode !== 0) throw new Error(`could not make room for the mount at /data: ${r.stderr}`);
  }
  // Outer directories first, so that a mount inside another one is not hidden by it.
  for (const m of spec.mounts.toSorted((a, b) => a.guest.length - b.guest.length)) {
    await vm.mount(m.guest, rootedFs(m.host), { readOnly: m.read_only });
  }
  for (const p of spec.ports) await forward(vm, p);
  return vm;
};

function forward(vm, { address, host, guest }) {
  const server = net.createServer({ allowHalfOpen: true }, async (c) => {
    c.on("error", () => {});
    try {
      const g = await vm.connect(guest);
      Readable.fromWeb(g.readable).on("error", () => c.destroy()).pipe(c);
      c.pipe(Writable.fromWeb(g.writable).on("error", () => c.destroy()));
      c.on("close", () => g.close().catch(() => {}));
    } catch {
      c.destroy(); // nothing in the guest listens there yet
    }
  });
  return new Promise((ok, no) => {
    server.on("error", (e) => no(new Error(`host port ${host}: ${e.message}`)));
    server.listen({ host: address, port: host }, ok);
  });
}

const vm = await boot().catch(fail);

let stopping;
const stop = () => (stopping ??= (async () => {
  await Promise.race([vm.sync(), new Promise((r) => setTimeout(r, 5000))]).catch(() => {});
  process.exit(0);
})());
process.on("SIGTERM", stop);
process.on("SIGINT", stop);
vm.exited.then(({ kind, reason }) => {
  if (!stopping) fail(`the guest ended: ${kind} ${reason ?? ""}`);
});

// ---- requests --------------------------------------------------------------------------------

// A frame is a type byte, a 4-byte big-endian length and that many bytes. The client sends one
// request, R, and for an exec then I (stdin), E (its end), W (window size) and S (a signal). The
// answer is K (started), O and M (stdout and stderr) and X (the end), or J (a result), or F.
async function* frames(socket) {
  let held = Buffer.alloc(0);
  for await (const chunk of socket) {
    held = held.length ? Buffer.concat([held, chunk]) : chunk;
    while (held.length >= 5) {
      const end = 5 + held.readUInt32BE(1);
      if (held.length < end) break;
      yield [String.fromCharCode(held[0]), held.subarray(5, end)];
      held = held.subarray(end);
    }
  }
}

async function serve(socket) {
  const gone = new Promise((r) => socket.on("close", r));
  socket.on("error", () => {});
  const send = async (type, body = "") => {
    const data = typeof body === "string" ? Buffer.from(body) : body;
    const head = Buffer.alloc(5);
    head.write(type, 0, "latin1");
    head.writeUInt32BE(data.length, 1);
    socket.cork();
    socket.write(head);
    const room = socket.write(data);
    socket.uncork();
    if (!room && !socket.destroyed) await Promise.race([new Promise((r) => socket.once("drain", r)), gone]);
  };
  const json = (type, v) => send(type, JSON.stringify(v));
  const input = frames(socket);
  const first = await input.next();
  if (first.done) return;
  const q = JSON.parse(first.value[1].toString());
  if (q.op === "egress") return json("J", denials.slice(-q.limit)).then(() => socket.end());
  if (q.op === "stop") return stop();

  const [program, ...args] = q.argv;
  const options = { env: q.env, cwd: q.cwd || "/", user: q.user || "root" };
  let p;
  try {
    p = await vm.spawn(program, args, q.tty
      ? { ...options, cols: q.cols || 80, rows: q.rows || 24, term: q.term || "xterm-256color" }
      : { ...options, pty: false });
  } catch (e) {
    await json("F", { stage: e.stage, code: e.guestCode, message: e.message });
    return socket.end();
  }
  gone.then(() => p.close()).catch(() => {});
  await send("K");
  const pump = async (type, stream) => {
    for await (const b of stream) await send(type, b);
  };
  const outputs = q.tty ? [pump("O", p.output)] : [pump("O", p.stdout), pump("M", p.stderr)];
  (async () => {
    const w = q.tty ? undefined : p.stdin.getWriter();
    for await (const [type, body] of input) {
      if (type === "I") await (w ? w.write(new Uint8Array(body)) : p.write(new Uint8Array(body)));
      else if (type === "E") await (w ? w.close() : p.write("\x04"));
      else if (type === "S") p.kill(body.toString());
      else if (type === "W" && q.tty) p.resize(body.readUInt16BE(0), body.readUInt16BE(2));
    }
  })().catch(() => {}); // the program closed its stdin, or ended
  await Promise.all(outputs);
  const end = await p.ended;
  await json("X", { code: end.type === "exit" ? end.code : 128 + U.TTY_SIGNALS.indexOf(end.signal.replace(/^SIG/, "")) + 1 });
  socket.end();
}

const server = net.createServer((s) => serve(s).catch((e) => {
  console.error("request failed:", e?.message ?? e);
  s.destroy();
}));
server.on("error", fail);
fs.rmSync(socketPath, { force: true }); // left by one that was killed: unkernel.go found nobody on it
server.listen(socketPath); // this is what says the machine is running
