#!/usr/bin/env bats
# A server without usable documents: an empty dump directory, an empty source
# directory, a missing path or dump files that cannot be read.
#
# The stdio server still answers the handshake and the lists, and reports the
# failed load with every tool call (isError) and resource read (json-rpc
# error) instead of hanging or exiting. The http server (-mcp addr) and
# -export exit with an error.

load test_helper
load loading_helper

setup_file() {
	loading_setup_file
	export CORPUS=$BATS_FILE_TMPDIR/corpus
	export_corpus "$CORPUS"
}

setup() {
	skip_with_url
	EMPTY=$BATS_TEST_TMPDIR/empty
	mkdir -p "$EMPTY"
}

teardown() {
	stdio_stop
	http_stop
}

tool_error() { # JQ filter: the response is a tool error whose text matches $1
	echo ".result.isError == true and (.result.content[0].text | test(\"$1\"))"
}

@test "empty dump directory: initialize, ping and the lists answer" {
	stdio_start -import "$EMPTY"
	r=$(stdio_init)
	check "$r" '.result.serverInfo.name == "mcp-server-susedoc"'
	r=$(stdio_rpc ping '{}' 5)
	check "$r" '.result == {}'
	r=$(stdio_rpc tools/list '{}' 5)
	check "$r" '.result.tools | length == 6'
	r=$(stdio_rpc resources/list '{}' 5)
	check "$r" '.result.resources | length == 2'
}

@test "empty dump directory: every tool reports that there are no documents" {
	stdio_start -import "$EMPTY"
	stdio_init >/dev/null
	for call in 'list_documents {}' 'read_document {"doc_id":"reference-doc"}' \
		'search_docs {"query":"zypper"}' 'find_command {"pattern":"zypper"}' \
		'define_term {"term":"zypper"}' 'list_glossary {}'; do
		r=$(stdio_tool ${call%% *} "${call#* }" 10)
		check "$r" "$(tool_error "loading documentation corpus: no documents in")"
	done
}

@test "empty dump directory: resource reads fail with a json-rpc error" {
	stdio_start -import "$EMPTY"
	stdio_init >/dev/null
	for uri in docs://index docs://glossary docs://reference-doc docs://reference-doc/commands; do
		r=$(stdio_read "$uri" 10)
		check "$r" '.error.code == -32603 and (.error.message | test("no documents in"))'
	done
}

@test "empty dump directory: the server keeps running and logs the error" {
	stdio_start -import "$EMPTY"
	stdio_init >/dev/null
	stdio_tool list_documents '{}' 10 >/dev/null
	stdio_running
	r=$(stdio_rpc ping '{}' 5)
	check "$r" '.result == {}'
	grep -q 'error reading input: .*no documents in' "$STDIO_DIR/err"
}

@test "empty dump directory: -loadwait 0 does not wait for a failed load" {
	stdio_start -import "$EMPTY" -loadwait 0
	stdio_init >/dev/null
	r=$(stdio_tool search_docs '{"query":"zypper"}' 5)
	check "$r" "$(tool_error "no documents in")"
}

@test "empty dump directory: no tools/list_changed, the schemas stay without enums" {
	stdio_start -import "$EMPTY"
	stdio_init >/dev/null
	stdio_tool list_documents '{}' 10 >/dev/null
	r=$(stdio_rpc tools/list)
	check "$r" '.result.tools[] | select(.name == "list_documents") | .inputSchema.properties.product.enum == null'
	[ -z "$(stdio_notifications notifications/tools/list_changed)" ]
}

@test "empty source directory: no usable documents found" {
	stdio_start -d "$EMPTY"
	stdio_init >/dev/null
	r=$(stdio_tool list_documents '{}' 10)
	check "$r" "$(tool_error "no usable documents found")"
}

@test "missing dump path: no documents" {
	stdio_start -import "$EMPTY/does-not-exist"
	stdio_init >/dev/null
	r=$(stdio_tool list_documents '{}' 10)
	check "$r" "$(tool_error "no documents in")"
}

@test "only broken dump files: no documents" {
	echo '{"version":' >"$EMPTY/truncated.json"
	: >"$EMPTY/zero-bytes.json"
	jq -c '.version = 9999' "$CORPUS/reference-doc.json" >"$EMPTY/future-version.json"
	stdio_start -import "$EMPTY"
	stdio_init >/dev/null
	r=$(stdio_tool list_documents '{}' 10)
	check "$r" "$(tool_error "no documents in")"
}

@test "broken dump files next to good ones are skipped" {
	echo '{"version":' >"$EMPTY/aa-truncated.json"
	: >"$EMPTY/bb-zero-bytes.json"
	cp "$CORPUS/reference-doc.json" "$EMPTY/"
	stdio_start -import "$EMPTY"
	stdio_init >/dev/null
	r=$(stdio_tool list_documents '{}' 10)
	check "$r" '[.result.structuredContent.documents[].id] == ["reference-doc"]'
	r=$(stdio_tool search_docs '{"query":"systemctl"}')
	check "$r" '.result.structuredContent.hits[0].doc_id == "reference-doc"'
}

@test "a single document without chapters gives empty results, not errors" {
	jq -c '.document.id = "no-chapters" | .document.chapters = [] | del(.glossary)' \
		"$CORPUS/reference-doc.json" >"$EMPTY/no-chapters.json"
	stdio_start -import "$EMPTY"
	stdio_init >/dev/null
	r=$(stdio_tool list_documents)
	check "$r" '.result.structuredContent.documents | map([.id, .chapters]) == [["no-chapters",0]]'
	r=$(stdio_tool read_document '{"doc_id":"no-chapters"}')
	check "$r" '(.result.isError // false) == false and (.result.structuredContent.toc // []) == []'
	r=$(stdio_tool read_document '{"doc_id":"no-chapters","chapter_id":"commands"}')
	check "$r" '.result.isError == true'
	r=$(stdio_tool search_docs '{"query":"systemctl"}')
	check "$r" '.result.structuredContent.hits == []'
	r=$(stdio_tool find_command '{"pattern":"zypper"}')
	check "$r" '.result.structuredContent.commands == []'
	r=$(stdio_tool define_term '{"term":"zypper"}')
	check "$r" '.result.structuredContent.entries == []'
	r=$(stdio_tool list_glossary)
	check "$r" '.result.structuredContent.entries == []'
	r=$(stdio_read docs://glossary)
	check "$r" '.result.contents[0].text | fromjson | length == 0'
}

@test "an empty markdown file is an empty document" {
	: >"$EMPTY/empty.md"
	stdio_start -d "$EMPTY"
	stdio_init >/dev/null
	r=$(stdio_tool list_documents)
	check "$r" '.result.structuredContent.documents | map([.id, .chapters]) == [["empty",0]]'
	r=$(stdio_tool search_docs '{"query":"anything"}')
	check "$r" '.result.structuredContent.hits == []'
}

@test "http: empty source directory, the server exits with an error" {
	http_start -d "$EMPTY"
	http_wait_exit 10
	[ "$HTTP_STATUS" -ne 0 ]
	grep -q 'error reading input: no usable documents found' "$HTTP_LOG"
	run http_listening
	[ "$status" -ne 0 ]
}

@test "http: empty dump directory, the server exits with an error" {
	http_start -import "$EMPTY"
	http_wait_exit 10
	[ "$HTTP_STATUS" -ne 0 ]
	grep -q 'error reading input: no documents in' "$HTTP_LOG"
}

@test "-export of an empty directory fails and writes nothing" {
	run "$MCP_SERVER_BIN" -d "$EMPTY" -export "$BATS_TEST_TMPDIR/out"
	[ "$status" -ne 0 ]
	[[ $output == *"no usable documents found"* ]]
	[ -z "$(ls -A "$BATS_TEST_TMPDIR/out" 2>/dev/null)" ]
}
