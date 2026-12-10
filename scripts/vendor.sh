#!/bin/sh
# Re-vendor the module graph and clean the vendored Tessera forks.
#
# go.mod pins go.sia.tech/indexd to a commit of the private
# TesseraStorage/tessera-indexd repository and go.sia.tech/siastorage to a
# local checkout of the private siastorage fork (see TESTING.md, "Vendored
# dependencies"). Run this from the repository root with access to both.
set -eu
export GOPRIVATE="${GOPRIVATE:-github.com/TesseraStorage}"
export GOFLAGS=-mod=mod
go mod tidy
go mod vendor
unset GOFLAGS
go run scripts/vendorclean/main.go
go run scripts/vendorclean/main.go -check
go build -mod=vendor ./...
echo "vendor/ refreshed and cleaned"
