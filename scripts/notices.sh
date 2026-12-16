#!/usr/bin/env bash
# Generate the notices for one release target in module path order.
set -euo pipefail
go=${GO:-go}
root=$("$go" env GOROOT)
modules=$(CGO_ENABLED=0 GOOS="$1" GOARCH="$2" GOARM="$3" "$go" list -deps -buildvcs=false \
    -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}}{{"\t"}}{{.Dir}}{{end}}{{end}}' \
    ./cmd/gomcp | LC_ALL=C sort -u)

{
    printf 'Go standard library and runtime\n\n'
    cat "$root/LICENSE"
    shopt -s nullglob nocaseglob
    while IFS=$'\t' read -r module dir; do
        [[ -n "$module" ]] || continue
        [[ -d "$dir" ]] || { echo "No directory for $module" >&2; exit 1; }
        licensed=false
        for file in "$dir"/{LICENSE*,LICENCE*,COPYING*,NOTICE*}; do
            [[ -f "$file" ]] || continue
            case "${file##*/}" in
                [Nn][Oo][Tt][Ii][Cc][Ee]*) ;;
                *) licensed=true ;;
            esac
            printf '\n\n%s (%s)\n\n' "$module" "${file##*/}"
            cat "$file"
        done
        if ! "$licensed"; then
            echo "No license file for $module" >&2
            exit 1
        fi
    done <<< "$modules"
} > "$4"
