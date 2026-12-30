#!/bin/sh
set -eu

if [ "$#" -eq 0 ]; then
    echo "Usage: $0 <Go binary> [<Go binary> ...]" >&2
    exit 2
fi

expected="go$(awk '$1 == "go" { print $2; exit }' go.mod)"
for binary do
    version=$(go version "$binary")
    printf '%s\n' "$version"
    if [ "${version##* }" != "$expected" ]; then
        printf '%s: expected embedded %s\n' "$binary" "$expected" >&2
        exit 1
    fi
done
