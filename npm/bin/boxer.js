#!/usr/bin/env node
// Runs the boxer binary that postinstall.js downloaded into vendor/, forwarding arguments,
// standard streams, signals and the exit code unchanged.
'use strict';
const path = require('path');
const fs = require('fs');
const os = require('os');
const { spawn, spawnSync } = require('child_process');

const binary = path.join(__dirname, '..', 'vendor', 'boxer');
if (!fs.existsSync(binary)) {
  // npm is moving towards refusing install scripts by default, and a package whose binary only
  // arrives through postinstall is broken the moment that happens. Fetch it on first use instead
  // of telling the user to reinstall: same script, same checksum check, one line of output.
  const postinstall = path.join(__dirname, '..', 'postinstall.js');
  const fetch = spawnSync(process.execPath, [postinstall], { stdio: 'inherit' });
  if (fetch.status !== 0 || !fs.existsSync(binary)) {
    console.error('boxer-cli: could not download the boxer binary. Install it directly with');
    console.error('  curl -fsSL https://raw.githubusercontent.com/BarakChamo/boxer/main/install.sh | sh');
    process.exit(1);
  }
}

// spawn and not spawnSync, which runs no signal handler until the child has ended: a SIGTERM sent to
// this process alone, as `timeout` and process managers send it, ended the wrapper and left boxer
// running, or did nothing. boxer decides what a signal means; the wrapper only passes it on.
// The handlers come first: a signal between the two would end the wrapper alone.
for (const sig of ['SIGINT', 'SIGTERM', 'SIGHUP', 'SIGQUIT']) {
  // The terminal sends Ctrl-C and Ctrl-\ to the whole group, boxer included: sent again, boxer
  // would read a second one, which ends it without cleaning up.
  const fromTerminal = process.stdin.isTTY && (sig === 'SIGINT' || sig === 'SIGQUIT');
  process.on(sig, () => { if (!fromTerminal) child.kill(sig); });
}
const child = spawn(binary, process.argv.slice(2), { stdio: 'inherit' });
child.on('error', (err) => {
  console.error(`boxer-cli: ${err.message}`);
  process.exit(1);
});
// A binary killed by a signal has no exit code; report it the way a shell does.
child.on('exit', (code, signal) => process.exit(code === null ? 128 + (os.constants.signals[signal] || 0) : code));
