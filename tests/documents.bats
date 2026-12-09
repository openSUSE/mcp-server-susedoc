#!/usr/bin/env bats
# Listing documents and reading their table of contents, chapters and
# sections, with the reference corpus of reference/markdown.

load test_helper

setup_file() { mcp_setup_file; }
teardown_file() { mcp_teardown_file; }

c='.result.structuredContent.chapter'

@test "list_documents is not an error" {
  r=$(mcp_tool list_documents)
  check "$r" '.result.isError != true'
}

@test "both reference documents are listed" {
  r=$(mcp_tool list_documents)
  check "$r" '[.result.structuredContent.documents[].id] | sort == ["linked-reference-doc","reference-doc"]'
}

@test "reference-doc has title, distro and product" {
  r=$(mcp_tool list_documents)
  check "$r" '.result.structuredContent.documents[] | select(.id == "reference-doc")
		| .title == "Reference Guide" and .distro.name == "example distro" and .distro.versions == ["23.3"]
		  and .product.name == "example product" and .product.versions == ["1.0","1.1"]'
}

@test "id from the front matter wins over the directory name" {
  r=$(mcp_tool list_documents)
  check "$r" '[.result.structuredContent.documents[].id] | index("linked") == null'
}

@test "text content mirrors the structured content" {
  r=$(mcp_tool list_documents)
  check "$r" '(.result.content[0].text | fromjson) == .result.structuredContent'
}

@test "version filter keeps matching documents" {
  r=$(mcp_tool list_documents '{"version":"23.3"}')
  check "$r" '.result.structuredContent.documents | length == 2'
}

@test "product filter matches the product name" {
  r=$(mcp_tool list_documents '{"product":"example product"}')
  check "$r" '.result.structuredContent.documents | map(.id) == ["reference-doc"]'
}

@test "table of contents of reference-doc" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc"}')
  check "$r" '[.result.structuredContent.toc[].id] == ["front-matter","document-structure","cross-references","commands"]'
}

@test "legal notice and glossary are not chapters" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc"}')
  check "$r" '[.result.structuredContent.toc[].id] | (index("legal-notice") == null and index("glossary") == null)'
}

@test "toc entries have titles and sizes" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc"}')
  check "$r" 'all(.result.structuredContent.toc[]; (.title | length > 0) and .chars > 0)'
}

@test "without chapter_id no chapter is returned" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc"}')
  check "$r" '.result.structuredContent.chapter == null'
}

@test "chapter commands is returned" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc","chapter_id":"commands"}')
  check "$r" "$c.id == \"commands\" and $c.title == \"Commands\""
  check "$r" "$c.markdown | startswith(\"## Commands\")"
}

@test "short chapter is not truncated" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc","chapter_id":"commands"}')
  check "$r" "($c.truncated // false) == false and ($c.markdown | length) <= $c.total_chars"
}

@test "commands of the chapter are extracted" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc","chapter_id":"commands"}')
  check "$r" "$c.commands | index(\"systemctl enable --now sshd.service\") != null and index(\"sudo zypper refresh\") != null"
}

@test "comments in code blocks are no commands" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc","chapter_id":"commands"}')
  check "$r" "$c.commands | all(test(\"comment\") | not)"
}

@test "single section is returned" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc","chapter_id":"commands","section_id":"interactive-shells"}')
  check "$r" "$c.section_id == \"interactive-shells\" and $c.section_title == \"Interactive shells\" and ($c.markdown | startswith(\"### Interactive shells\"))"
}

@test "max_chars truncates the chapter" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc","chapter_id":"commands","max_chars":100}')
  check "$r" "$c.truncated == true and ($c.markdown | length) <= 100 and $c.next_offset > 0"
}

@test "paging with next_offset reads the whole chapter" {
  local offset=0 pages=0 text="" page r full total
  while :; do
    r=$(mcp_tool read_document "{\"doc_id\":\"reference-doc\",\"chapter_id\":\"commands\",\"max_chars\":300,\"offset\":$offset}")
    page=$(jq -j "$c.markdown + \"|\"" <<<"$r") # keep trailing newlines
    text+=${page%|}
    pages=$((pages + 1))
    [ "$(jq "$c.truncated // false" <<<"$r")" = true ] || break
    offset=$(jq "$c.next_offset" <<<"$r")
    [ "$pages" -lt 50 ] || break
  done
  r=$(mcp_tool read_document '{"doc_id":"reference-doc","chapter_id":"commands"}')
  total=$(jq "$c.total_chars" <<<"$r")
  full=$(jq -j "$c.markdown + \"|\"" <<<"$r")
  full=${full%|}
  [ "$pages" -gt 1 ]
  check "$(jq -n --arg a "$text" --arg b "$full" --argjson t "$total" '{a:$a,b:$b,t:$t}')" \
    '.a == .b and (.a | length) == .t'
}

@test "cross references into another document are resolved" {
  r=$(mcp_tool read_document '{"doc_id":"linked-reference-doc","chapter_id":"links-to-other-documents"}')
  check "$r" "[$c.references[] | select(.resolved) | .uri] | index(\"docs://reference-doc/front-matter\") != null
		and index(\"docs://reference-doc/front-matter#json-header-example\") != null"
}

@test "unknown document is a tool error" {
  r=$(mcp_tool read_document '{"doc_id":"no-such-doc"}')
  check "$r" '.result.isError == true and (.result.content[0].text | test("unknown document"))'
}

@test "unknown chapter is a tool error" {
  r=$(mcp_tool read_document '{"doc_id":"reference-doc","chapter_id":"no-such-chapter"}')
  check "$r" '.result.isError == true'
}

@test "missing doc_id is rejected" {
  r=$(mcp_tool read_document '{}')
  check "$r" '.result.isError == true or .error != null'
}
