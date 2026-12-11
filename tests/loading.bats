#!/usr/bin/env bats
# A server whose corpus is still loading. The corpus is read from a dump
# directory with a named pipe in it, so loading blocks until the test writes
# the last document into the pipe ("opens the gate"). This makes "still
# loading" a state the tests control, not a race against the clock.
#
# The stdio server answers initialize, ping and the lists right away, and tool
# calls and resource reads wait for the corpus. The http server (-mcp addr)
# only starts listening once the corpus is loaded.

load test_helper
load loading_helper

setup_file() {
	loading_setup_file
	export CORPUS=$BATS_FILE_TMPDIR/corpus
	export_corpus "$CORPUS"
}

setup() {
	skip_with_url
	GATED=$BATS_TEST_TMPDIR/gated
	make_gated_dump "$CORPUS" "$GATED"
}

teardown() {
	stdio_stop
	http_stop
}

docs='[.result.structuredContent.documents[].id]'

@test "initialize answers while the corpus is still loading" {
	stdio_start -import "$GATED"
	r=$(stdio_init)
	check "$r" '.result.serverInfo.name == "mcp-server-susedoc" and .result.capabilities.tools.listChanged == true'
}

@test "ping answers while loading" {
	stdio_start -import "$GATED"
	stdio_init >/dev/null
	r=$(stdio_rpc ping '{}' 5)
	check "$r" '.result == {}'
}

@test "all six tools are listed while loading, without product enums" {
	stdio_start -import "$GATED"
	stdio_init >/dev/null
	r=$(stdio_rpc tools/list '{}' 5)
	check "$r" '[.result.tools[].name] | sort == ["define_term","find_command","list_documents","list_glossary","read_document","search_docs"]'
	check "$r" '.result.tools[] | select(.name == "list_documents") | .inputSchema.properties.product.enum == null'
}

@test "resources and templates are listed while loading" {
	stdio_start -import "$GATED"
	stdio_init >/dev/null
	r=$(stdio_rpc resources/list '{}' 5)
	check "$r" '[.result.resources[].uri] | sort == ["docs://glossary","docs://index"]'
	r=$(stdio_rpc resources/templates/list '{}' 5)
	check "$r" '.result.resourceTemplates | length == 2'
}

@test "a tool call waits for the corpus and is answered once it is loaded" {
	stdio_start -import "$GATED"
	stdio_init >/dev/null
	id=$(stdio_tool_request list_documents)
	sleep 1
	run stdio_response "$id"
	[ "$status" -ne 0 ] # still loading, no answer yet
	open_gate "$GATED"
	r=$(stdio_wait "$id")
	check "$r" "$docs | sort == [\"gate-doc\",\"linked-reference-doc\",\"reference-doc\"]"
}

@test "a resource read waits for the corpus" {
	stdio_start -import "$GATED"
	stdio_init >/dev/null
	id=$(stdio_request resources/read '{"uri":"docs://index"}')
	sleep 1
	run stdio_response "$id"
	[ "$status" -ne 0 ]
	open_gate "$GATED"
	r=$(stdio_wait "$id")
	check "$r" '.result.contents[0].text | fromjson | map(.id) | index("gate-doc") != null'
}

@test "every request waiting for the corpus is answered" {
	stdio_start -import "$GATED"
	stdio_init >/dev/null
	s=$(stdio_tool_request search_docs '{"query":"systemctl"}')
	f=$(stdio_tool_request find_command '{"pattern":"zypper"}')
	d=$(stdio_tool_request define_term '{"term":"Zypper"}')
	g=$(stdio_tool_request list_glossary)
	c=$(stdio_tool_request read_document '{"doc_id":"gate-doc","chapter_id":"commands"}')
	t=$(stdio_request resources/read '{"uri":"docs://gate-doc"}')
	open_gate "$GATED"
	check "$(stdio_wait "$s")" '[.result.structuredContent.hits[].doc_id] | index("gate-doc") != null'
	check "$(stdio_wait "$f")" '[.result.structuredContent.commands[].doc_id] | index("gate-doc") != null'
	check "$(stdio_wait "$d")" '.result.structuredContent.entries[0].term == "Zypper"'
	check "$(stdio_wait "$g")" '.result.structuredContent.entries | length > 0'
	check "$(stdio_wait "$c")" '.result.structuredContent.chapter.markdown | startswith("## Commands")'
	check "$(stdio_wait "$t")" '.result.contents[0].text | fromjson | .id == "gate-doc"'
}

@test "progress notifications are sent while a request waits" {
	stdio_start -import "$GATED"
	stdio_init >/dev/null
	id=$(stdio_tool_request list_documents '{}' load-progress)
	sleep 2.5
	open_gate "$GATED"
	stdio_wait "$id" >/dev/null
	p=$(stdio_notifications notifications/progress | jq -s .)
	check "$p" 'length >= 2 and all(.[]; .params.progressToken == "load-progress")'
	check "$p" '[.[].params.progress] as $v | $v == ($v | sort) and ($v | unique | length) == ($v | length)'
	check "$p" '.[0].params.message | test("loading")'
}

@test "no progress notifications without a progress token" {
	stdio_start -import "$GATED"
	stdio_init >/dev/null
	id=$(stdio_tool_request list_documents)
	sleep 1.5
	open_gate "$GATED"
	stdio_wait "$id" >/dev/null
	[ -z "$(stdio_notifications notifications/progress)" ]
}

@test "tools/list_changed is sent once loaded and the schemas list the products" {
	stdio_start -import "$GATED"
	stdio_init >/dev/null
	open_gate "$GATED"
	wait_for 30 eval '[ -n "$(stdio_notifications notifications/tools/list_changed)" ]'
	r=$(stdio_rpc tools/list)
	check "$r" '.result.tools[] | select(.name == "list_documents") | .inputSchema.properties.product.enum | index("gate product") != null'
	check "$r" '.result.tools[] | select(.name == "search_docs") | .inputSchema.properties.version.enum | index("9.9") != null'
}

@test "-loadwait: a call gives up asking to try again, the load goes on" {
	stdio_start -import "$GATED" -loadwait 1s
	stdio_init >/dev/null
	r=$(stdio_tool list_documents '{}' 10)
	check "$r" '.result.isError == true and (.result.content[0].text | test("still loading after 1s, try again later"))'
	open_gate "$GATED"
	r=$(stdio_tool list_documents '{}' 10)
	check "$r" "(.result.isError // false) == false and ($docs | index(\"gate-doc\") != null)"
}

@test "-loadwait: a resource read gives up with a json-rpc error" {
	stdio_start -import "$GATED" -loadwait 1s
	stdio_init >/dev/null
	r=$(stdio_read docs://index 10)
	check "$r" '.error.message | test("still loading")'
}

@test "-loadtimeout: calls fail once the load is given up, the server keeps running" {
	stdio_start -import "$GATED" -loadtimeout 2s
	stdio_init >/dev/null
	r=$(stdio_tool list_documents '{}' 10)
	check "$r" '.result.isError == true and (.result.content[0].text | test("timed out after 2s"))'
	r=$(stdio_read docs://glossary 10)
	check "$r" '.error.message | test("timed out after 2s")'
	r=$(stdio_rpc ping '{}' 5)
	check "$r" '.result == {}'
	grep -q 'error reading input: .*timed out after 2s' "$STDIO_DIR/err"
}

@test "-loadtimeout: opening the gate too late does not bring the corpus back" {
	stdio_start -import "$GATED" -loadtimeout 1s
	stdio_init >/dev/null
	r=$(stdio_tool list_documents '{}' 10)
	check "$r" '.result.isError == true'
	open_gate "$GATED"
	sleep 0.5
	r=$(stdio_tool list_documents '{}' 10)
	check "$r" '.result.isError == true and (.result.content[0].text | test("timed out"))'
}

@test "the server exits when the client goes away while loading" {
	stdio_start -import "$GATED"
	stdio_init >/dev/null
	stdio_tool_request list_documents >/dev/null
	stdio_close
	wait_for 10 eval '! stdio_running'
}

@test "http: the server does not listen before the corpus is loaded" {
	http_start -import "$GATED"
	sleep 1
	http_running
	run http_listening
	[ "$status" -ne 0 ]
	open_gate "$GATED"
	wait_for 30 http_listening
	mcp_init
	r=$(mcp_tool list_documents)
	check "$r" "$docs | index(\"gate-doc\") != null"
}

@test "http: -loadtimeout stops a load stuck on a read" {
	http_start -import "$GATED" -loadtimeout 1s
	if ! http_wait_exit 5; then
		# the import waits for every file it started to read, a read that
		# never returns keeps the server from ever giving up
		skip "known bug: -mcp with -loadtimeout hangs on a blocked read"
	fi
	echo "known bug seems fixed, make it a check: -loadtimeout hangs on a blocked read"
	[ "$HTTP_STATUS" -ne 0 ]
	grep -q 'error reading input' "$HTTP_LOG"
	false
}
