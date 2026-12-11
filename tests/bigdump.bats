#!/usr/bin/env bats
# A big dump that takes seconds to read, so the server is not ready right
# away: MCP_BIG_DOCS documents (default 2000, about 160 MB), copies of
# reference-doc with every chapter repeated ten times, generated once for
# this file.
#
# Unlike loading.bats, where the load is held back by a named pipe, these
# tests race against a real load. Checks that need the load to still be
# running are skipped if it was already done; raise MCP_BIG_DOCS on a fast
# machine then.

load test_helper
load loading_helper

setup_file() {
	loading_setup_file
	export CORPUS=$BATS_FILE_TMPDIR/corpus
	export BIG=$BATS_FILE_TMPDIR/big
	export_corpus "$CORPUS"
	make_big_dump "$CORPUS/reference-doc.json" "$BIG" "$MCP_BIG_DOCS"
	[ "$(find "$BIG" -name '*.json' | wc -l)" -eq "$MCP_BIG_DOCS" ]
}

setup() {
	skip_with_url
}

teardown() {
	stdio_stop
	http_stop
}

ndocs='.result.structuredContent.documents | length'

# poll_tool NAME ARGS TIMEOUT: call the tool, as a client does that was told
# to try again later, until it is not an error any more; print the response.
poll_tool() {
	local i r
	for ((i = 0; i < $3 * 2; i++)); do
		r=$(stdio_tool "$1" "$2" 30) || return 1
		if jq -e '.result.isError != true' >/dev/null <<<"$r"; then
			printf '%s\n' "$r"
			return 0
		fi
		sleep 0.5
	done
	echo "still failing after $3s: $r" >&2
	return 1
}

@test "initialize and tools/list answer before the big dump is read" {
	stdio_start -import "$BIG" -loadwait 10ms
	r=$(stdio_init 5)
	check "$r" '.result.serverInfo.name == "mcp-server-susedoc"'
	r=$(stdio_rpc tools/list '{}' 5)
	check "$r" '.result.tools | length == 6'
	r=$(stdio_tool list_documents '{}' 5)
	if jq -e '.result.isError != true' >/dev/null <<<"$r"; then
		skip "the dump was read before the first call, raise MCP_BIG_DOCS"
	fi
	check "$r" '.result.content[0].text | test("still loading after 10ms, try again later")'
}

@test "a client trying again later gets the whole big dump" {
	stdio_start -import "$BIG" -loadwait 100ms
	stdio_init >/dev/null
	r=$(poll_tool list_documents '{}' 300)
	check "$r" "$ndocs == $MCP_BIG_DOCS"
	r=$(stdio_tool list_documents '{"product":"big product"}')
	check "$r" "$ndocs == $MCP_BIG_DOCS"
}

@test "a call waiting without limit is answered once the big dump is read" {
	stdio_start -import "$BIG" -loadwait 0
	stdio_init >/dev/null
	id=$(stdio_tool_request search_docs '{"query":"systemctl","limit":5}' big-load)
	r=$(stdio_wait "$id" 300)
	check "$r" '.result.structuredContent.hits | length == 5 and all(.[]; .doc_id | startswith("big-doc-"))'
	# progress notifications, if the load took longer than their interval
	p=$(stdio_notifications notifications/progress | jq -s .)
	check "$p" 'all(.[]; .params.progressToken == "big-load")'
}

@test "the schemas list the products once the big dump is read" {
	stdio_start -import "$BIG"
	stdio_init >/dev/null
	wait_for 300 eval '[ -n "$(stdio_notifications notifications/tools/list_changed)" ]'
	r=$(stdio_rpc tools/list)
	check "$r" '.result.tools[] | select(.name == "list_documents") | .inputSchema.properties.product.enum | index("big product") != null'
}

@test "reading and searching the big dump" {
	stdio_start -import "$BIG" -loadwait 0
	stdio_init >/dev/null
	r=$(stdio_tool read_document "{\"doc_id\":\"big-doc-$MCP_BIG_DOCS\"}" 300)
	check "$r" '.result.structuredContent.toc | length == 40'
	r=$(stdio_tool read_document '{"doc_id":"big-doc-1","chapter_id":"commands-9"}')
	check "$r" '.result.structuredContent.chapter.markdown | startswith("## Commands")'
	r=$(stdio_tool find_command '{"pattern":"systemctl enable"}')
	check "$r" ".result.structuredContent.commands | length == $MCP_BIG_DOCS * 10"
	r=$(stdio_tool search_docs '{"query":"xyzzyplugh"}')
	check "$r" '.result.structuredContent.hits == []'
}

@test "-loadtimeout shorter than reading the big dump fails the calls" {
	stdio_start -import "$BIG" -loadtimeout 100ms
	stdio_init >/dev/null
	r=$(stdio_tool list_documents '{}' 10)
	check "$r" '.result.isError == true and (.result.content[0].text | test("timed out after 100ms"))'
	r=$(stdio_rpc ping '{}' 5)
	check "$r" '.result == {}'
}

@test "http: not reachable until the big dump is read" {
	http_start -import "$BIG"
	sleep 0.2
	if http_listening; then
		skip "the dump was read within 0.2s, raise MCP_BIG_DOCS"
	fi
	http_running
	wait_for 300 http_listening
	mcp_init
	r=$(mcp_tool list_documents)
	check "$r" "$ndocs == $MCP_BIG_DOCS"
}

@test "http: -loadtimeout shorter than reading the big dump exits with an error" {
	http_start -import "$BIG" -loadtimeout 100ms
	http_wait_exit 60
	[ "$HTTP_STATUS" -ne 0 ]
	grep -q 'error reading input' "$HTTP_LOG"
}
