# Helpers for testing mcp-server-susedoc over streamable HTTP with curl and
# jq. Load it from a bats file with "load test_helper".
#
#   MCP_SERVER_BIN  server binary to test, a path or a command name looked
#                   up in PATH; default the binary built by build.bats:
#                   <repo>/mcp-server-susedoc
#   MCP_DOCS        documents the started server serves, default
#                   <repo>/reference/markdown, or "system" if that directory
#                   does not exist (tests installed from a package); "system"
#                   serves the system installed document database (no -d flag)
#   MCP_IMPORT      set to 1 to export MCP_DOCS to a dump directory with
#                   -export first and serve that dump with -import, so the
#                   tests exercise the read-back of an imported corpus
#   MCP_URL         if set, no server is started and the server running at
#                   this endpoint is tested, e.g. http://localhost:8080/mcp
#   MCP_PROTOCOL    MCP protocol version, default 2025-06-18

ROOT=$(cd "$BATS_TEST_DIRNAME/.." && pwd)
MCP_SERVER_BIN=${MCP_SERVER_BIN:-$ROOT/mcp-server-susedoc}
# a bare command name like MCP_SERVER_BIN=mcp-server-susedoc is looked up in PATH
case $MCP_SERVER_BIN in
*/*) ;;
*) MCP_SERVER_BIN=$(command -v "$MCP_SERVER_BIN" || echo "$MCP_SERVER_BIN") ;;
esac
# the installed tests (testdoc package) come without reference/markdown, the
# test corpus is installed into the system document database there
if [ -z "${MCP_DOCS:-}" ]; then
	if [ -d "$ROOT/reference/markdown" ]; then
		MCP_DOCS=$ROOT/reference/markdown
	else
		MCP_DOCS=system
	fi
fi
MCP_PROTOCOL=${MCP_PROTOCOL:-2025-06-18}

# _free_port: print a free TCP port on localhost.
_free_port() {
	echo $((20000 + RANDOM % 20000))
}

# mcp_setup_file: start the server unless MCP_URL is set and run the MCP
# handshake. Call it from setup_file.
mcp_setup_file() {
	local bin
	for bin in curl jq; do
		command -v "$bin" >/dev/null || { echo "$bin is required" >&2; return 1; }
	done
	if [ -z "${MCP_URL:-}" ]; then
		if [ ! -x "$MCP_SERVER_BIN" ]; then
			echo "server binary $MCP_SERVER_BIN not found, run 'bats tests/build.bats' or set MCP_SERVER_BIN" >&2
			return 1
		fi
		local port
		port=$(_free_port)
		local -a args=(-mcp "127.0.0.1:$port")
		if [ -n "${MCP_IMPORT:-}" ]; then
			if [ "$MCP_DOCS" = system ]; then
				echo "MCP_IMPORT needs a path in MCP_DOCS, not system" >&2
				return 1
			fi
			# export the corpus to a dump and serve it back through -import,
			# so the tests run against the imported dump, not the direct read
			local dumpdir
			dumpdir=$(mktemp -d "$BATS_FILE_TMPDIR/import-dump.XXXXXX")
			if ! "$MCP_SERVER_BIN" -d "$MCP_DOCS" -export "$dumpdir" \
				>>"$BATS_FILE_TMPDIR/server.log" 2>&1; then
				echo "exporting the corpus to $dumpdir failed, log:" >&2
				cat "$BATS_FILE_TMPDIR/server.log" >&2
				return 1
			fi
			args+=(-import "$dumpdir")
		elif [ "$MCP_DOCS" = system ]; then
			:
		else
			args+=(-d "$MCP_DOCS")
		fi
		# close fd 3 so bats does not wait for the server to exit
		"$MCP_SERVER_BIN" "${args[@]}" \
			>"$BATS_FILE_TMPDIR/server.log" 2>&1 3>&- &
		export MCP_SERVER_PID=$!
		export MCP_URL="http://127.0.0.1:$port/mcp"
		local i
		for i in $(seq 50); do
			curl -s -o /dev/null "$MCP_URL" && break
			kill -0 "$MCP_SERVER_PID" 2>/dev/null || break
			sleep 0.2
		done
		if ! curl -s -o /dev/null "$MCP_URL"; then
			echo "server did not come up at $MCP_URL, log:" >&2
			cat "$BATS_FILE_TMPDIR/server.log" >&2
			return 1
		fi
	fi
	mcp_init
}

# mcp_teardown_file: stop the server started by mcp_setup_file.
mcp_teardown_file() {
	if [ -n "${MCP_SERVER_PID:-}" ]; then
		kill "$MCP_SERVER_PID" 2>/dev/null || true
		wait "$MCP_SERVER_PID" 2>/dev/null || true
	fi
}

# _post BODY: POST a JSON-RPC message, print the JSON payload of the response.
# The server answers either with plain JSON or a text/event-stream whose data:
# lines carry the JSON.
_post() {
	local headers=(-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream'
		-H "MCP-Protocol-Version: $MCP_PROTOCOL")
	[ -n "${MCP_SESSION:-}" ] && headers+=(-H "Mcp-Session-Id: $MCP_SESSION")
	local out
	out=$(curl -sS --max-time 60 "${headers[@]}" -d "$1" "$MCP_URL") || return 1
	if grep -q '^data: ' <<<"$out"; then
		sed -n 's/^data: //p' <<<"$out"
	else
		printf '%s\n' "$out"
	fi
}

# mcp_init: run the initialize handshake and export the session id.
mcp_init() {
	local body hdrs
	body=$(jq -nc --arg v "$MCP_PROTOCOL" '{jsonrpc:"2.0",id:0,method:"initialize",
		params:{protocolVersion:$v,capabilities:{},clientInfo:{name:"susedoc-tests",version:"0"}}}')
	hdrs=$(curl -sS --max-time 60 -o /dev/null -D - \
		-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
		-d "$body" "$MCP_URL") || { echo "cannot reach $MCP_URL" >&2; return 1; }
	MCP_SESSION=$(grep -i '^mcp-session-id:' <<<"$hdrs" | cut -d' ' -f2 | tr -d '\r')
	if [ -z "$MCP_SESSION" ]; then
		echo "no Mcp-Session-Id in the initialize response from $MCP_URL" >&2
		return 1
	fi
	export MCP_SESSION
	_post '{"jsonrpc":"2.0","method":"notifications/initialized"}' >/dev/null
}

# _next_id: print the next JSON-RPC request id. The counter is kept in a file
# as the requests are made from command substitutions.
_next_id() {
	local f="$BATS_FILE_TMPDIR/rpc-id" id=0
	[ -f "$f" ] && id=$(<"$f")
	id=$((id + 1))
	echo "$id" >"$f"
	echo "$id"
}

# mcp_rpc METHOD [PARAMS_JSON]: print the full JSON-RPC response.
mcp_rpc() {
	local params=${2:-'{}'}
	_post "$(jq -nc --argjson id "$(_next_id)" --arg m "$1" --argjson p "$params" \
		'{jsonrpc:"2.0",id:$id,method:$m,params:$p}')"
}

# mcp_tool NAME [ARGS_JSON]: call a tool, print the full JSON-RPC response.
mcp_tool() {
	local args=${2:-'{}'}
	mcp_rpc tools/call "$(jq -nc --arg n "$1" --argjson a "$args" '{name:$n,arguments:$a}')"
}

# mcp_read URI: read a resource, print the full JSON-RPC response.
mcp_read() {
	mcp_rpc resources/read "$(jq -nc --arg u "$1" '{uri:$u}')"
}

# check JSON JQ_FILTER: succeed if the filter yields true on JSON, otherwise
# print the filter and the JSON and fail.
check() {
	if ! jq -e "$2" >/dev/null 2>&1 <<<"$1"; then
		echo "filter: $2"
		echo "got:    $(head -c 600 <<<"$1")"
		return 1
	fi
}

# xfail DESCRIPTION JSON JQ_FILTER: like check, for a known bug. While the
# filter fails the test is skipped; once it passes the test fails so it can be
# turned into a regular check.
xfail() {
	if jq -e "$3" >/dev/null 2>&1 <<<"$2"; then
		echo "known bug seems fixed, make it a check: $1"
		return 1
	fi
	skip "known bug: $1"
}
