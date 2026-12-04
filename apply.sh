#!/usr/bin/env bash
# Usage: ./apply.sh /path/to/hydrogo-checkout [--build]
#
# Applies the official Stripe payment gateway module onto a HydroGo checkout.
# Build with `-tags hydrostripe` (or `-tags hydromodules,hydrostripe` alongside hydro-modules).
set -euo pipefail
target="${1:?path to a HydroGo checkout}"
here="$(cd "$(dirname "$0")" && pwd)"
[ -f "$target/go.mod" ] || { echo "not a HydroGo checkout: $target"; exit 1; }

mkdir -p "$target/modules/payments/stripe"
rsync -a --exclude .git --exclude README.md --exclude apply.sh --exclude LICENSE "$here/stripe/" "$target/modules/payments/stripe/"
cp "$here"/wiring/*.go "$target/cmd/hydro/"

(cd "$target" && go mod tidy)

echo "hydro-stripe applied to $target (build with -tags hydrostripe)"
if [ "${2:-}" = "--build" ]; then
  (cd "$target" && go build -tags hydrostripe -o bin/hydro ./cmd/hydro)
  echo "built $target/bin/hydro"
fi
