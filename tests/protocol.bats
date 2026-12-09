#!/usr/bin/env bats
# MCP handshake and the advertised tools and resources.

load test_helper

setup_file() { mcp_setup_file; }
teardown_file() { mcp_teardown_file; }

@test "ping answers" {
	r=$(mcp_rpc ping)
	check "$r" '.result == {}'
}

@test "all six tools are listed" {
	r=$(mcp_rpc tools/list)
	check "$r" '[.result.tools[].name] | sort == ["define_term","find_command","list_documents","list_glossary","read_document","search_docs"]'
}

@test "every tool has a description and input schema" {
	r=$(mcp_rpc tools/list)
	check "$r" 'all(.result.tools[]; (.description | length > 0) and .inputSchema.type == "object")'
}

@test "search_docs requires a query" {
	r=$(mcp_rpc tools/list)
	check "$r" '.result.tools[] | select(.name == "search_docs") | .inputSchema.required | index("query") != null'
}

@test "read_document requires a doc_id" {
	r=$(mcp_rpc tools/list)
	check "$r" '.result.tools[] | select(.name == "read_document") | .inputSchema.required | index("doc_id") != null'
}

@test "index and glossary resources are listed" {
	r=$(mcp_rpc resources/list)
	check "$r" '[.result.resources[].uri] | sort == ["docs://glossary","docs://index"]'
}

@test "document and chapter resource templates are listed" {
	r=$(mcp_rpc resources/templates/list)
	check "$r" '[.result.resourceTemplates[].uriTemplate] | sort == ["docs://{doc_id}","docs://{doc_id}/{chapter_id}{#section_id}"]'
}

@test "unknown method is refused with 400 Bad Request" {
	code=$(curl -s -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' \
		-H 'Accept: application/json, text/event-stream' -H "Mcp-Session-Id: $MCP_SESSION" \
		-d '{"jsonrpc":"2.0","id":99,"method":"no/such/method"}' "$MCP_URL")
	[ "$code" -eq 400 ]
}
