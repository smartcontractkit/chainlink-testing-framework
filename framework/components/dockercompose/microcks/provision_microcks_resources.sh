#!/usr/bin/env bash

set -o nounset
set -eou pipefail

SPEC_DIR="${MICROCKS_API_SPEC_PATH:-/api-specs}"
MANIFEST="${MICROCKS_ARTIFACTS_FILE:-${SPEC_DIR}/artifacts.txt}"

[ -f "$MANIFEST" ] || { echo "manifest not found: $MANIFEST" >&2; exit 1; }

microcks login ${MICROCKS_URL}

grep -vE '^[[:space:]]*(#|$)' "$MANIFEST" | while IFS= read -r entry; do
  # Skip CRLF
  entry=${entry%$'\r'}
  echo "importing ${entry}"
  microcks import "${SPEC_DIR}/${entry}"
done
