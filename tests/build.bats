#!/usr/bin/env bats
# Build the server binary the other tests use by default. Run it first:
#   bats tests/build.bats
# The binary is always built to <repo>/mcp-server-susedoc, MCP_SERVER_BIN only
# selects the binary the other tests run.

setup() {
	ROOT=$(cd "$BATS_TEST_DIRNAME/.." && pwd)
	BIN=$ROOT/mcp-server-susedoc
}

@test "go build" {
	command -v go >/dev/null || skip "go is not installed"
	cd "$ROOT"
	run go build -mod=mod -o "$BIN" ./cmd/mcp-server-susedoc
	echo "$output"
	[ "$status" -eq 0 ]
	[ -x "$BIN" ]
}

@test "built binary prints its version" {
	[ -x "$BIN" ] || skip "no binary built"
	run "$BIN" -version
	echo "$output"
	[ "$status" -eq 0 ]
	[ -n "$output" ]
}
