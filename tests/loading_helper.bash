# Helpers for the tests of how the server starts up: with an empty document
# database, with a big dump that takes a while to read and with a load that is
# held back on purpose. Load it after test_helper:
#
#   load test_helper
#   load loading_helper
#
# These tests start their own servers, as they need control over what the
# server reads, so MCP_URL is not honoured (the tests are skipped).
#
# Only the stdio server (the default mode, no -mcp address) loads the corpus
# in the background and answers initialize and tools/list right away; the
# helpers below talk to it over a named pipe. The http server (-mcp addr)
# loads the corpus before it listens.
#
#   MCP_BIG_DOCS    number of documents in the big dump, default 2000 (about
#                   160 MB, a few seconds to read)

MCP_BIG_DOCS=${MCP_BIG_DOCS:-2000}

# loading_setup_file: check the requirements. Call it from setup_file.
loading_setup_file() {
	local bin
	for bin in curl jq mkfifo timeout; do
		command -v "$bin" >/dev/null || { echo "$bin is required" >&2; return 1; }
	done
	if [ ! -x "$MCP_SERVER_BIN" ]; then
		echo "server binary $MCP_SERVER_BIN not found, run 'bats tests/build.bats' or set MCP_SERVER_BIN" >&2
		return 1
	fi
}

# skip_with_url: skip the test if MCP_URL is set, the server cannot be
# controlled then.
skip_with_url() {
	[ -z "${MCP_URL_GIVEN:-}" ] || skip "starts its own servers, MCP_URL is not used"
}
MCP_URL_GIVEN=${MCP_URL:-}

# export_corpus DIR: export the test corpus (MCP_DOCS) to DIR as dump files.
export_corpus() {
	local -a args=(-export "$1")
	[ "$MCP_DOCS" = system ] || args=(-d "$MCP_DOCS" "${args[@]}")
	"$MCP_SERVER_BIN" "${args[@]}" >"$BATS_FILE_TMPDIR/export.log" 2>&1 || {
		echo "exporting the corpus failed:" >&2
		cat "$BATS_FILE_TMPDIR/export.log" >&2
		return 1
	}
	[ -f "$1/reference-doc.json" ] || { echo "no reference-doc.json in the export $1" >&2; return 1; }
}

# make_big_dump TEMPLATE DIR N: write N documents to DIR, copies of the dump
# file TEMPLATE with ids big-doc-1 .. big-doc-N and every chapter repeated ten
# times, so that the dump takes a while to read.
make_big_dump() {
	mkdir -p "$2"
	# jq -c escapes tabs in strings, so the tab separates the file name
	jq -rc --argjson n "$3" '. as $t | range(1; $n + 1) as $i
		| ("big-doc-\($i)") as $id
		| $t | .document.id = $id | .document.title = "Big document \($i)"
		| .document.product = {name: "big product", versions: ["1.0"]}
		| .document.chapters |= [range(10) as $k | .[] | .id = "\(.id)-\($k)"]
		| "\($id)\t\(tojson)"' "$1" |
		awk -F'\t' -v dir="$2" '{ f = dir "/" $1 ".json"; print $2 > f; close(f) }'
}

# make_gated_dump CORPUS DIR: copy the dump CORPUS to DIR and add the named
# pipe DIR/zz-gate.json. The server reading DIR blocks on the pipe, so the
# corpus stays loading until open_gate writes a document into it.
make_gated_dump() {
	mkdir -p "$2"
	cp "$1"/*.json "$2"/
	mkfifo "$2/zz-gate.json"
}

# open_gate DIR: write the document gate-doc (a copy of reference-doc with
# the product "gate product") into the pipe of make_gated_dump, which lets the
# server finish loading.
open_gate() {
	jq -c '.document.id = "gate-doc" | .document.title = "Gate document"
		| .document.product = {name: "gate product", versions: ["9.9"]}' \
		"$1/reference-doc.json" >"$BATS_TEST_TMPDIR/gate-doc.json"
	timeout 30 bash -c 'cat "$1" >"$2"' _ "$BATS_TEST_TMPDIR/gate-doc.json" "$1/zz-gate.json" || {
		echo "the server did not open the gate $1/zz-gate.json" >&2
		return 1
	}
}

# wait_for TIMEOUT COMMAND...: run COMMAND every 0.1s until it succeeds, fail
# after TIMEOUT seconds.
wait_for() {
	local timeout=$1 i
	shift
	for ((i = 0; i < timeout * 10; i++)); do
		"$@" && return 0
		sleep 0.1
	done
	return 1
}

# --- stdio server ---------------------------------------------------------

# stdio_start ARGS...: start the server with ARGS on stdin/stdout. Requests
# are written to a named pipe, which a sleeping process keeps open so that
# the server does not see the end of its input between two requests; the
# responses go to $STDIO_DIR/out, stderr to $STDIO_DIR/err.
stdio_start() {
	STDIO_DIR=$(mktemp -d "$BATS_TEST_TMPDIR/stdio.XXXXXX")
	mkfifo "$STDIO_DIR/in"
	echo 0 >"$STDIO_DIR/id"
	# close fd 3 so bats does not wait for these processes
	sleep 100000 >"$STDIO_DIR/in" 3>&- &
	STDIO_HOLDER=$!
	"$MCP_SERVER_BIN" "$@" <"$STDIO_DIR/in" >"$STDIO_DIR/out" 2>"$STDIO_DIR/err" 3>&- &
	STDIO_PID=$!
}

# stdio_close: close the input of the server, as a client going away does.
stdio_close() {
	if [ -n "${STDIO_HOLDER:-}" ]; then
		kill "$STDIO_HOLDER" 2>/dev/null || true
		wait "$STDIO_HOLDER" 2>/dev/null || true
		STDIO_HOLDER=
	fi
}

# stdio_stop: stop the server of stdio_start. Call it from teardown.
stdio_stop() {
	stdio_close
	if [ -n "${STDIO_PID:-}" ]; then
		kill "$STDIO_PID" 2>/dev/null || true
		wait "$STDIO_PID" 2>/dev/null || true
		STDIO_PID=
	fi
}

# stdio_running: succeed while the server is running.
stdio_running() {
	kill -0 "$STDIO_PID" 2>/dev/null
}

# stdio_send JSON: write one message to the server.
stdio_send() {
	printf '%s\n' "$1" >"$STDIO_DIR/in"
}

# stdio_request METHOD [PARAMS_JSON]: send a request without waiting for the
# response, print its id for stdio_wait.
stdio_request() {
	local id
	id=$(($(<"$STDIO_DIR/id") + 1))
	echo "$id" >"$STDIO_DIR/id"
	stdio_send "$(jq -nc --argjson id "$id" --arg m "$1" --argjson p "${2:-"{}"}" \
		'{jsonrpc:"2.0",id:$id,method:$m,params:$p}')"
	echo "$id"
}

# stdio_response ID: print the response to request ID if there is one yet,
# fail otherwise. A response still being written is not complete json and is
# not found yet.
stdio_response() {
	local r
	r=$(jq -c --argjson id "$1" 'select(.id == $id and (has("result") or has("error")))' \
		"$STDIO_DIR/out" 2>/dev/null | head -n 1)
	[ -n "$r" ] && printf '%s\n' "$r"
}

# stdio_wait ID [TIMEOUT]: wait up to TIMEOUT seconds (default 30) for the
# response to request ID and print it.
stdio_wait() {
	local timeout=${2:-30} i
	for ((i = 0; i < timeout * 10; i++)); do
		stdio_response "$1" && return 0
		stdio_running || break
		sleep 0.1
	done
	stdio_response "$1" && return 0
	echo "no response to request $1 within ${timeout}s, server stderr:" >&2
	cat "$STDIO_DIR/err" >&2
	return 1
}

# stdio_rpc METHOD [PARAMS_JSON] [TIMEOUT]: send a request, print the response.
stdio_rpc() {
	local id
	id=$(stdio_request "$1" "${2:-"{}"}") || return 1
	stdio_wait "$id" "${3:-30}"
}

# stdio_tool NAME [ARGS_JSON] [TIMEOUT]: call a tool, print the response.
stdio_tool() {
	stdio_rpc tools/call "$(jq -nc --arg n "$1" --argjson a "${2:-"{}"}" '{name:$n,arguments:$a}')" "${3:-30}"
}

# stdio_tool_request NAME [ARGS_JSON] [PROGRESS_TOKEN]: call a tool without
# waiting, print the request id. With PROGRESS_TOKEN the server is asked for
# progress notifications.
stdio_tool_request() {
	stdio_request tools/call "$(jq -nc --arg n "$1" --argjson a "${2:-"{}"}" --arg t "${3:-}" \
		'{name:$n,arguments:$a} + (if $t == "" then {} else {_meta:{progressToken:$t}} end)')"
}

# stdio_read URI [TIMEOUT]: read a resource, print the response.
stdio_read() {
	stdio_rpc resources/read "$(jq -nc --arg u "$1" '{uri:$u}')" "${2:-30}"
}

# stdio_notifications METHOD: print the notifications METHOD the server sent.
stdio_notifications() {
	jq -c --arg m "$1" 'select(.method == $m and (has("id") | not))' "$STDIO_DIR/out" 2>/dev/null
}

# stdio_init [TIMEOUT]: run the initialize handshake and print the response
# to initialize. The server has to answer within TIMEOUT seconds (default 5),
# whatever state the corpus is in.
stdio_init() {
	local r
	stdio_send "$(jq -nc --arg v "$MCP_PROTOCOL" '{jsonrpc:"2.0",id:0,method:"initialize",
		params:{protocolVersion:$v,capabilities:{},clientInfo:{name:"susedoc-tests",version:"0"}}}')"
	r=$(stdio_wait 0 "${1:-5}") || return 1
	stdio_send '{"jsonrpc":"2.0","method":"notifications/initialized"}'
	printf '%s\n' "$r"
}

# --- http server ----------------------------------------------------------

# http_start ARGS...: start the server with -mcp on a free port and ARGS,
# without waiting for it to listen. Sets MCP_URL, HTTP_PID and HTTP_LOG.
http_start() {
	local port
	port=$(_free_port)
	HTTP_LOG=$BATS_TEST_TMPDIR/http-server.log
	"$MCP_SERVER_BIN" -mcp "127.0.0.1:$port" "$@" >"$HTTP_LOG" 2>&1 3>&- &
	HTTP_PID=$!
	export MCP_URL="http://127.0.0.1:$port/mcp"
	MCP_SESSION=
}

# http_listening: succeed if the server answers at MCP_URL.
http_listening() {
	curl -s -o /dev/null --max-time 2 "$MCP_URL"
}

# http_running: succeed while the server of http_start is running.
http_running() {
	kill -0 "$HTTP_PID" 2>/dev/null
}

# http_stop: stop the server of http_start. Call it from teardown.
http_stop() {
	if [ -n "${HTTP_PID:-}" ]; then
		kill "$HTTP_PID" 2>/dev/null || true
		wait "$HTTP_PID" 2>/dev/null || true
		HTTP_PID=
	fi
}

# http_wait_exit TIMEOUT: wait up to TIMEOUT seconds for the server of
# http_start to exit, set HTTP_STATUS to its exit status. Fails if it is still
# running.
http_wait_exit() {
	wait_for "$1" eval '! http_running' || return 1
	HTTP_STATUS=0
	wait "$HTTP_PID" || HTTP_STATUS=$?
	HTTP_PID=
}
