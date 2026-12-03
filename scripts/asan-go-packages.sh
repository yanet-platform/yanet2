#!/bin/sh
# Prints the packages whose test binaries contain code of this module that
# imports unsafe or uses cgo, given the go list flags to select with.
#
# Go's AddressSanitizer catches only what unsafe or C code does: an access
# past a Go allocation or a C one, or into freed memory. The plain and race
# suites run the rest. The VM suite runs in its own job.
set -eu

# The listings come first, so a failed one fails the script.
# Generated protobuf code imports unsafe for the protobuf runtime only.
marks=$(go list -asan "$@" -deps -test -f '
	{{- if and .Module .Module.Main -}}
		{{- $unsafe := false -}}{{- $generated := false -}}
		{{- range .Imports -}}
			{{- if eq . "unsafe" }}{{ $unsafe = true }}{{ end -}}
			{{- if eq . "google.golang.org/protobuf/runtime/protoimpl" }}{{ $generated = true }}{{ end -}}
		{{- end -}}
		{{- if or .CgoFiles (and $unsafe (not $generated)) }}{{ .ImportPath }}{{ "\n" }}{{ end -}}
	{{- end -}}' ./...)
tests=$(go list -asan "$@" -test -f '{{.ImportPath}}{{"\t"}}{{join .Deps "\t"}}' ./...)

printf '%s\n' "$tests" | awk -F '\t' -v marks="$marks" '
	BEGIN { split(marks, list, "\n"); for (idx in list) mark[list[idx]] = 1 }
	$1 ~ /\.test$/ && $1 !~ /\/tests\/functional\/main\.test$/ {
		for (idx = 2; idx <= NF; idx++) {
			if ($idx in mark) {
				print substr($1, 1, length($1) - length(".test"))
				next
			}
		}
	}'
