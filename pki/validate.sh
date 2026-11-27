#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
PKI_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
source "$PKI_DIR/lib/common.sh"
source "$PKI_DIR/lib/validate.sh"
check_tools
parse_options "$@"
[[ -d $OUTPUT && ! -L $OUTPUT ]] || fail 'PKI output not found or unsafe'
validate_tree "$OUTPUT"
printf 'All PKI checks passed.\n'
