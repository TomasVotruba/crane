#!/usr/bin/env bash
# Build crane and start the local page on http://127.0.0.1:8090
set -euo pipefail

cd "$(dirname "$0")"
make build
exec ./crane serve "$@"
