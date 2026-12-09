#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail
umask 077
cd "$(dirname "$0")"
: "${SURGE_STATE:?Set SURGE_STATE to a private, persistent demo directory outside the checkout}"
export SURGE_STATE
python3 - <<'PY'
import os
from pathlib import Path
p = Path(os.environ["SURGE_STATE"])
if not p.is_absolute() or p.is_symlink() or p.resolve().is_relative_to(Path.cwd().parents[2]):
    raise SystemExit("use an absolute state directory outside the checkout")
p.mkdir(mode=0o700, parents=True, exist_ok=True)
if p.stat().st_uid != os.getuid() or p.stat().st_mode & 0o077:
    raise SystemExit("demo state must be owned by you and private")
PY
export PYTHONPYCACHEPREFIX="$SURGE_STATE/pycache"
case "${1:-}" in
    render|setup)
        [[ $(uname -sm) == 'Linux x86_64' ]] || { echo 'Build the helper on Linux amd64.' >&2; exit 1; }
        cc -O2 -Wall -static -s ctl.c -o "$SURGE_STATE/ctl"
        ;;
    run|deadline|reset|recover) ;;
    *) echo "usage: $0 {render|setup|run|deadline|reset|recover}" >&2; exit 2 ;;
esac
case "$1" in
    render) python3 -c 'from lab import prepare; prepare("1.20.4", 0, True, offline=True); prepare("1.20.5", 1, False, offline=True); print("Demo and opt-out chart checks passed.")' ;;
    setup) python3 -u -c 'from lab import setup; setup()' ;;
    run) python3 -u -c 'from surge import run_demo; from verify import proof; proof(run_demo())' ;;
    deadline) python3 -u deadline.py ;;
    reset) python3 -u reset.py ;;
    recover) python3 -u recover.py ;;
esac
