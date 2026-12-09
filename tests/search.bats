#!/usr/bin/env bats
# Full text search, command search and the glossary.

load test_helper

setup_file() { mcp_setup_file; }
teardown_file() { mcp_teardown_file; }

hits='.result.structuredContent.hits'
cmds='.result.structuredContent.commands'

@test "search finds the commands chapter" {
	r=$(mcp_tool search_docs '{"query":"systemctl"}')
	check "$r" "$hits[0] | .doc_id == \"reference-doc\" and .chapter_id == \"commands\""
}

@test "hits have score, titles and a snippet" {
	r=$(mcp_tool search_docs '{"query":"systemctl"}')
	check "$r" "all($hits[]; .score > 0 and (.document | length > 0) and (.chapter_title | length > 0) and (.snippet | test(\"systemctl\")))"
}

@test "search is case insensitive" {
	r=$(mcp_tool search_docs '{"query":"SYSTEMCTL"}')
	check "$r" "$hits | length > 0"
}

@test "no hits gives an empty list, not null" {
	r=$(mcp_tool search_docs '{"query":"xyzzyplugh"}')
	check "$r" "$hits == []"
}

@test "hits are ranked by descending score" {
	r=$(mcp_tool search_docs '{"query":"front matter"}')
	check "$r" "[$hits[].score] as \$s | \$s == (\$s | sort | reverse)"
}

@test "chapter containing all words ranks first" {
	r=$(mcp_tool search_docs '{"query":"front matter"}')
	check "$r" "$hits[0].chapter_id == \"front-matter\""
}

@test "limit caps the number of hits" {
	r=$(mcp_tool search_docs '{"query":"the","limit":2}')
	check "$r" "$hits | length == 2"
}

@test "docs restricts the search to the given documents" {
	r=$(mcp_tool search_docs '{"query":"cross references","docs":["linked-reference-doc"]}')
	check "$r" "($hits | length > 0) and all($hits[]; .doc_id == \"linked-reference-doc\")"
}

@test "scope title searches only chapter titles" {
	r=$(mcp_tool search_docs '{"query":"Front","scope":"title"}')
	check "$r" "[$hits[].chapter_id] == [\"front-matter\"] and $hits[0].snippet == \"Front matter\""
}

@test "regex search" {
	r=$(mcp_tool search_docs '{"query":"sys.*ctl","regex":true}')
	check "$r" "[$hits[] | [.doc_id, .chapter_id]] == [[\"reference-doc\",\"commands\"]]"
}

@test "invalid regex gives no hits instead of an error" {
	r=$(mcp_tool search_docs '{"query":"([","regex":true}')
	check "$r" "$hits == []"
}

@test "fuzzy 0 does not match a typo" {
	r=$(mcp_tool search_docs '{"query":"zyper","fuzzy":0}')
	check "$r" "$hits == []"
}

@test "fuzzy 1 matches a typo" {
	r=$(mcp_tool search_docs '{"query":"zyper","fuzzy":1}')
	check "$r" "$hits[0].chapter_id == \"commands\""
}

@test "fuzzy defaults to 1" {
	r=$(mcp_tool search_docs '{"query":"zyper"}')
	xfail "fuzzy defaults to 0 instead of the documented 1 (omitempty)" "$r" "$hits | length > 0"
}

@test "find_command finds a command with all words" {
	r=$(mcp_tool find_command '{"pattern":"systemctl enable"}')
	check "$r" "$cmds == [{\"chapter_id\":\"commands\",\"chapter_title\":\"Commands\",\"command\":\"systemctl enable --now sshd.service\",\"doc_id\":\"reference-doc\"}]"
}

@test "find_command returns every matching command" {
	r=$(mcp_tool find_command '{"pattern":"zypper"}')
	check "$r" "[$cmds[].command] | sort == [\"sudo zypper refresh\",\"zypper search --installed-only kernel\"]"
}

@test "find_command needs all words in one command" {
	r=$(mcp_tool find_command '{"pattern":"zypper systemctl"}')
	check "$r" "$cmds == []"
}

@test "find_command honours docs" {
	r=$(mcp_tool find_command '{"pattern":"zypper","docs":["linked-reference-doc"]}')
	check "$r" "$cmds == []"
}

@test "define_term finds a glossary entry" {
	r=$(mcp_tool define_term '{"term":"Zypper"}')
	check "$r" '.result.structuredContent.entries[0] | .term == "Zypper" and (.whatis | test("package manager"))'
}

@test "define_term is case insensitive" {
	r=$(mcp_tool define_term '{"term":"yast"}')
	check "$r" '.result.structuredContent.entries[0].term == "YaST"'
}

@test "unknown term gives an empty list" {
	r=$(mcp_tool define_term '{"term":"nonexistentterm"}')
	check "$r" '.result.structuredContent.entries == []'
}

@test "list_glossary lists all terms" {
	r=$(mcp_tool list_glossary)
	check "$r" '[.result.structuredContent.entries[].term] | index("Zypper") != null and index("YaST") != null'
}
