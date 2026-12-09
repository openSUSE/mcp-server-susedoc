#!/usr/bin/env bats
# The docs:// resources.

load test_helper

setup_file() { mcp_setup_file; }
teardown_file() { mcp_teardown_file; }

c='.result.contents[0]'

@test "docs://index lists the documents as json" {
	r=$(mcp_read docs://index)
	check "$r" "$c.mimeType == \"application/json\" and ([$c.text | fromjson | .[].id] | sort == [\"linked-reference-doc\",\"reference-doc\"])"
}

@test "docs://glossary holds the glossary" {
	r=$(mcp_read docs://glossary)
	check "$r" "$c.text | fromjson | map(.term) | index(\"Zypper\") != null"
}

@test "docs://{doc_id} is the table of contents" {
	r=$(mcp_read docs://reference-doc)
	check "$r" "$c.text | fromjson | .id == \"reference-doc\" and (.toc | length == 4)"
}

@test "docs://{doc_id}/{chapter_id} is the chapter markdown" {
	r=$(mcp_read docs://reference-doc/commands)
	check "$r" "$c.mimeType == \"text/markdown\" and ($c.text | startswith(\"## Commands\"))"
}

@test "chapter resource matches read_document" {
	r=$(mcp_read docs://reference-doc/commands)
	tool=$(mcp_tool read_document '{"doc_id":"reference-doc","chapter_id":"commands"}')
	check "$(jq -n --argjson a "$r" --argjson b "$tool" '{a:$a.result.contents[0].text, b:$b.result.structuredContent.chapter.markdown}')" \
		'(.b | rtrimstr("\n")) as $b | .a | startswith($b)'
}

@test "a #section_id uri returns the whole chapter" {
	r=$(mcp_read 'docs://reference-doc/front-matter#json-header-example')
	check "$r" "$c.text | startswith(\"## Front matter\")"
}

@test "chapter resource lists references as docs:// links" {
	r=$(mcp_read docs://linked-reference-doc/links-to-other-documents)
	check "$r" "$c.text | test(\"## References\") and test(\"docs://reference-doc/commands\")"
}

@test "unknown document resource is not found" {
	r=$(mcp_read docs://no-such-doc)
	check "$r" '.error.code == -32602 or .error.code == -32002'
}
