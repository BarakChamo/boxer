#!/usr/bin/env bash
# Give a GitHub Linux runner a TMPDIR whose files can be cloned. Its ext4 cannot, and the tests of
# setup_inputs skip where that is so.
set -euo pipefail
# Sparse, and larger than min_free_gb: with less free, boxer caches nothing and its cache tests fail.
truncate -s 32G "$RUNNER_TEMP/xfs.img"
mkfs.xfs -q "$RUNNER_TEMP/xfs.img"
# Not under /mnt: gc keeps the sandboxes of worktrees there, whose drive may only be unplugged.
sudo mkdir /clone
sudo mount -o loop "$RUNNER_TEMP/xfs.img" /clone
sudo chmod 1777 /clone
echo "TMPDIR=/clone" >> "$GITHUB_ENV"
